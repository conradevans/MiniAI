package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type recordingMiniDeployRollbacker struct {
	mu        sync.Mutex
	calls     []RollbackDeploymentArguments
	apps      []string
	err       error
	entered   chan struct{}
	release   chan struct{}
	signalOne sync.Once
}

type closingStoreRollbacker struct {
	store *chatStore
	calls int
	err   error
}

func (fake *closingStoreRollbacker) RollbackDeployment(
	_ context.Context,
	_ string,
	arguments RollbackDeploymentArguments,
) (DeploymentBinding, error) {
	fake.calls++
	if err := fake.store.Close(); err != nil {
		return DeploymentBinding{}, err
	}
	return arguments.ExpectedPrevious, fake.err
}

func (fake *recordingMiniDeployRollbacker) RollbackDeployment(
	_ context.Context,
	applicationID string,
	arguments RollbackDeploymentArguments,
) (DeploymentBinding, error) {
	fake.mu.Lock()
	fake.apps = append(fake.apps, applicationID)
	fake.calls = append(fake.calls, arguments)
	err := fake.err
	fake.mu.Unlock()
	if fake.entered != nil {
		fake.signalOne.Do(func() { close(fake.entered) })
		<-fake.release
	}
	return arguments.ExpectedPrevious, err
}

func (fake *recordingMiniDeployRollbacker) count() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return len(fake.calls)
}

func mustCreateAuthorizedExecutableRollback(t *testing.T, store *chatStore) storedActionProposal {
	t.Helper()
	created := mustCreateAction(t, store, actionProposalCreateInput{
		Kind: ActionKindRollbackDeployment, Origin: ActionOriginDirectUser,
		Target:    ActionTarget{Type: ActionTargetApplication, ID: "myscheduler"},
		Arguments: rollbackTestArguments(), CreatedAt: actionTestTime(),
	})
	authorized, err := store.confirmAction(created.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	return authorized
}

func TestRollbackDeploymentExecutorSucceedsOnceWithDurableDispatchAudit(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	rollbacker := &recordingMiniDeployRollbacker{}
	result, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), authorized.Proposal,
	)
	if err != nil || result.Action.Proposal.State() != ActionStateSucceeded ||
		result.Outcome != RestartApplicationExecutionSucceeded || rollbacker.count() != 1 {

		t.Fatalf("result=%+v calls=%d err=%v", result, rollbacker.count(), err)
	}
	events, err := store.listActionEvents(authorized.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	assertActionEventTypes(t, events,
		ActionEventProposalCreated,
		ActionEventConfirmationGranted,
		ActionEventExecutionDispatchReserved,
		ActionEventExecutionStarted,
		ActionEventExecutionSucceeded,
	)
	if events[2].FromState == nil || *events[2].FromState != ActionStateAuthorized ||
		events[3].FromState == nil || *events[3].FromState != ActionStateExecuting ||
		events[3].ToState != ActionStateExecuting ||
		!events[3].CreatedAt.After(events[2].CreatedAt) {

		t.Fatalf("dispatch audit=%+v", events)
	}
	if _, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), authorized.Proposal,
	); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) || rollbacker.count() != 1 {

		t.Fatalf("replay error=%v calls=%d", err, rollbacker.count())
	}
}

func TestRollbackDeploymentExecutorStalePreconditionFailsWithoutExecutionStarted(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	rollbacker := &recordingMiniDeployRollbacker{err: miniDeployRollbackFailure{
		category:     ActionExecutionFailurePreconditionChanged,
		outcomeKnown: true, preconditionChanged: true,
	}}
	result, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), authorized.Proposal,
	)
	if !errors.Is(err, errRollbackDeploymentExecutionFailed) ||
		result.Action.Proposal.State() != ActionStateFailed ||
		result.FailureCategory != ActionExecutionFailurePreconditionChanged ||
		result.Action.ExecutionStartedAt != nil || result.Action.ExecutionCompletedAt != nil ||
		result.Action.OutcomeRecordedAt == nil || rollbacker.count() != 1 {

		t.Fatalf("result=%+v calls=%d err=%v", result, rollbacker.count(), err)
	}
	events, err := store.listActionEvents(authorized.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	assertActionEventTypes(t, events,
		ActionEventProposalCreated,
		ActionEventConfirmationGranted,
		ActionEventExecutionDispatchReserved,
		ActionEventExecutionPreconditionFailed,
	)
	for _, event := range events {
		if event.Type == ActionEventExecutionStarted {
			t.Fatal("stale precondition falsely recorded execution_started")
		}
	}
	if _, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), result.Action.Proposal,
	); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) || rollbacker.count() != 1 {

		t.Fatalf("stale replay error=%v calls=%d", err, rollbacker.count())
	}
}

