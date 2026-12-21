package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type recordingRollbackPlanner struct {
	mu        sync.Mutex
	arguments RollbackDeploymentArguments
	err       error
	apps      []string
}

func (planner *recordingRollbackPlanner) PlanRollback(
	_ context.Context,
	applicationID string,
) (RollbackDeploymentArguments, error) {
	planner.mu.Lock()
	defer planner.mu.Unlock()
	planner.apps = append(planner.apps, applicationID)
	return planner.arguments, planner.err
}

func (planner *recordingRollbackPlanner) count() int {
	planner.mu.Lock()
	defer planner.mu.Unlock()
	return len(planner.apps)
}

func newAdminRollbackHTTPHandler(
	t *testing.T,
	store *chatStore,
	planner MiniDeployRollbackPlanner,
	rollbacker MiniDeployRollbacker,
	observer MiniDeployDeploymentObserver,
) (http.Handler, string) {
	t.Helper()
	boundary, token := cryptographicAdminTestBoundary(t)
	a := &app{store: store}
	mux := http.NewServeMux()
	a.registerAdminActionRoutes(
		mux,
		newRestartApplicationExecutor(store, &fakeMiniDeployRestarter{}),
		newRollbackDeploymentExecutor(store, rollbacker),
		planner,
		observer,
	)
	return withCommonHeaders(boundary.protectAdminRoutes(mux)), token
}

func TestAdminRollbackActionUsesTrustedPlanAndSeparatesConfirmationFromExecution(t *testing.T) {
	store := newActionTestStore(t)
	arguments := rollbackTestArguments()
	planner := &recordingRollbackPlanner{arguments: arguments}
	rollbacker := &recordingMiniDeployRollbacker{}
	handler, token := newAdminRollbackHTTPHandler(
		t, store, planner, rollbacker, fakeMiniDeployDeploymentObserver{},
	)
	create := performAdminActionHTTPRequest(
		handler, http.MethodPost, testAdminOrigin+"/api/admin/actions",
		adminRollbackRequest, token, testAdminOrigin,
	)
	if create.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
	}
	created := decodeAdminActionHTTPResponse(t, create)
	if planner.count() != 1 || rollbacker.count() != 0 ||
		created.State != ActionStateAwaitingConfirmation || !created.WarningRequired ||
		!created.SupportsExecution {

		t.Fatalf("created=%+v plans=%d rollbacks=%d", created, planner.count(), rollbacker.count())
	}
	stored, err := store.getActionProposal(created.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := stored.Proposal.Arguments().(RollbackDeploymentArguments); !ok || got != arguments {
		t.Fatalf("persisted arguments=%#v", stored.Proposal.Arguments())
	}

	confirmPath := testAdminOrigin + "/api/admin/actions/" + string(created.ActionID) + "/confirm"
	missingWarning := performAdminActionHTTPRequest(
		handler, http.MethodPost, confirmPath, `{"confirm":true}`, token, testAdminOrigin,
	)
	if missingWarning.Code != http.StatusBadRequest || rollbacker.count() != 0 {
		t.Fatalf("missing warning status=%d rollbacks=%d", missingWarning.Code, rollbacker.count())
	}
	confirmedResponse := performAdminActionHTTPRequest(
		handler, http.MethodPost, confirmPath,
		`{"confirm":true,"acknowledge_warning":true}`, token, testAdminOrigin,
	)
	confirmed := decodeAdminActionHTTPResponse(t, confirmedResponse)
	if confirmedResponse.Code != http.StatusOK || confirmed.State != ActionStateAuthorized ||
		rollbacker.count() != 0 {

		t.Fatalf("confirmed status=%d action=%+v rollbacks=%d",
			confirmedResponse.Code, confirmed, rollbacker.count())
	}

	executedResponse := performAdminActionHTTPRequest(
		handler, http.MethodPost,
		testAdminOrigin+"/api/admin/actions/"+string(created.ActionID)+"/execute",
		"", token, testAdminOrigin,
	)
	executed := decodeAdminActionHTTPResponse(t, executedResponse)
	if executedResponse.Code != http.StatusOK || executed.State != ActionStateSucceeded ||
		executed.ExecutionOutcome != RestartApplicationExecutionSucceeded || rollbacker.count() != 1 {

		t.Fatalf("executed status=%d action=%+v rollbacks=%d",
			executedResponse.Code, executed, rollbacker.count())
	}
	replay := performAdminActionHTTPRequest(
		handler, http.MethodPost,
		testAdminOrigin+"/api/admin/actions/"+string(created.ActionID)+"/execute",
		"", token, testAdminOrigin,
	)
	if replay.Code != http.StatusConflict || rollbacker.count() != 1 {
		t.Fatalf("replay status=%d rollbacks=%d body=%s", replay.Code, rollbacker.count(), replay.Body.String())
	}
}

