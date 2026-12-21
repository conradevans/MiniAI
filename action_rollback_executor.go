package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	actiondomain "miniai/internal/actiondomain"
)

type MiniDeployRollbacker interface {
	RollbackDeployment(context.Context, string, RollbackDeploymentArguments) (DeploymentBinding, error)
}

type RollbackDeploymentExecutor struct {
	store      *chatStore
	rollbacker MiniDeployRollbacker
}

var (
	errRollbackDeploymentExecutionNotAllowed = errors.New("rollback deployment execution not allowed")
	errRollbackDeploymentExecutionFailed     = errors.New("rollback deployment execution failed")
	errRollbackDeploymentOutcomeUnknown      = errors.New("rollback deployment outcome unknown")
)

func newRollbackDeploymentExecutor(store *chatStore, rollbacker MiniDeployRollbacker) RollbackDeploymentExecutor {
	return RollbackDeploymentExecutor{store: store, rollbacker: rollbacker}
}

func (executor RollbackDeploymentExecutor) Execute(
	ctx context.Context,
	proposal ActionProposal,
) (ActionExecutionResult, error) {
	if ctx == nil || executor.store == nil || executor.rollbacker == nil {
		return ActionExecutionResult{}, fmt.Errorf("%w: executor is unavailable", errRollbackDeploymentExecutionNotAllowed)
	}
	if err := actiondomain.ValidateRollbackExecutionFoundation(proposal); err != nil ||
		proposal.State() != ActionStateAuthorized {

		return ActionExecutionResult{}, fmt.Errorf("%w: proposal is not an authorized rollback action", errRollbackDeploymentExecutionNotAllowed)
	}
	reserved, err := executor.store.reserveRollbackDeploymentDispatch(proposal)
	if err != nil {
		return ActionExecutionResult{}, fmt.Errorf("%w: %w", errRollbackDeploymentExecutionNotAllowed, err)
	}
	arguments := reserved.Proposal.Arguments().(RollbackDeploymentArguments)
	dispatchStartedAt := time.Now().UTC()
	if !dispatchStartedAt.After(reserved.UpdatedAt) {
		dispatchStartedAt = reserved.UpdatedAt.Add(time.Nanosecond)
	}
	_, rollbackErr := executor.rollbacker.RollbackDeployment(
		ctx, reserved.Proposal.Target().ID, arguments,
	)
	if rollbackErr == nil {
		succeeded, completionErr := executor.store.completeRollbackDeploymentSuccess(
			reserved.Proposal.ID(), dispatchStartedAt,
		)
		if completionErr != nil {
			return executor.recordUnknown(
				reserved, dispatchStartedAt, ActionExecutionFailureInternalError, completionErr,
			)
		}
		return ActionExecutionResult{Action: succeeded, Outcome: RestartApplicationExecutionSucceeded}, nil
	}

	failure := classifyMiniDeployRollbackFailure(rollbackErr)
	if failure.preconditionChanged {
		failed, completionErr := executor.store.completeRollbackDeploymentPreconditionFailure(reserved.Proposal.ID())
		if completionErr != nil {
			return rollbackReservationPersistenceFailure(reserved, completionErr)
		}
		return ActionExecutionResult{
			Action: failed, Outcome: RestartApplicationExecutionFailed,
			FailureCategory: ActionExecutionFailurePreconditionChanged,
		}, fmt.Errorf("%w: %s", errRollbackDeploymentExecutionFailed, ActionExecutionFailurePreconditionChanged)
	}
	if failure.outcomeKnown && !failure.mutationDispatched {
		failed, completionErr := executor.store.completeRollbackDeploymentFailure(
			reserved.Proposal.ID(), failure.category,
		)
		if completionErr != nil {
			return rollbackReservationPersistenceFailure(reserved, completionErr)
		}
		return ActionExecutionResult{
			Action: failed, Outcome: RestartApplicationExecutionFailed,
			FailureCategory: failure.category,
		}, fmt.Errorf("%w: %s", errRollbackDeploymentExecutionFailed, failure.category)
	}
	return executor.recordUnknown(reserved, dispatchStartedAt, failure.category, fmt.Errorf(
		"%w: %s", errRollbackDeploymentOutcomeUnknown, failure.category,
	))
}

func rollbackReservationPersistenceFailure(
	reserved storedActionProposal,
	cause error,
) (ActionExecutionResult, error) {
	// MiniDeploy proved no mutation was dispatched, but the terminal audit write
	// failed. Preserve the reservation without fabricating execution_started; on
	// reopen it remains non-retryable because the crash boundary is ambiguous.
	return ActionExecutionResult{
		Action: reserved, Outcome: RestartApplicationExecutionOutcomeUnknown,
	}, errors.Join(errRollbackDeploymentOutcomeUnknown, cause)
}

func (executor RollbackDeploymentExecutor) recordUnknown(
	reserved storedActionProposal,
	dispatchStartedAt time.Time,
	category ActionExecutionFailureCategory,
	cause error,
) (ActionExecutionResult, error) {
	record, err := executor.store.recordRollbackDeploymentUnknown(
		reserved.Proposal.ID(), dispatchStartedAt, category,
	)
	if err != nil {
		record = reserved
	}
	return ActionExecutionResult{
		Action: record, Outcome: RestartApplicationExecutionOutcomeUnknown,
		FailureCategory: record.FailureCategory,
	}, errors.Join(errRollbackDeploymentOutcomeUnknown, cause, err)
}
