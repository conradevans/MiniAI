package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAdminActionObservationIsAuthenticatedGETOnlyAndReadOnly(t *testing.T) {
	store := newActionTestStore(t)
	created := mustCreateRestart(t, store, ActionOriginDirectUser)
	executing, err := store.beginRestartApplicationExecution(created.Proposal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.completeRestartApplicationSuccess(executing.Proposal.ID()); err != nil {
		t.Fatal(err)
	}

	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/internal/miniai/v1/deployments/myscheduler" {
			t.Fatalf("upstream request=%s %s", r.Method, r.URL.RequestURI())
		}
		_ = json.NewEncoder(w).Encode(reactorLabTestDeployment("myscheduler"))
	}))
	defer upstream.Close()
	handler, token, restarter := newAdminActionObservationTestHandler(t, store, upstream)
	beforeEvents := actionObservationEventCount(t, store)

	unauthenticated := performAdminActionHTTPRequest(
		handler, http.MethodGet, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", "", "",
	)
	if unauthenticated.Code != http.StatusUnauthorized || upstreamCalls.Load() != 0 {
		t.Fatalf("unauthenticated status=%d upstream=%d", unauthenticated.Code, upstreamCalls.Load())
	}

	head := performAdminActionHTTPRequest(
		handler, http.MethodHead, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", token, "",
	)
	if head.Code != http.StatusMethodNotAllowed || head.Header().Get("Allow") != http.MethodGet || upstreamCalls.Load() != 0 {
		t.Fatalf("HEAD status=%d allow=%q upstream=%d", head.Code, head.Header().Get("Allow"), upstreamCalls.Load())
	}

	wrongMethod := performAdminActionHTTPRequest(
		handler, http.MethodPost, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", token, testAdminOrigin,
	)
	if wrongMethod.Code != http.StatusMethodNotAllowed || upstreamCalls.Load() != 0 {
		t.Fatalf("POST status=%d upstream=%d body=%s", wrongMethod.Code, upstreamCalls.Load(), wrongMethod.Body.String())
	}

	response := performAdminActionHTTPRequest(
		handler, http.MethodGet, testAdminOrigin+actionObservationPath(created.Proposal.ID())+"?app=another-application", "", token, "",
	)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if len(raw) != 4 || raw["action_id"] == nil || raw["target"] == nil || raw["status"] == nil || raw["observed_at"] == nil {
		t.Fatalf("unexpected minimal response keys=%v", raw)
	}
	var observation adminActionObservationResponse
	payload, _ := json.Marshal(raw)
	if err := json.Unmarshal(payload, &observation); err != nil {
		t.Fatal(err)
	}
	if observation.ActionID != created.Proposal.ID() || observation.Target.Type != ActionTargetApplication ||
		observation.Target.ID != "myscheduler" || observation.Status != "running" || observation.ObservedAt.IsZero() {

		t.Fatalf("observation=%+v", observation)
	}
	if upstreamCalls.Load() != 1 || actionObservationEventCount(t, store) != beforeEvents || len(restarter.calls()) != 0 {
		t.Fatalf("read mutated state: upstream=%d events before=%d after=%d", upstreamCalls.Load(), beforeEvents, actionObservationEventCount(t, store))
	}
	stored, err := store.getActionProposal(created.Proposal.ID())
	if err != nil || stored.Proposal.State() != ActionStateSucceeded || stored.ExecutionOutcome != RestartApplicationExecutionSucceeded {
		t.Fatalf("durable action changed: record=%+v err=%v", stored, err)
	}
}

func TestAdminActionObservationNeverRelabelsUnknownOutcome(t *testing.T) {
	store := newActionTestStore(t)
	created := mustCreateRestart(t, store, ActionOriginDirectUser)
	if _, err := store.beginRestartApplicationExecution(created.Proposal); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(reactorLabTestDeployment("myscheduler"))
	}))
	defer upstream.Close()
	handler, token, restarter := newAdminActionObservationTestHandler(t, store, upstream)
	beforeEvents := actionObservationEventCount(t, store)

	response := performAdminActionHTTPRequest(
		handler, http.MethodGet, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", token, "",
	)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"running"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	stored, err := store.getActionProposal(created.Proposal.ID())
	if err != nil || stored.Proposal.State() != ActionStateExecuting ||
		stored.ExecutionOutcome != RestartApplicationExecutionOutcomeUnknown ||
		actionObservationEventCount(t, store) != beforeEvents || len(restarter.calls()) != 0 {

		t.Fatalf("unknown outcome changed: record=%+v events=%d err=%v", stored, actionObservationEventCount(t, store), err)
	}
}