func TestAdminRollbackCreateRejectsCallerControlledBindingBeforePlanning(t *testing.T) {
	store := newActionTestStore(t)
	planner := &recordingRollbackPlanner{arguments: rollbackTestArguments()}
	handler, token := newAdminRollbackHTTPHandler(
		t, store, planner, &recordingMiniDeployRollbacker{}, fakeMiniDeployDeploymentObserver{},
	)
	for _, arguments := range []string{
		`{"expectedCurrent":{"fingerprint":"sha256:` + strings.Repeat("1", 64) + `"}}`,
		`{"expectedCurrentFingerprint":"sha256:` + strings.Repeat("1", 64) + `"}`,
		`{"privateSecret":"DATABASE_URL=private"}`,
	} {
		body := `{"kind":"rollback_deployment","target":{"type":"application","id":"myscheduler"},"arguments":` + arguments + `}`
		response := performAdminActionHTTPRequest(
			handler, http.MethodPost, testAdminOrigin+"/api/admin/actions", body, token, testAdminOrigin,
		)
		if response.Code != http.StatusBadRequest || planner.count() != 0 ||
			strings.Contains(response.Body.String(), "DATABASE_URL") {

			t.Fatalf("response status=%d plans=%d body=%s", response.Code, planner.count(), response.Body.String())
		}
	}
}