func TestRollbackDeploymentExecutorDistinguishesKnownNoDispatchAndAmbiguousDispatch(t *testing.T) {
	tests := []struct {
		name      string
		failure   miniDeployRollbackFailure
		wantState ActionState
		wantEvent ActionEventType
		wantStart bool
	}{
		{
			name: "known before dispatch",
			failure: miniDeployRollbackFailure{
				category: ActionExecutionFailureUpstreamUnavailable, outcomeKnown: true,
			},
			wantState: ActionStateFailed, wantEvent: ActionEventExecutionFailed,
		},
		{
			name: "ambiguous after dispatch",
			failure: miniDeployRollbackFailure{
				category: ActionExecutionFailureTimeout, mutationDispatched: true,
			},
			wantState: ActionStateExecuting, wantEvent: ActionEventExecutionOutcomeUnknown,
			wantStart: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newActionTestStore(t)
			authorized := mustCreateAuthorizedExecutableRollback(t, store)
			rollbacker := &recordingMiniDeployRollbacker{err: test.failure}
			result, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
				context.Background(), authorized.Proposal,
			)
			if err == nil || result.Action.Proposal.State() != test.wantState ||
				(result.Action.ExecutionStartedAt != nil) != test.wantStart || rollbacker.count() != 1 {

				t.Fatalf("result=%+v calls=%d err=%v", result, rollbacker.count(), err)
			}
			events, err := store.listActionEvents(authorized.Proposal.ID())
			if err != nil {
				t.Fatal(err)
			}
			if events[len(events)-1].Type != test.wantEvent {
				t.Fatalf("events=%+v", events)
			}
			if _, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
				context.Background(), result.Action.Proposal,
			); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) || rollbacker.count() != 1 {

				t.Fatalf("second execution error=%v calls=%d", err, rollbacker.count())
			}
		})
	}
}

func TestRollbackDeploymentExecutorConcurrentExecuteDispatchesOnce(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	rollbacker := &recordingMiniDeployRollbacker{
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	executor := newRollbackDeploymentExecutor(store, rollbacker)
	first := make(chan error, 1)
	go func() {
		_, err := executor.Execute(context.Background(), authorized.Proposal)
		first <- err
	}()
	<-rollbacker.entered
	_, secondErr := executor.Execute(context.Background(), authorized.Proposal)
	if !errors.Is(secondErr, errRollbackDeploymentExecutionNotAllowed) {
		t.Fatalf("concurrent execution error=%v", secondErr)
	}
	close(rollbacker.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if rollbacker.count() != 1 {
		t.Fatalf("rollback dispatches=%d", rollbacker.count())
	}
}

func TestRollbackDispatchReservationSurvivesReopenWithoutRedispatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reservation.db")
	store, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	reserved, err := store.reserveRollbackDeploymentDispatch(authorized.Proposal)
	if err != nil {
		t.Fatal(err)
	}
	if reserved.ExecutionOutcome != RestartApplicationExecutionOutcomeUnknown ||
		reserved.ExecutionStartedAt != nil || reserved.OutcomeRecordedAt != nil {

		t.Fatalf("reservation projection=%+v", reserved)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := reopened.getActionProposal(authorized.Proposal.ID())
	if err != nil || loaded.Proposal.State() != ActionStateExecuting ||
		loaded.ExecutionOutcome != RestartApplicationExecutionOutcomeUnknown || loaded.ExecutionStartedAt != nil {

		t.Fatalf("reopened reservation=%+v err=%v", loaded, err)
	}
	rollbacker := &recordingMiniDeployRollbacker{}
	if _, err := newRollbackDeploymentExecutor(reopened, rollbacker).Execute(
		context.Background(), loaded.Proposal,
	); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) || rollbacker.count() != 0 {

		t.Fatalf("reopen execution error=%v calls=%d", err, rollbacker.count())
	}
}

func TestRollbackCompletionIsOneShotUnderConcurrency(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	if _, err := store.reserveRollbackDeploymentDispatch(authorized.Proposal); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errorsOut := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := store.completeRollbackDeploymentSuccess(
				authorized.Proposal.ID(), time.Now().UTC(),
			)
			errorsOut <- err
		}()
	}
	close(start)
	workers.Wait()
	close(errorsOut)
	succeeded := 0
	rejected := 0
	for err := range errorsOut {
		if err == nil {
			succeeded++
		} else if errors.Is(err, errActionExecutionCompletionNotAllowed) {
			rejected++
		} else {
			t.Fatalf("unexpected completion error=%v", err)
		}
	}
	if succeeded != 1 || rejected != 1 {
		t.Fatalf("completion results succeeded=%d rejected=%d", succeeded, rejected)
	}
}