func TestAdminActionObservationNeverRelabelsFailedOutcome(t *testing.T) {
	store := newActionTestStore(t)
	created := mustCreateRestart(t, store, ActionOriginDirectUser)
	executing, err := store.beginRestartApplicationExecution(created.Proposal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.completeRestartApplicationFailure(
		executing.Proposal.ID(),
		ActionExecutionFailureUpstreamRejected,
	); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(reactorLabTestDeployment("myscheduler"))
	}))
	defer upstream.Close()
	handler, token, restarter := newAdminActionObservationTestHandler(t, store, upstream)
	beforeEvents := actionObservationEventCount(t, store)

	response := performAdminActionHTTPRequest(
		handler, http.MethodGet, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", token, "",
	)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"running"`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	stored, err := store.getActionProposal(created.Proposal.ID())
	if err != nil || stored.Proposal.State() != ActionStateFailed ||
		stored.ExecutionOutcome != RestartApplicationExecutionFailed ||
		stored.FailureCategory != ActionExecutionFailureUpstreamRejected ||
		actionObservationEventCount(t, store) != beforeEvents || len(restarter.calls()) != 0 {

		t.Fatalf("failed outcome changed: record=%+v events=%d err=%v", stored, actionObservationEventCount(t, store), err)
	}
}

func TestAdminActionObservationFailsClosedBeforeExecutionAndForInvalidIdentity(t *testing.T) {
	store := newActionTestStore(t)
	authorized := mustCreateRestart(t, store, ActionOriginDirectUser)
	nonExecutable := mustCreateRestart(t, store, ActionOriginDirectUser)
	if _, err := store.beginRestartApplicationExecution(nonExecutable.Proposal); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(
		`UPDATE action_proposals SET supports_execution = 0 WHERE action_id = ?`,
		nonExecutable.Proposal.ID(),
	); err != nil {
		t.Fatal(err)
	}
	rollback := mustCreateRollback(t, store, ActionOriginDirectUser, "")
	confirmedRollback, err := store.confirmAction(rollback.Proposal.ID())
	if err != nil {
		t.Fatal(err)
	}
	var upstreamCalls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		_ = json.NewEncoder(w).Encode(reactorLabTestDeployment("myscheduler"))
	}))
	defer upstream.Close()
	handler, token, restarter := newAdminActionObservationTestHandler(t, store, upstream)

	for _, test := range []struct {
		name string
		path string
		want int
	}{
		{name: "invalid action id", path: "/api/admin/actions/action_bad/observation", want: http.StatusBadRequest},
		{name: "unknown action", path: "/api/admin/actions/action_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/observation", want: http.StatusNotFound},
		{name: "not dispatched", path: actionObservationPath(authorized.Proposal.ID()), want: http.StatusConflict},
		{name: "non-executable restart", path: actionObservationPath(nonExecutable.Proposal.ID()), want: http.StatusConflict},
		{name: "unsupported action kind", path: actionObservationPath(confirmedRollback.Proposal.ID()), want: http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := performAdminActionHTTPRequest(handler, http.MethodGet, testAdminOrigin+test.path, "", token, "")
			if response.Code != test.want {
				t.Fatalf("status=%d want=%d body=%s", response.Code, test.want, response.Body.String())
			}
		})
	}
	if _, err := store.db.Exec(
		`UPDATE action_proposals SET target_id = ? WHERE action_id = ?`,
		"<script>private-target</script>", authorized.Proposal.ID(),
	); err != nil {
		t.Fatal(err)
	}
	corrupt := performAdminActionHTTPRequest(
		handler, http.MethodGet, testAdminOrigin+actionObservationPath(authorized.Proposal.ID()), "", token, "",
	)
	if corrupt.Code != http.StatusInternalServerError || strings.Contains(corrupt.Body.String(), "private-target") ||
		strings.Contains(corrupt.Body.String(), "script") {

		t.Fatalf("corrupt target status=%d body=%s", corrupt.Code, corrupt.Body.String())
	}
	if upstreamCalls.Load() != 0 || len(restarter.calls()) != 0 {
		t.Fatalf("rejected observations made upstream=%d restart=%d requests", upstreamCalls.Load(), len(restarter.calls()))
	}
}

func TestAdminActionObservationDoesNotSerializeUpstreamContent(t *testing.T) {
	for _, test := range []struct {
		name       string
		statusCode int
		status     string
		rawBody    string
	}{
		{name: "upstream failure", statusCode: http.StatusInternalServerError, status: "running"},
		{name: "unsafe status", statusCode: http.StatusOK, status: "<script>private-secret</script>"},
		{name: "private token status", statusCode: http.StatusOK, status: "private_secret"},
		{name: "malformed JSON", statusCode: http.StatusOK, rawBody: `{"private-secret":`},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newActionTestStore(t)
			created := mustCreateRestart(t, store, ActionOriginDirectUser)
			if _, err := store.beginRestartApplicationExecution(created.Proposal); err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.statusCode)
				if test.rawBody != "" {
					_, _ = w.Write([]byte(test.rawBody))
					return
				}
				if test.statusCode == http.StatusOK {
					deployment := reactorLabTestDeployment("myscheduler")
					deployment.Status = test.status
					_ = json.NewEncoder(w).Encode(deployment)
					return
				}
				_, _ = w.Write([]byte("private-secret upstream traceback"))
			}))
			defer upstream.Close()
			handler, token, _ := newAdminActionObservationTestHandler(t, store, upstream)

			response := performAdminActionHTTPRequest(
				handler, http.MethodGet, testAdminOrigin+actionObservationPath(created.Proposal.ID()), "", token, "",
			)
			if response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "private-secret") ||
				strings.Contains(response.Body.String(), "private_secret") ||
				strings.Contains(response.Body.String(), "script") || strings.Contains(response.Body.String(), "traceback") {

				t.Fatalf("unsafe response status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func newAdminActionObservationTestHandler(
	t *testing.T,
	store *chatStore,
	upstream *httptest.Server,
) (http.Handler, string, *fakeMiniDeployRestarter) {
	t.Helper()
	boundary, token := cryptographicAdminTestBoundary(t)
	restarter := &fakeMiniDeployRestarter{}
	a := &app{store: store, reactorURL: upstream.URL, client: upstream.Client()}
	mux := http.NewServeMux()
	a.registerAdminActionRoutes(
		mux,
		newRestartApplicationExecutor(store, restarter),
		newRollbackDeploymentExecutor(store, &fakeMiniDeployRollbacker{}),
		fakeMiniDeployRollbackPlanner{},
		fakeMiniDeployDeploymentObserver{},
	)
	return withCommonHeaders(boundary.protectAdminRoutes(mux)), token, restarter
}

func actionObservationPath(id ActionID) string {
	return "/api/admin/actions/" + string(id) + "/observation"
}

func actionObservationEventCount(t *testing.T, store *chatStore) int {
	t.Helper()
	var count int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM action_events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}