func TestAdminRollbackCreateRejectsMalformedTrustedPlanWithoutPersistence(t *testing.T) {
	store := newActionTestStore(t)
	for _, malformed := range []RollbackDeploymentArguments{
		{},
		{ExpectedCurrent: rollbackTestArguments().ExpectedCurrent},
		{
			ExpectedCurrent:  rollbackTestArguments().ExpectedCurrent,
			ExpectedPrevious: rollbackTestArguments().ExpectedCurrent,
		},
	} {
		planner := &recordingRollbackPlanner{arguments: malformed}
		handler, token := newAdminRollbackHTTPHandler(
			t, store, planner, &recordingMiniDeployRollbacker{}, fakeMiniDeployDeploymentObserver{},
		)
		response := performAdminActionHTTPRequest(
			handler, http.MethodPost, testAdminOrigin+"/api/admin/actions",
			adminRollbackRequest, token, testAdminOrigin,
		)
		if response.Code != http.StatusBadGateway || planner.count() != 1 {
			t.Fatalf("status=%d plans=%d body=%s", response.Code, planner.count(), response.Body.String())
		}
	}
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM action_proposals`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("malformed trusted plan persisted actions=%d err=%v", count, err)
	}
}

func TestAdminRollbackStalePreconditionReturnsDurableSafeFailure(t *testing.T) {
	store := newActionTestStore(t)
	planner := &recordingRollbackPlanner{arguments: rollbackTestArguments()}
	rollbacker := &recordingMiniDeployRollbacker{err: miniDeployRollbackFailure{
		category:     ActionExecutionFailurePreconditionChanged,
		outcomeKnown: true, preconditionChanged: true,
	}}
	handler, token := newAdminRollbackHTTPHandler(
		t, store, planner, rollbacker, fakeMiniDeployDeploymentObserver{},
	)
	create := performAdminActionHTTPRequest(
		handler, http.MethodPost, testAdminOrigin+"/api/admin/actions",
		adminRollbackRequest, token, testAdminOrigin,
	)
	created := decodeAdminActionHTTPResponse(t, create)
	confirm := performAdminActionHTTPRequest(
		handler, http.MethodPost,
		testAdminOrigin+"/api/admin/actions/"+string(created.ActionID)+"/confirm",
		`{"confirm":true,"acknowledge_warning":true}`, token, testAdminOrigin,
	)
	if confirm.Code != http.StatusOK {
		t.Fatalf("confirm status=%d body=%s", confirm.Code, confirm.Body.String())
	}
	execute := performAdminActionHTTPRequest(
		handler, http.MethodPost,
		testAdminOrigin+"/api/admin/actions/"+string(created.ActionID)+"/execute",
		"", token, testAdminOrigin,
	)
	failed := decodeAdminActionHTTPResponse(t, execute)
	if execute.Code != http.StatusConflict || failed.State != ActionStateFailed ||
		failed.FailureCategory != ActionExecutionFailurePreconditionChanged ||
		failed.ExecutionStartedAt != nil || rollbacker.count() != 1 {

		t.Fatalf("execute status=%d action=%+v rollbacks=%d", execute.Code, failed, rollbacker.count())
	}
	if strings.Contains(execute.Body.String(), "fingerprint") ||
		strings.Contains(execute.Body.String(), "private") {

		t.Fatalf("unsafe stale response=%s", execute.Body.String())
	}
	eventsResponse := performAdminActionHTTPRequest(
		handler, http.MethodGet,
		testAdminOrigin+"/api/admin/actions/"+string(created.ActionID)+"/events",
		"", token, "",
	)
	events := decodeAdminActionEventsHTTPResponse(t, eventsResponse)
	assertAdminActionHTTPEventTypes(t, events,
		ActionEventProposalCreated,
		ActionEventConfirmationGranted,
		ActionEventExecutionDispatchReserved,
		ActionEventExecutionPreconditionFailed,
	)
}

func TestAdminRollbackObservationUsesDurableTargetAndDoesNotRewriteOutcome(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateAuthorizedExecutableRollback(t, store)
	if _, err := store.reserveRollbackDeploymentDispatch(authorized.Proposal); err != nil {
		t.Fatal(err)
	}
	observed := rollbackTestArguments().ExpectedPrevious
	handler, token := newAdminRollbackHTTPHandler(
		t, store,
		&recordingRollbackPlanner{arguments: rollbackTestArguments()},
		&recordingMiniDeployRollbacker{},
		fakeMiniDeployDeploymentObserver{binding: observed},
	)
	before := actionObservationEventCount(t, store)
	response := performAdminActionHTTPRequest(
		handler, http.MethodGet,
		testAdminOrigin+actionObservationPath(authorized.Proposal.ID()), "", token, "",
	)
	if response.Code != http.StatusOK || actionObservationEventCount(t, store) != before {
		t.Fatalf("observation status=%d body=%s", response.Code, response.Body.String())
	}
	var body adminActionObservationResponse
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.ActionID != authorized.Proposal.ID() || body.Target != (adminActionTargetResponse{
		Type: ActionTargetApplication, ID: "myscheduler",
	}) || body.Deployment == nil || *body.Deployment != observed || body.Status != "" {

		t.Fatalf("observation=%+v", body)
	}
	loaded, err := store.getActionProposal(authorized.Proposal.ID())
	if err != nil || loaded.ExecutionOutcome != RestartApplicationExecutionOutcomeUnknown ||
		loaded.Proposal.State() != ActionStateExecuting {

		t.Fatalf("observation rewrote execution truth: %+v err=%v", loaded, err)
	}
}