func TestRollbackOutcomesRestoreAfterDatabaseReopen(t *testing.T) {
	tests := []struct {
		name         string
		failure      error
		wantState    ActionState
		wantOutcome  ActionExecutionOutcome
		wantCategory ActionExecutionFailureCategory
		wantStart    bool
	}{
		{
			name: "success", wantState: ActionStateSucceeded,
			wantOutcome: RestartApplicationExecutionSucceeded, wantStart: true,
		},
		{
			name: "stale precondition",
			failure: miniDeployRollbackFailure{
				category:     ActionExecutionFailurePreconditionChanged,
				outcomeKnown: true, preconditionChanged: true,
			},
			wantState: ActionStateFailed, wantOutcome: RestartApplicationExecutionFailed,
			wantCategory: ActionExecutionFailurePreconditionChanged,
		},
		{
			name: "unknown",
			failure: miniDeployRollbackFailure{
				category: ActionExecutionFailureTimeout, mutationDispatched: true,
			},
			wantState: ActionStateExecuting, wantOutcome: RestartApplicationExecutionOutcomeUnknown,
			wantCategory: ActionExecutionFailureTimeout, wantStart: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "outcome.db")
			store, err := openChatStore(path)
			if err != nil {
				t.Fatal(err)
			}
			authorized := mustCreateAuthorizedExecutableRollback(t, store)
			rollbacker := &recordingMiniDeployRollbacker{err: test.failure}
			_, _ = newRollbackDeploymentExecutor(store, rollbacker).Execute(
				context.Background(), authorized.Proposal,
			)
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openChatStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			loaded, err := reopened.getActionProposal(authorized.Proposal.ID())
			if err != nil || loaded.Proposal.State() != test.wantState ||
				loaded.ExecutionOutcome != test.wantOutcome ||
				loaded.FailureCategory != test.wantCategory ||
				(loaded.ExecutionStartedAt != nil) != test.wantStart {

				t.Fatalf("restored=%+v err=%v", loaded, err)
			}
			if rollbacker.count() != 1 {
				t.Fatalf("dispatches=%d", rollbacker.count())
			}
		})
	}
}

func TestRollbackCompletionStorageFailureLeavesNonRetryableReservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "completion-failure.db")
	store, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	rollbacker := &closingStoreRollbacker{store: store}
	result, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), authorized.Proposal,
	)
	if !errors.Is(err, errRollbackDeploymentOutcomeUnknown) || rollbacker.calls != 1 ||
		result.Action.Proposal.State() != ActionStateExecuting ||
		result.Outcome != RestartApplicationExecutionOutcomeUnknown {

		t.Fatalf("result=%+v calls=%d err=%v", result, rollbacker.calls, err)
	}
	reopened, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	loaded, err := reopened.getActionProposal(authorized.Proposal.ID())
	if err != nil || loaded.Proposal.State() != ActionStateExecuting ||
		loaded.ExecutionStartedAt != nil || loaded.ExecutionOutcome != RestartApplicationExecutionOutcomeUnknown {

		t.Fatalf("reopened reservation=%+v err=%v", loaded, err)
	}
	second := &recordingMiniDeployRollbacker{}
	if _, err := newRollbackDeploymentExecutor(reopened, second).Execute(
		context.Background(), loaded.Proposal,
	); !errors.Is(err, errRollbackDeploymentExecutionNotAllowed) || second.count() != 0 {

		t.Fatalf("redispatch error=%v calls=%d", err, second.count())
	}
}

func TestRollbackPreconditionAuditFailureNeverInventsExecutionStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "precondition-audit-failure.db")
	store, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	rollbacker := &closingStoreRollbacker{store: store, err: miniDeployRollbackFailure{
		category:     ActionExecutionFailurePreconditionChanged,
		outcomeKnown: true, preconditionChanged: true,
	}}
	result, err := newRollbackDeploymentExecutor(store, rollbacker).Execute(
		context.Background(), authorized.Proposal,
	)
	if !errors.Is(err, errRollbackDeploymentOutcomeUnknown) ||
		result.Action.Proposal.State() != ActionStateExecuting ||
		result.Action.ExecutionStartedAt != nil || rollbacker.calls != 1 {

		t.Fatalf("result=%+v calls=%d err=%v", result, rollbacker.calls, err)
	}
	reopened, err := openChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events, err := reopened.listActionEvents(authorized.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	assertActionEventTypes(t, events,
		ActionEventProposalCreated,
		ActionEventConfirmationGranted,
		ActionEventExecutionDispatchReserved,
	)
}
