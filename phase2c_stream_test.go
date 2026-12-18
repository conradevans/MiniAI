package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type unavailablePhase2Executor struct {
	mu     sync.Mutex
	calls  []string
	onCall func(string)
}

func (e *unavailablePhase2Executor) Execute(_ context.Context, name string, _ map[string]any) (any, string, error) {
	e.mu.Lock()
	e.calls = append(e.calls, name)
	hook := e.onCall
	e.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return nil, "", errors.New("test evidence unavailable")
}

func (e *unavailablePhase2Executor) names() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

type phase2CTestHarness struct {
	app                *app
	executor           *unavailablePhase2Executor
	runner             *fakePowerHelperRunner
	reactor            *httptest.Server
	ollama             *httptest.Server
	mu                 sync.Mutex
	chatRequests       []chatAPIRequest
	generateRequests   []generateRequest
	reactorPaths       map[string]int
	deploymentPort     int
	responseContent    string
	responseStatus     int
	responseDoneReason string
	responseEvalCount  int
	responseBuilder    func(chatAPIRequest) string
	onGenerate         func(*http.Request)
	onReasoner         func(*http.Request)
	onReasonerFinish   func()
}

func newPhase2CTestHarness(t *testing.T, availableGiB float64) *phase2CTestHarness {
	t.Helper()
	store, err := openChatStore(t.TempDir() + "/miniai.db")
	if err != nil {
		t.Fatal(err)
	}
	h := &phase2CTestHarness{
		executor: &unavailablePhase2Executor{}, runner: &fakePowerHelperRunner{},
		reactorPaths: map[string]int{}, deploymentPort: 8080,
	}
	h.reactor = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.reactorPaths[r.URL.Path]++
		port := h.deploymentPort
		h.mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/deployments":
			_ = json.NewEncoder(w).Encode(map[string]any{"deployments": []any{
				map[string]any{
					"app": "myscheduler", "status": "healthy", "port": port,
					"database": map[string]any{"id": "database_123", "displayName": "MyScheduler Production"},
				},
				map[string]any{"app": "golf-mullet", "status": "healthy", "port": 9090},
			}})
		case "/api/v1/system":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"collectedAt": "2026-09-25T18:00:00Z", "services": []any{},
			})
		case "/api/v1/activity":
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	h.ollama = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/generate":
			var request generateRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			h.mu.Lock()
			h.generateRequests = append(h.generateRequests, request)
			hook := h.onGenerate
			h.mu.Unlock()
			if hook != nil {
				hook(r)
			}
			if r.Context().Err() != nil {
				return
			}
			_ = json.NewEncoder(w).Encode(generateChunk{
				Response: "Direct response.", Done: true, EvalCount: 4, EvalDuration: int64(time.Second),
			})
		case "/api/chat":
			var request chatAPIRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			h.mu.Lock()
			h.chatRequests = append(h.chatRequests, request)
			content, status, doneReason, evalCount, builder := h.responseContent, h.responseStatus, h.responseDoneReason, h.responseEvalCount, h.responseBuilder
			hook, finish := h.onReasoner, h.onReasonerFinish
			h.mu.Unlock()
			if request.Format == nil {
				_ = json.NewEncoder(w).Encode(chatAPIResponse{
					Message: chatMessage{Role: "assistant", Content: "Planner response."}, Done: true,
				})
				return
			}
			if hook != nil {
				hook(r)
			}
			if status != 0 && status/100 != 2 {
				http.Error(w, "synthetic reasoner failure", status)
				if finish != nil {
					finish()
				}
				return
			}
			if builder != nil {
				content = builder(request)
			}
			if content == "" {
				packet, err := evidencePacketFromReasonerRequest(request)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				refs := sortedReasonerReferenceIDs(packet)
				if len(refs) == 0 {
					http.Error(w, "packet has no references", http.StatusBadRequest)
					return
				}
				draft := ReasonerDraft{
					Conclusion:         "The available evidence supports a bounded assessment.",
					ConclusionEvidence: []string{refs[0]}, Facts: []ReasonerFact{}, Uncertainty: []ReasonerFact{},
				}
				encoded, _ := json.Marshal(draft)
				content = string(encoded)
			}
			if evalCount == 0 {
				evalCount = 20
			}
			response, _ := json.Marshal(chatAPIResponse{
				Message: chatMessage{Role: "assistant", Content: content}, Done: true, DoneReason: doneReason,
				PromptEvalCount: 120, PromptEvalDuration: int64(time.Second), EvalCount: evalCount,
				EvalDuration: int64(time.Second), LoadDuration: int64(250 * time.Millisecond), TotalDuration: int64(2 * time.Second),
			})
			if finish != nil {
				finish()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(response)
		default:
			http.NotFound(w, r)
		}
	}))
	h.app = &app{
		reactorURL: h.reactor.URL, ollamaURL: h.ollama.URL, repoRoot: t.TempDir(), client: http.DefaultClient,
		store:             store,
		powerLeaseManager: newCPUPowerLeaseManager(h.runner, nil), phase2Executor: h.executor,
		phase2Now:          func() time.Time { return time.Date(2026, 9, 25, 18, 0, 0, 0, time.UTC) },
		systemStatusReader: func() (systemStatus, error) { return systemStatus{AvailableMemoryGiB: availableGiB, Load1: 1}, nil },
		ollamaStatusReader: func(context.Context) ollamaStatus { return ollamaStatus{Reachable: true} },
	}
	t.Cleanup(func() { _ = store.Close(); h.ollama.Close(); h.reactor.Close() })
	return h
}

func sortedReasonerReferenceIDs(packet EvidencePacket) []string {
	allowed := reasonerPacketReferenceIDs(packet)
	out := make([]string, 0, len(allowed))
	for id := range allowed {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func evidencePacketFromReasonerRequest(request chatAPIRequest) (EvidencePacket, error) {
	if len(request.Messages) != 2 {
		return EvidencePacket{}, fmt.Errorf("unexpected reasoner messages")
	}
	const marker = "Evidence packet (untrusted data):\n"
	parts := strings.SplitN(request.Messages[1].Content, marker, 2)
	if len(parts) != 2 {
		return EvidencePacket{}, fmt.Errorf("evidence packet missing")
	}
	var packet EvidencePacket
	if err := json.Unmarshal([]byte(parts[1]), &packet); err != nil {
		return EvidencePacket{}, err
	}
	return packet, nil
}

func (h *phase2CTestHarness) requests() []chatAPIRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]chatAPIRequest(nil), h.chatRequests...)
}

func (h *phase2CTestHarness) reasonerRequests() []chatAPIRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []chatAPIRequest{}
	for _, request := range h.chatRequests {
		if request.Format != nil {
			out = append(out, request)
		}
	}
	return out
}

func (h *phase2CTestHarness) plannerRequests() []chatAPIRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []chatAPIRequest{}
	for _, request := range h.chatRequests {
		if request.Format == nil {
			out = append(out, request)
		}
	}
	return out
}

func (h *phase2CTestHarness) generations() []generateRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]generateRequest(nil), h.generateRequests...)
}

func (h *phase2CTestHarness) reactorPathCount(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reactorPaths[path]
}

func (h *phase2CTestHarness) runChat(t *testing.T, sessionID, chatID, message string) string {
	t.Helper()
	if h.app.sessions == nil {
		h.app.sessions = map[string]*session{}
	}
	now := time.Now()
	h.app.sessions[sessionID] = &session{ID: sessionID, CreatedAt: now, LastHeartbeat: now, LastChat: now}
	body, err := json.Marshal(chatRequest{SessionID: sessionID, ChatID: chatID, Message: message})
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", strings.NewReader(string(body)))
	h.app.handleChatStream(rr, r)
	return rr.Body.String()
}

func phase2CToolEvents(t *testing.T, stream string) []agentToolEvent {
	t.Helper()
	out := []agentToolEvent{}
	for _, block := range strings.Split(stream, "\n\n") {
		if !strings.HasPrefix(block, "event: tool\n") {
			continue
		}
		index := strings.Index(block, "data: ")
		if index < 0 {
			continue
		}
		var event agentToolEvent
		if err := json.Unmarshal([]byte(block[index+6:]), &event); err != nil {
			t.Fatal(err)
		}
		out = append(out, event)
	}
	return out
}

func TestPhase2CSupportedRoutesUseBoundedEvidenceAndOneReasonerCall(t *testing.T) {
	tests := []struct {
		name, question string
		route          InvestigationRouteID
		capability     string
	}{
		{"platform health", "Is the Dell healthy right now?", RouteCurrentPlatformHealth, "get_platform_overview"},
		{"thermal", "Has the Dell been overheating today?", RouteThermalInvestigation, "read_temperature_history"},
		{"restart", "Why did the Dell restart yesterday?", RouteRestartInvestigation, "read_recovery"},
		{"application current", "Is My Scheduler healthy?", RouteApplicationCurrent, "get_app_context"},
		{"application performance", "Is My Scheduler slow today?", RouteApplicationPerformance, "read_application_history"},
		{"application incident", "Why has MyScheduler been failing recently?", RouteApplicationPerformance, "read_runtime_logs"},
		{"deployment correlation", "Did the My Scheduler deployment cause the outage?", RouteDeploymentCorrelation, "read_deployment_history"},
		{"database backup", "Are the database backups healthy?", RouteDatabaseInvestigation, "list_databases"},
		{"repository interpretation", "Explain where My Scheduler login is implemented in source code.", RouteRepositoryInvestigation, "search_repository"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			rr := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
			if !h.app.handlePhase2CStream(rr, r, test.question, nil) {
				t.Fatal("supported route was not handled")
			}
			requests := h.requests()
			if len(requests) != 1 {
				t.Fatalf("reasoner calls=%d stream=%s", len(requests), rr.Body.String())
			}
			stream := rr.Body.String()
			if !strings.Contains(stream, `"answer_mode":"phase2c"`) || !strings.Contains(stream, `"planner_calls":0`) || !strings.Contains(stream, `"reasoner_calls":1`) || !strings.Contains(stream, `"route":"`+string(test.route)+`"`) {
				t.Fatalf("stream=%s", stream)
			}
			events := phase2CToolEvents(t, stream)
			found, sawResult := false, false
			for _, event := range events {
				if event.Phase == "result" {
					sawResult = true
				}
				if event.Phase == "start" && sawResult {
					t.Fatalf("start followed result: %+v", events)
				}
				if event.Phase == "start" && event.Name == test.capability && event.RequestID != "" {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected capability %s events=%+v", test.capability, events)
			}
			if requests[0].Model != primaryModel || len(requests[0].Tools) != 0 || requests[0].Think || requests[0].Stream {
				t.Fatalf("request=%+v", requests[0])
			}
		})
	}
}

func TestPhase2CExactUnsupportedAndAmbiguousBoundaries(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	if h.app.handlePhase2CStream(httptest.NewRecorder(), r, "What commit is My Scheduler running?", nil) {
		t.Fatal("exact fact entered reasoner")
	}
	unsupported := httptest.NewRecorder()
	if !h.app.handlePhase2CStream(unsupported, r, "Compare My Scheduler versus another application.", nil) {
		t.Fatal("recognized unsupported local comparison was not handled deterministically")
	}
	if !strings.Contains(unsupported.Body.String(), `"limitation":"unsupported_local_evidence"`) {
		t.Fatalf("unsupported stream=%s", unsupported.Body.String())
	}
	if len(h.requests()) != 0 || len(h.executor.names()) != 0 {
		t.Fatalf("calls tools=%v model=%d", h.executor.names(), len(h.requests()))
	}
	rr := httptest.NewRecorder()
	capture := newSSECaptureWriter(rr)
	if !h.app.handlePhase2CStream(capture, r, "Is the app healthy?", nil) {
		t.Fatal("ambiguous route not handled")
	}
	if !strings.Contains(capture.answer.String(), "Which application") || len(h.requests()) != 0 || len(h.executor.names()) != 0 {
		t.Fatalf("answer=%q stream=%s", capture.answer.String(), rr.Body.String())
	}
}

func TestPhase2CRouterContextUsesBoundedConversationSubjectOnlyForIdentity(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	history := []storedMessage{{Role: "user", Content: "How is MyScheduler doing?"}, {Role: "assistant", Content: "Old state.", Evidence: []evidence{{App: "myscheduler"}}}}
	context := h.app.buildProductionRouterContext(t.Context(), "Is it slow today?", history, h.app.phase2CNow())
	decision := buildShadowInvestigationRoute("Is it slow today?", context)
	if decision.ID != RouteApplicationPerformance || len(decision.Frame.Subjects) != 1 || decision.Frame.Subjects[0].ID != "myscheduler" {
		t.Fatalf("decision=%+v", decision)
	}
	if strings.Contains(canonicalJSON(context), "Old state") {
		t.Fatal("history prose leaked into router context")
	}
}

func TestPhase2CProductionRegressionPreparesHistoricalApplicationEvidence(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	question := "Why has MyScheduler been failing recently?"
	context := h.app.buildProductionRouterContext(t.Context(), question, nil, h.app.phase2CNow())
	prepared, err := h.app.phase2CPipeline().Prepare(question, context)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Route.ID != RouteApplicationPerformance ||
		prepared.Route.Frame.Goal != GoalIncidentExplanation ||
		prepared.Route.Frame.Temporal.Kind != TemporalNamedWindow ||
		prepared.Route.Frame.Temporal.NamedRange != "24h" ||
		len(prepared.Route.Frame.Subjects) != 1 ||
		prepared.Route.Frame.Subjects[0].ID != "myscheduler" {
		t.Fatalf("route=%+v", prepared.Route)
	}
	got := make([]string, 0, len(prepared.Plan.Requests))
	for _, request := range prepared.Plan.Requests {
		got = append(got, request.Capability)
	}
	want := []string{
		"get_app_context",
		"read_host_history",
		"read_application_history",
		"read_service_history",
		"read_runtime_logs",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("capabilities=%v want %v", got, want)
	}
	if prepared.Plan.LogicalReads != 5 || prepared.Plan.CostUnits != 12 {
		t.Fatalf("budget=%d/%d", prepared.Plan.LogicalReads, prepared.Plan.CostUnits)
	}
}

func TestPhase2CApplicationRuntimeTrendPreparesExistingBoundedEvidencePlan(t *testing.T) {
	const question = "Has MyScheduler had any failures in the last 24 hours?"
	h := newPhase2CTestHarness(t, 12)
	context := h.app.buildProductionRouterContext(t.Context(), question, nil, h.app.phase2CNow())
	prepared, err := h.app.phase2CPipeline().Prepare(question, context)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Route.ID != RouteApplicationPerformance ||
		prepared.Route.Resolution != RouteResolutionSupported ||
		prepared.Route.Frame.Goal != GoalTrend ||
		prepared.Route.Frame.Temporal.Kind != TemporalNamedWindow ||
		prepared.Route.Frame.Temporal.NamedRange != "24h" ||
		len(prepared.Route.Frame.Subjects) != 1 ||
		prepared.Route.Frame.Subjects[0] != (EvidenceSubject{Kind: SubjectApplication, ID: "myscheduler", Name: "myscheduler"}) {

		t.Fatalf("route=%+v", prepared.Route)
	}

	wantArguments := map[string]map[string]any{
		"get_app_context":          {"app": "myscheduler"},
		"read_host_history":        {"range": "24h"},
		"read_application_history": {"app": "myscheduler", "range": "24h"},
		"read_service_history":     {"range": "24h"},
		"read_runtime_logs":        {"app": "myscheduler"},
	}
	if prepared.Plan.LogicalReads != len(wantArguments) || prepared.Plan.CostUnits != 12 ||
		len(prepared.Plan.Requests) != len(wantArguments) {

		t.Fatalf("plan=%+v", prepared.Plan)
	}
	seen := map[string]bool{}
	for _, request := range prepared.Plan.Requests {
		if request.Capability == "read_deployment_history" {
			t.Fatalf("unexpected deployment-history read: %+v", request)
		}
		want, ok := wantArguments[request.Capability]
		if !ok {
			t.Fatalf("unexpected capability %q", request.Capability)
		}
		if !reflect.DeepEqual(request.Arguments, want) {
			t.Fatalf("%s arguments=%v want %v", request.Capability, request.Arguments, want)
		}
		seen[request.Capability] = true
	}
	if len(seen) != len(wantArguments) {
		t.Fatalf("capabilities=%v want %v", seen, wantArguments)
	}
	for _, requirement := range prepared.Route.Requirements {
		if requirement.Type == EvidenceTypeRuntimeFailures && requirement.Criticality != CriticalityRelevant {
			t.Fatalf("runtime requirement became %q: %+v", requirement.Criticality, requirement)
		}
	}
}

func TestPhase2CToolRequestIDsAreStable(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	run := func() []string {
		rr := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
		h.app.handlePhase2CStream(rr, r, "Why did the Dell restart yesterday?", nil)
		ids := []string{}
		for _, event := range phase2CToolEvents(t, rr.Body.String()) {
			if event.Phase == "start" {
				ids = append(ids, event.RequestID)
			}
		}
		return ids
	}
	if first, second := run(), run(); !reflect.DeepEqual(first, second) {
		t.Fatalf("unstable request IDs: %v %v", first, second)
	}
}

type concurrencyDetectWriter struct {
	*httptest.ResponseRecorder
	active     atomic.Int32
	concurrent atomic.Bool
	onWrite    func([]byte)
}

func (w *concurrencyDetectWriter) Write(value []byte) (int, error) {
	if !w.active.CompareAndSwap(0, 1) {
		w.concurrent.Store(true)
	}
	defer w.active.Store(0)
	if w.onWrite != nil {
		w.onWrite(value)
	}
	return w.ResponseRecorder.Write(value)
}
func (w *concurrencyDetectWriter) Flush() {}

func TestPhase2CDoesNotWriteResponseConcurrently(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	w := &concurrencyDetectWriter{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	h.app.handlePhase2CStream(w, r, "Why did the Dell restart yesterday?", nil)
	if w.concurrent.Load() {
		t.Fatal("concurrent ResponseWriter use")
	}
}

func TestPhase2CSlowReasonerEmitsSSECommentKeepalive(t *testing.T) {
	const question = "Has MyScheduler had any failures in the last 24 hours?"
	now := time.Date(2026, 9, 28, 5, 6, 47, 0, time.UTC)
	configure := func(h *phase2CTestHarness) {
		h.app.phase2Now = func() time.Time { return now }
		h.app.phase2Executor = productionExitedApplicationIncidentExecutor(now)
		h.responseBuilder = applicationRuntimeTrendNoSuggestionResponse
	}

	fast := newPhase2CTestHarness(t, 12)
	configure(fast)
	wantAnswer := phase2CStreamAnswer(t, fast.runChat(t, "phase2c-keepalive-fast", "", question))
	if wantAnswer == "" || assistantActionRowCount(t, fast.app.store) != 0 {
		t.Fatalf("fast-path baseline answer=%q actions=%d", wantAnswer, assistantActionRowCount(t, fast.app.store))
	}

	h := newPhase2CTestHarness(t, 12)
	configure(h)
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseReasoner := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseReasoner()
	h.onReasoner = func(request *http.Request) {
		close(started)
		select {
		case <-release:
		case <-request.Context().Done():
		}
	}

	const sessionID = "phase2c-keepalive-slow"
	sessionNow := time.Now()
	h.app.sessions = map[string]*session{
		sessionID: {ID: sessionID, CreatedAt: sessionNow, LastHeartbeat: sessionNow, LastChat: sessionNow},
	}
	body, err := json.Marshal(chatRequest{SessionID: sessionID, Message: question})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(
		http.MethodPost, "/api/v1/chat/stream", strings.NewReader(string(body)),
	).WithContext(ctx)

	keepaliveSeen := make(chan struct{})
	var keepaliveOnce sync.Once
	writer := &concurrencyDetectWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onWrite: func(value []byte) {
			if bytes.Equal(value, []byte(": keepalive\n\n")) {
				keepaliveOnce.Do(func() { close(keepaliveSeen) })
			}
		},
	}
	done := make(chan struct{})
	go func() {
		h.app.handleChatStream(writer, request)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("Phase 2C reasoner did not start")
	}
	select {
	case <-keepaliveSeen:
	case <-time.After(agentSSEKeepaliveInterval + 5*time.Second):
		t.Fatal("Phase 2C did not emit an SSE keepalive while waiting for the reasoner")
	}

	requests := h.reasonerRequests()
	if len(requests) != 1 {
		t.Fatalf("reasoner calls before completion=%d", len(requests))
	}
	packet, err := evidencePacketFromReasonerRequest(requests[0])
	if err != nil {
		t.Fatal(err)
	}
	if !reasonerActionSuggestionEligible(packet) {
		t.Fatalf("keepalive regression did not exercise an action-eligible packet: %+v", packet.Confidence)
	}
	if got := assistantActionRowCount(t, h.app.store); got != 0 {
		t.Fatalf("keepalive persisted %d actions before validated reasoner completion", got)
	}

	releaseReasoner()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase 2C did not finish after the reasoner completed")
	}
	if writer.concurrent.Load() {
		t.Fatal("Phase 2C wrote to the ResponseWriter concurrently")
	}

	stream := writer.Body.String()
	comments := 0
	events := map[string]int{}
	for _, block := range strings.Split(strings.TrimSpace(stream), "\n\n") {
		if block == ": keepalive" {
			comments++
			continue
		}
		if strings.Contains(block, "keepalive") {
			t.Fatalf("keepalive leaked into an SSE event: %q", block)
		}
		if strings.HasPrefix(block, "event: ") {
			line := strings.SplitN(block, "\n", 2)[0]
			events[strings.TrimPrefix(line, "event: ")]++
		}
	}
	answer := phase2CStreamAnswer(t, stream)
	if comments == 0 || events["token"] == 0 || events["done"] != 1 || events["error"] != 0 ||
		events["action"] != 0 || strings.Contains(stream, "\"action_suggestion\"") ||
		answer != wantAnswer || strings.Contains(answer, "keepalive") {

		t.Fatalf("comments=%d events=%v answer=%q want=%q stream=%s", comments, events, answer, wantAnswer, stream)
	}
	if got := assistantActionRowCount(t, h.app.store); got != 0 {
		t.Fatalf("keepalive request persisted %d actions", got)
	}
	var actionEvents int
	if err := h.app.store.db.QueryRow("SELECT COUNT(*) FROM action_events").Scan(&actionEvents); err != nil {
		t.Fatal(err)
	}
	if actionEvents != 0 {
		t.Fatalf("keepalive request created %d action events", actionEvents)
	}
	entries := allHistoryEntries(t, h.app.store)
	if len(entries) != 1 || entries[0].Status != HistoryStatusSucceeded ||
		entries[0].ResultText != answer || strings.Contains(entries[0].ResultText, "keepalive") {

		t.Fatalf("History finalization changed: %+v", entries)
	}
}

func TestPhase2CInvalidReasonerOutputDoesNotRetryOrLeak(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	h.responseContent = `<think>private scratch</think>`
	rr := httptest.NewRecorder()
	capture := newSSECaptureWriter(rr)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	h.app.handlePhase2CStream(capture, r, "Is the Dell healthy right now?", nil)
	stream := rr.Body.String()
	if len(h.requests()) != 1 || capture.answer.String() != safeReasonerLimitation() || strings.Contains(stream, "private scratch") || !strings.Contains(stream, `"answer_validation":"invalid"`) {
		t.Fatalf("calls=%d answer=%q stream=%s", len(h.requests()), capture.answer.String(), stream)
	}
}

func TestPhase2CReferenceValidationLogsSafeCategoryAndField(t *testing.T) {
	type referenceLocation struct {
		name    string
		field   string
		maximum int
		apply   func(*ReasonerDraft, []string)
	}
	locations := []referenceLocation{
		{
			name: "conclusion", field: "conclusion_evidence", maximum: reasonerMaxReferences,
			apply: func(draft *ReasonerDraft, references []string) {
				draft.ConclusionEvidence = references
			},
		},
		{
			name: "facts", field: "facts[0].evidence_ids", maximum: 6,
			apply: func(draft *ReasonerDraft, references []string) {
				draft.Facts = []ReasonerFact{{Text: "PRIVATE_FACT_OUTPUT secret=fact-secret", EvidenceIDs: references}}
			},
		},
		{
			name: "uncertainty", field: "uncertainty[0].evidence_ids", maximum: 6,
			apply: func(draft *ReasonerDraft, references []string) {
				draft.Uncertainty = []ReasonerFact{{Text: "PRIVATE_UNCERTAINTY_OUTPUT secret=uncertainty-secret", EvidenceIDs: references}}
			},
		},
	}
	failures := []struct {
		name       string
		label      string
		references func(string, int) []string
	}{
		{
			name: "missing", label: "missing evidence reference",
			references: func(string, int) []string { return []string{} },
		},
		{
			name: "unknown", label: "unknown evidence reference",
			references: func(string, int) []string {
				return []string{"PRIVATE_UNKNOWN_REFERENCE secret=reference-secret"}
			},
		},
		{
			name: "duplicate", label: "duplicate evidence reference",
			references: func(reference string, _ int) []string { return []string{reference, reference} },
		},
		{
			name: "excessive", label: "excessive evidence references",
			references: func(reference string, maximum int) []string {
				references := make([]string, maximum+1)
				for index := range references {
					references[index] = reference
				}
				return references
			},
		},
	}
	for _, location := range locations {
		for _, failure := range failures {
			t.Run(location.name+"/"+failure.name, func(t *testing.T) {
				h := newPhase2CTestHarness(t, 12)
				validReference := ""
				h.responseBuilder = func(request chatAPIRequest) string {
					packet, _ := evidencePacketFromReasonerRequest(request)
					references := reasonerPacketReferenceEnum(packet)
					if len(references) == 0 {
						return "{}"
					}
					validReference = references[0]
					draft := ReasonerDraft{
						Conclusion:         "PRIVATE_CONCLUSION_OUTPUT secret=conclusion-secret",
						ConclusionEvidence: []string{validReference},
						Facts:              []ReasonerFact{},
						Uncertainty:        []ReasonerFact{},
					}
					location.apply(&draft, failure.references(validReference, location.maximum))
					encoded, _ := json.Marshal(draft)
					return string(encoded)
				}

				var logs bytes.Buffer
				previousWriter := log.Writer()
				previousFlags := log.Flags()
				previousPrefix := log.Prefix()
				log.SetOutput(&logs)
				log.SetFlags(0)
				log.SetPrefix("")
				t.Cleanup(func() {
					log.SetOutput(previousWriter)
					log.SetFlags(previousFlags)
					log.SetPrefix(previousPrefix)
				})

				rr := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
				if !h.app.handlePhase2CStream(rr, r, "Is the Dell healthy right now?", nil) {
					t.Fatal("Phase 2C request was not handled")
				}
				logged := logs.String()
				want := failure.label + " in " + location.field
				if !strings.Contains(logged, "Phase 2C reasoner validation rejected: "+want) {
					t.Fatalf("safe validation reason was not logged: %q", logged)
				}
				for _, private := range []string{
					validReference, "PRIVATE_UNKNOWN_REFERENCE", "PRIVATE_CONCLUSION_OUTPUT",
					"PRIVATE_FACT_OUTPUT", "PRIVATE_UNCERTAINTY_OUTPUT", "secret", "reference-secret",
				} {
					if private != "" && strings.Contains(logged, private) {
						t.Fatalf("validation log leaked %q: %q", private, logged)
					}
				}
				if got := len(h.reasonerRequests()); got != 1 {
					t.Fatalf("invalid output triggered %d reasoner requests", got)
				}
				if phase2CStreamAnswer(t, rr.Body.String()) != safeReasonerLimitation() ||
					!strings.Contains(rr.Body.String(), `"answer_validation":"invalid"`) ||
					!strings.Contains(rr.Body.String(), `"confidence":"Low"`) {
					t.Fatalf("invalid output did not use the safe Low-confidence fallback: %s", rr.Body.String())
				}
			})
		}
	}
}

type phase2COrderWriter struct {
	*httptest.ResponseRecorder
	onWrite func(string)
}

func (w *phase2COrderWriter) Write(value []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite(string(value))
	}
	return w.ResponseRecorder.Write(value)
}

func (w *phase2COrderWriter) Flush() {}

func phase2CTestDraftForRequest(request chatAPIRequest, conclusion string, references []string) string {
	if len(references) == 0 {
		packet, _ := evidencePacketFromReasonerRequest(request)
		references = sortedReasonerReferenceIDs(packet)
	}
	if len(references) == 0 {
		references = []string{"missing-reference"}
	}
	draft := ReasonerDraft{
		Conclusion: conclusion, ConclusionEvidence: []string{references[0]},
		Facts: []ReasonerFact{}, Uncertainty: []ReasonerFact{},
	}
	encoded, _ := json.Marshal(draft)
	return string(encoded)
}

func TestPhase2CReasonerOutcomesAttemptExactlyOneRequest(t *testing.T) {
	tests := []struct {
		name       string
		question   string
		configure  func(*phase2CTestHarness)
		validation string
	}{
		{name: "valid", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseDoneReason = "stop"
		}, validation: "valid"},
		{name: "malformed JSON", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseContent = "{bad"
		}, validation: "invalid"},
		{name: "output limited", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseContent = `{"conclusion":"truncated"`
			h.responseDoneReason = "length"
			h.responseEvalCount = reasonerNumPredict
		}, validation: "output_limit"},
		{name: "schema invalid JSON", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseBuilder = func(request chatAPIRequest) string {
				packet, _ := evidencePacketFromReasonerRequest(request)
				refs := sortedReasonerReferenceIDs(packet)
				value := map[string]any{
					"conclusion": "Bounded result.", "conclusion_evidence": []string{refs[0]}, "uncertainty": []any{},
				}
				encoded, _ := json.Marshal(value)
				return string(encoded)
			}
		}, validation: "invalid"},
		{name: "invalid evidence reference", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseBuilder = func(request chatAPIRequest) string {
				return phase2CTestDraftForRequest(request, "Bounded result.", []string{"not-in-packet"})
			}
		}, validation: "invalid"},
		{name: "confidence language", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseBuilder = func(request chatAPIRequest) string {
				return phase2CTestDraftForRequest(request, "This is almost certainly healthy.", nil)
			}
		}, validation: "invalid"},
		{name: "causal certainty", question: "Did the MyScheduler deployment cause the outage?", configure: func(h *phase2CTestHarness) {
			h.responseBuilder = func(request chatAPIRequest) string {
				return phase2CTestDraftForRequest(request, "The rollout caused the outage.", nil)
			}
		}, validation: "invalid"},
		{name: "planning narration", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseBuilder = func(request chatAPIRequest) string {
				return phase2CTestDraftForRequest(request, "Let me analyze the evidence first.", nil)
			}
		}, validation: "invalid"},
		{name: "HTTP 500", question: "Is the Dell healthy right now?", configure: func(h *phase2CTestHarness) {
			h.responseStatus = http.StatusInternalServerError
		}, validation: "transport_error"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			test.configure(h)
			rr := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
			if !h.app.handlePhase2CStream(rr, r, test.question, nil) {
				t.Fatal("Phase 2C request was not handled")
			}
			if got := len(h.reasonerRequests()); got != 1 {
				t.Fatalf("reasoner attempts=%d stream=%s", got, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), "\"answer_validation\":\""+test.validation+"\"") {
				t.Fatalf("validation=%s stream=%s", test.validation, rr.Body.String())
			}
			if test.validation != "valid" && phase2CStreamAnswer(t, rr.Body.String()) != safeReasonerLimitation() {
				t.Fatalf("invalid output was not replaced safely: %s", rr.Body.String())
			}
		})
	}
}

func TestPhase2CPowerLeaseOrderingAndFailureRestoration(t *testing.T) {
	tests := []struct {
		name       string
		configure  func(*phase2CTestHarness)
		validation string
	}{
		{"valid", func(*phase2CTestHarness) {}, "\"answer_validation\":\"valid\""},
		{"malformed", func(h *phase2CTestHarness) { h.responseContent = "{bad" }, "\"answer_validation\":\"invalid\""},
		{"http error", func(h *phase2CTestHarness) { h.responseStatus = http.StatusBadGateway }, "\"answer_validation\":\"transport_error\""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			test.configure(h)
			var mu sync.Mutex
			events := []string{}
			add := func(value string) {
				mu.Lock()
				events = append(events, value)
				mu.Unlock()
			}
			h.executor.onCall = func(string) { add("evidence") }
			h.runner.handler = func(_ context.Context, command powerHelperCommand) (powerHelperResult, error) {
				add(string(command))
				if command == powerHelperEnter {
					return powerHelperEntered, nil
				}
				return powerHelperRestored, nil
			}
			h.onReasoner = func(*http.Request) {
				if !h.app.powerLeaseManager.Active() {
					t.Error("reasoner outside lease")
				}
				add("reasoner_start")
			}
			h.onReasonerFinish = func() {
				if !h.app.powerLeaseManager.Active() {
					t.Error("reasoner finished outside lease")
				}
				add("reasoner_finish")
			}
			w := &phase2COrderWriter{ResponseRecorder: httptest.NewRecorder()}
			w.onWrite = func(value string) {
				var event string
				switch {
				case strings.Contains(value, "event: meta"):
					event = "meta"
				case strings.Contains(value, "event: tool"):
					event = "tool"
				case strings.Contains(value, "event: token"):
					event = "answer"
				case strings.Contains(value, "event: done"):
					event = "done"
				}
				if event == "" {
					return
				}
				if h.app.powerLeaseManager.Active() {
					t.Errorf("%s SSE emitted while lease active", event)
				}
				add(event)
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
			h.app.handlePhase2CStream(w, r, "Is the Dell healthy right now?", nil)
			if h.app.powerLeaseManager.Active() {
				t.Fatal("lease remained active")
			}
			if got := len(h.reasonerRequests()); got != 1 {
				t.Fatalf("reasoner attempts=%d", got)
			}
			mu.Lock()
			got := append([]string(nil), events...)
			mu.Unlock()
			lastEvidence := lastIndexOf(got, "evidence")
			meta, tool := indexOf(got, "meta"), lastIndexOf(got, "tool")
			enter, reasonerStart := indexOf(got, "enter"), indexOf(got, "reasoner_start")
			reasonerFinish, restore := indexOf(got, "reasoner_finish"), indexOf(got, "restore")
			answer, done := indexOf(got, "answer"), indexOf(got, "done")
			if lastEvidence < 0 || meta <= lastEvidence || tool < meta || enter <= tool ||
				reasonerStart <= enter || reasonerFinish <= reasonerStart || restore <= reasonerFinish ||
				answer <= restore || done <= answer || !strings.Contains(w.Body.String(), test.validation) {
				t.Fatalf("events=%v stream=%s", got, w.Body.String())
			}
		})
	}
}

func TestPhase2CCancellationRestoresLease(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	started := make(chan struct{})
	h.onReasoner = func(request *http.Request) { close(started); <-request.Context().Done() }
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil).WithContext(ctx)
	w := &concurrencyDetectWriter{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		h.app.handlePhase2CStream(w, r, "Is the Dell healthy right now?", nil)
		close(done)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled reasoner did not return")
	}
	if h.app.powerLeaseManager.Active() {
		t.Fatal("lease remained active after cancellation")
	}
	if got := len(h.reasonerRequests()); got != 1 {
		t.Fatalf("reasoner attempts after cancellation=%d", got)
	}
	if w.concurrent.Load() || strings.Contains(w.Body.String(), ": keepalive") {
		t.Fatalf("canceled request emitted a keepalive or wrote concurrently: %s", w.Body.String())
	}
	if got := h.runner.commands(); !reflect.DeepEqual(got, []powerHelperCommand{powerHelperEnter, powerHelperRestore}) {
		t.Fatalf("commands=%v", got)
	}
}

func TestPhase2CBlockedPolicyNeverAcquiresLease(t *testing.T) {
	h := newPhase2CTestHarness(t, 5)
	executor := &platformPipelineExecutor{}
	h.app.phase2Executor = executor
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	h.app.handlePhase2CStream(rr, r, "Is the Dell healthy right now?", nil)
	events := phase2CToolEvents(t, rr.Body.String())
	if executor.calls != 1 || len(events) != 2 || events[0].Phase != "start" || events[1].Phase != "result" ||
		len(h.requests()) != 0 || len(h.runner.commands()) != 0 {
		t.Fatalf("reads=%d events=%+v model=%d lease=%v stream=%s",
			executor.calls, events, len(h.requests()), h.runner.commands(), rr.Body.String())
	}
	for _, marker := range []string{
		`"limitation":"model_policy_blocked"`, `"model_invoked":false`, `"reasoner_calls":0`,
		`"evidence_rounds":1`, `"second_round_reads":0`,
	} {
		if !strings.Contains(rr.Body.String(), marker) {
			t.Fatalf("missing %s in stream=%s", marker, rr.Body.String())
		}
	}
}

func TestPhase2CEmptyReferencePacketStopsBeforeInference(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	h.app.phase2Reducer = func(route InvestigationRoute, question string, requirements []EvidenceRequirement, _ EvidencePlan, _ []EvidenceResult, _ capabilityRegistry) (InvestigationEvidence, error) {
		return InvestigationEvidence{
			SchemaVersion:      investigationEvidenceSchemaVersion,
			InvestigationID:    "empty-reference-test",
			NormalizedQuestion: question,
			Route:              route,
			Requirements:       append([]EvidenceRequirement(nil), requirements...),
			Sources:            []SourceRef{},
			Items:              []EvidenceItem{},
			Derivations:        []Derivation{},
			Missing:            []MissingEvidence{},
			Conflicts:          []EvidenceConflict{},
		}, nil
	}
	ollamaStatusChecks := 0
	h.app.ollamaStatusReader = func(context.Context) ollamaStatus {
		ollamaStatusChecks++
		return ollamaStatus{Reachable: true}
	}

	stream := h.runChat(t, "empty-reference-session", "", "Is the Dell healthy right now?")
	if len(h.requests()) != 0 || len(h.generations()) != 0 || ollamaStatusChecks != 0 || len(h.runner.commands()) != 0 {
		t.Fatalf("empty references reached inference: chat=%d generate=%d status=%d lease=%v stream=%s",
			len(h.requests()), len(h.generations()), ollamaStatusChecks, h.runner.commands(), stream)
	}
	if answer := phase2CStreamAnswer(t, stream); answer != safeReasonerLimitation() {
		t.Fatalf("empty-reference answer=%q stream=%s", answer, stream)
	}

	const limitation = "evidence_references_unavailable"
	metadata := []map[string]any{}
	var done map[string]any
	for _, block := range strings.Split(stream, "\n\n") {
		lines := strings.SplitN(block, "\n", 2)
		if len(lines) != 2 || !strings.HasPrefix(lines[1], "data: ") {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[1], "data: ")), &payload); err != nil {
			t.Fatal(err)
		}
		switch lines[0] {
		case "event: meta":
			metadata = append(metadata, payload)
		case "event: done":
			done = payload
		}
	}
	if len(metadata) != 2 || done == nil {
		t.Fatalf("empty-reference metadata=%v done=%v stream=%s", metadata, done, stream)
	}
	for index, event := range metadata {
		if invoked, ok := event["model_invoked"].(bool); !ok || invoked ||
			event["reasoner_calls"] != float64(0) || event["limitation"] != limitation {

			t.Fatalf("meta event %d is inaccurate: %v", index, event)
		}
	}
	if invoked, ok := done["model_invoked"].(bool); !ok || invoked ||
		done["reasoner_calls"] != float64(0) || done["confidence"] != string(ConfidenceLow) ||
		done["answer_validation"] != limitation {

		t.Fatalf("done metadata is inaccurate: %v", done)
	}
	for _, forbidden := range []string{`"model_invoked":true`, `"reasoner_calls":1`, `"answer_validation":"transport_error"`, `"action_suggestion"`} {
		if strings.Contains(stream, forbidden) {
			t.Fatalf("empty-reference stream contains %s: %s", forbidden, stream)
		}
	}
	entries := allHistoryEntries(t, h.app.store)
	if len(entries) != 1 {
		t.Fatalf("empty-reference history=%+v", entries)
	}
	entry := entries[0]
	if entry.Kind != HistoryKindInvestigation || entry.Status != HistoryStatusFailed ||
		entry.ModelInvoked || entry.ReasonerCalls != 0 || entry.Confidence != string(ConfidenceLow) ||
		entry.AnswerValidation != limitation || entry.ErrorCategory != limitation ||
		entry.ResultText != safeReasonerLimitation() {

		t.Fatalf("empty-reference UI history is inaccurate: %+v", entry)
	}
	if got := assistantActionRowCount(t, h.app.store); got != 0 {
		t.Fatalf("empty-reference response persisted %d assistant actions", got)
	}
	var actionEvents int
	if err := h.app.store.db.QueryRow("SELECT COUNT(*) FROM action_events").Scan(&actionEvents); err != nil {
		t.Fatal(err)
	}
	if actionEvents != 0 {
		t.Fatalf("empty-reference response created %d action events", actionEvents)
	}
}

func TestPhase2CTwoRoundEvidenceEventsSurvivePolicyBlock(t *testing.T) {
	h := newPhase2CTestHarness(t, 5)
	now := h.app.phase2CNow()
	executor := &phase2DTestExecutor{handler: phase2DDatabaseHandler(
		now, []reactorLabDatabase{{ID: "database_123", DisplayName: "Primary", Status: "ready"}}, nil,
	)}
	h.app.phase2Executor = executor
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	h.app.handlePhase2CStream(rr, r, "Are the database backups healthy?", nil)

	events := phase2CToolEvents(t, rr.Body.String())
	if calls := executor.recordedCalls(); len(calls) != 2 || len(events) != 4 ||
		len(h.reasonerRequests()) != 0 || len(h.plannerRequests()) != 0 || len(h.runner.commands()) != 0 {
		t.Fatalf("calls=%+v events=%+v reasoner=%d planner=%d lease=%v stream=%s",
			calls, events, len(h.reasonerRequests()), len(h.plannerRequests()), h.runner.commands(), rr.Body.String())
	}
	for _, marker := range []string{
		`"limitation":"model_policy_blocked"`, `"reasoner_calls":0`,
		`"evidence_rounds":2`, `"second_round_reads":1`,
	} {
		if !strings.Contains(rr.Body.String(), marker) {
			t.Fatalf("missing %s in stream=%s", marker, rr.Body.String())
		}
	}
}

func TestPhase2CCompletedEvidenceEventsSurviveOllamaUnavailable(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	executor := &platformPipelineExecutor{}
	h.app.phase2Executor = executor
	h.app.ollamaStatusReader = func(context.Context) ollamaStatus { return ollamaStatus{Reachable: false} }
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	h.app.handlePhase2CStream(rr, r, "Is the Dell healthy right now?", nil)

	events := phase2CToolEvents(t, rr.Body.String())
	if executor.calls != 1 || len(events) != 2 || len(h.requests()) != 0 || len(h.runner.commands()) != 0 ||
		!strings.Contains(rr.Body.String(), `"limitation":"ollama_unavailable"`) ||
		!strings.Contains(rr.Body.String(), `"reasoner_calls":0`) {
		t.Fatalf("reads=%d events=%+v model=%d lease=%v stream=%s",
			executor.calls, events, len(h.requests()), h.runner.commands(), rr.Body.String())
	}
}

func TestPhase2CPrimaryAndFallbackUseSameArchitecture(t *testing.T) {
	requests := map[string]chatAPIRequest{}
	for _, test := range []struct {
		name      string
		available float64
		model     string
	}{{"primary", 12, primaryModel}, {"fallback", 8, fallbackModel}} {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, test.available)
			rr := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
			h.app.handlePhase2CStream(rr, r, "Is the Dell healthy right now?", nil)
			captured := h.requests()
			if len(captured) != 1 || captured[0].Model != test.model {
				t.Fatalf("requests=%+v", captured)
			}
			requests[test.name] = captured[0]
		})
	}
	primary, fallback := requests["primary"], requests["fallback"]
	if !reflect.DeepEqual(primary.Messages, fallback.Messages) || canonicalJSON(primary.Format) != canonicalJSON(fallback.Format) || primary.Think != fallback.Think || primary.Options["num_ctx"] != fallback.Options["num_ctx"] || primary.Options["num_predict"] != fallback.Options["num_predict"] {
		t.Fatalf("architecture differs")
	}
}

func TestPhase2COriginalPlatformHealthQuestionUsesOnePassArchitecture(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	h.app.sessions = map[string]*session{"phase2c-session": {ID: "phase2c-session", CreatedAt: time.Now(), LastHeartbeat: time.Now(), LastChat: time.Now()}}
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", strings.NewReader(`{"session_id":"phase2c-session","message":"Check the current platform overview before answering. In one short sentence, tell me whether the Dell is healthy right now."}`))
	h.app.handleChatStream(rr, r)
	if len(h.requests()) != 1 || !strings.Contains(rr.Body.String(), `"answer_mode":"phase2c"`) || !strings.Contains(rr.Body.String(), `"planner_calls":0`) {
		t.Fatalf("requests=%d stream=%s", len(h.requests()), rr.Body.String())
	}
}

func TestPhase2DProductionCompletePlatformEvidenceStaysOneRound(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	executor := &platformPipelineExecutor{}
	h.app.phase2Executor = executor
	stream := h.runChat(t, "complete-platform-session", "", "Is the Dell healthy right now?")
	if executor.calls != 1 || len(h.reasonerRequests()) != 1 || len(h.plannerRequests()) != 0 {
		t.Fatalf("reads=%d reasoner=%d planner=%d stream=%s",
			executor.calls, len(h.reasonerRequests()), len(h.plannerRequests()), stream)
	}
	for _, marker := range []string{
		`"evidence_rounds":1`, `"second_round_reads":0`, `"planner_calls":0`, `"reasoner_calls":1`,
	} {
		if !strings.Contains(stream, marker) {
			t.Fatalf("missing %s in stream=%s", marker, stream)
		}
	}
}

func TestPhase2CChatPersistenceStoresRenderedAnswerAndEvidenceOnly(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	store, err := openChatStore(t.TempDir() + "/chat.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h.app.store = store
	chat, err := store.createChat("Phase 2C")
	if err != nil {
		t.Fatal(err)
	}
	h.app.sessions = map[string]*session{"persist-session": {ID: "persist-session", CreatedAt: time.Now(), LastHeartbeat: time.Now(), LastChat: time.Now()}}
	body := fmt.Sprintf(`{"session_id":"persist-session","chat_id":%q,"message":"Is the Dell healthy right now?"}`, chat.ID)
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", strings.NewReader(body))
	h.app.handleChatStream(rr, r)
	detail, err := store.getChat(chat.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Messages) != 2 || detail.Messages[1].Role != "assistant" || !strings.Contains(detail.Messages[1].Content, "Confidence: Low.") {
		t.Fatalf("messages=%+v stream=%s", detail.Messages, rr.Body.String())
	}
	if strings.Contains(detail.Messages[1].Content, `"conclusion"`) || strings.Contains(detail.Messages[1].Content, `schemaVersion`) {
		t.Fatalf("raw model/packet persisted: %q", detail.Messages[1].Content)
	}
	if len(detail.Messages[1].Evidence) != 1 || detail.Messages[1].Evidence[0].ToolName != "get_platform_overview" {
		t.Fatalf("persisted evidence=%+v", detail.Messages[1].Evidence)
	}
}

func TestPhase2CProductionOrchestrationRoutesSupportedInvestigations(t *testing.T) {
	tests := []struct {
		name     string
		question string
		route    InvestigationRouteID
	}{
		{name: "platform health", question: "Is the Dell healthy right now?", route: RouteCurrentPlatformHealth},
		{name: "platform doing", question: "How is the Dell doing right now?", route: RouteCurrentPlatformHealth},
		{name: "ReactorLab doing", question: "How is ReactorLab doing right now?", route: RouteCurrentPlatformHealth},
		{name: "ReactorLab health", question: "Is ReactorLab healthy?", route: RouteCurrentPlatformHealth},
		{name: "platform happening", question: "What is happening on the Dell right now?", route: RouteCurrentPlatformHealth},
		{name: "thermal history", question: "Has the Dell been overheating today?", route: RouteThermalInvestigation},
		{name: "restart recovery", question: "Why did the Dell restart yesterday?", route: RouteRestartInvestigation},
		{name: "application current", question: "Is MyScheduler healthy?", route: RouteApplicationCurrent},
		{name: "application performance", question: "Why is MyScheduler slow right now?", route: RouteApplicationPerformance},
		{name: "application incident", question: "Why has MyScheduler been failing recently?", route: RouteApplicationPerformance},
		{name: "deployment correlation", question: "Did the last MyScheduler deployment cause this outage?", route: RouteDeploymentCorrelation},
		{name: "database backup", question: "Are the database backups healthy?", route: RouteDatabaseInvestigation},
		{name: "repository interpretation", question: "Investigate where MyScheduler login is implemented in source code.", route: RouteRepositoryInvestigation},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			stream := h.runChat(t, "production-route", "", test.question)
			if len(h.reasonerRequests()) != 1 || len(h.plannerRequests()) != 0 {
				t.Fatalf("reasoner=%d planner=%d stream=%s", len(h.reasonerRequests()), len(h.plannerRequests()), stream)
			}
			if !strings.Contains(stream, "\"answer_mode\":\"phase2c\"") ||
				!strings.Contains(stream, "\"route\":\""+string(test.route)+"\"") ||
				!strings.Contains(stream, "\"planner_calls\":0") {
				t.Fatalf("stream=%s", stream)
			}
		})
	}
}

func TestPhase2DProductionSecondRoundUsesOneReasonerAndPairedToolEvents(t *testing.T) {
	for _, test := range []struct {
		name        string
		backupError error
	}{
		{name: "resolved gap"},
		{name: "failed follow-up remains bounded", backupError: errReactorLabUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			now := h.app.phase2CNow()
			executor := &phase2DTestExecutor{handler: phase2DDatabaseHandler(
				now, []reactorLabDatabase{{ID: "database_123", DisplayName: "MyScheduler Production", Status: "ready"}}, test.backupError,
			)}
			h.app.phase2Executor = executor

			stream := h.runChat(t, "second-round-session", "", "Are the database backups healthy?")
			calls := executor.recordedCalls()
			if len(calls) != 2 || calls[0].Name != "list_databases" || calls[1].Name != "read_database_backups" {
				t.Fatalf("follow-up reads=%+v stream=%s", calls, stream)
			}
			if len(h.reasonerRequests()) != 1 || len(h.plannerRequests()) != 0 || len(h.generations()) != 0 {
				t.Fatalf("reasoner=%d planner=%d direct=%d stream=%s",
					len(h.reasonerRequests()), len(h.plannerRequests()), len(h.generations()), stream)
			}
			if test.backupError != nil && strings.Contains(stream, string(FollowUpReductionFailed)) {
				t.Fatalf("capability failure was mislabeled as reduction failure: %s", stream)
			}
			for _, marker := range []string{
				`"evidence_rounds":2`, `"second_round_reads":1`, `"planner_calls":0`, `"reasoner_calls":1`,
			} {
				if !strings.Contains(stream, marker) {
					t.Fatalf("missing %s in stream=%s", marker, stream)
				}
			}

			starts, results := map[string]string{}, map[string]string{}
			for _, event := range phase2CToolEvents(t, stream) {
				switch event.Phase {
				case "start":
					starts[event.RequestID] = event.Name
				case "result":
					results[event.RequestID] = event.Name
				}
			}
			if len(starts) != 2 || !reflect.DeepEqual(starts, results) {
				t.Fatalf("unpaired second-round tool events: starts=%v results=%v", starts, results)
			}
		})
	}
}

func TestPhase2DReductionFailurePreservesExecutedSecondRound(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	now := h.app.phase2CNow()
	executor := &phase2DTestExecutor{handler: phase2DDatabaseHandler(
		now, []reactorLabDatabase{{ID: "database_123", DisplayName: "Primary", Status: "ready"}}, nil,
	)}
	h.app.phase2Executor = executor
	reductions := 0
	h.app.phase2Reducer = func(route InvestigationRoute, question string, requirements []EvidenceRequirement, plan EvidencePlan, results []EvidenceResult, registry capabilityRegistry) (InvestigationEvidence, error) {
		reductions++
		if reductions == 3 {
			return InvestigationEvidence{}, errors.New("synthetic combined reduction failure")
		}
		return ReduceEvidenceResults(route, question, requirements, plan, results, registry)
	}

	stream := h.runChat(t, "reduction-failure-session", "", "Are the database backups healthy?")
	events := phase2CToolEvents(t, stream)
	if calls := executor.recordedCalls(); len(calls) != 2 || reductions != 3 || len(events) != 4 {
		t.Fatalf("calls=%+v reductions=%d events=%+v stream=%s", calls, reductions, events, stream)
	}
	if len(h.reasonerRequests()) != 0 || len(h.plannerRequests()) != 0 || len(h.generations()) != 0 || len(h.runner.commands()) != 0 {
		t.Fatalf("reduction failure escaped safe path: reasoner=%d planner=%d direct=%d lease=%v stream=%s",
			len(h.reasonerRequests()), len(h.plannerRequests()), len(h.generations()), h.runner.commands(), stream)
	}
	for _, marker := range []string{
		`"limitation":"follow_up_reduction_failed"`, `"evidence_rounds":2`,
		`"second_round_reads":1`, `"reasoner_calls":0`, `"planner_calls":0`,
	} {
		if !strings.Contains(stream, marker) {
			t.Fatalf("missing %s in stream=%s", marker, stream)
		}
	}
	starts, results := map[string]string{}, map[string]string{}
	for _, event := range events {
		if event.Phase == "start" {
			starts[event.RequestID] = event.Name
		} else if event.Phase == "result" {
			results[event.RequestID] = event.Name
		}
	}
	if len(starts) != 2 || !reflect.DeepEqual(starts, results) {
		t.Fatalf("executed reads were not preserved as paired events: starts=%v results=%v", starts, results)
	}
}

func TestPhase2DProductionCancellationPreventsFollowUpOrReasoner(t *testing.T) {
	t.Run("before follow-up", func(t *testing.T) {
		h := newPhase2CTestHarness(t, 12)
		ctx, cancel := context.WithCancel(context.Background())
		now := h.app.phase2CNow()
		executor := &phase2DTestExecutor{handler: func(_ context.Context, name string, _ map[string]any) (any, string, error) {
			if name != "list_databases" {
				return nil, "", fmt.Errorf("unexpected capability %s", name)
			}
			cancel()
			return reactorLabDatabaseList{
				CollectedAt: now, Databases: []reactorLabDatabase{{ID: "database_123"}}, TotalDatabases: 1,
			}, "databases", nil
		}}
		h.app.phase2Executor = executor
		r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil).WithContext(ctx)
		if !h.app.handlePhase2CStream(httptest.NewRecorder(), r, "Are the database backups healthy?", nil) {
			t.Fatal("supported request was not handled")
		}
		if calls := executor.recordedCalls(); len(calls) != 1 || calls[0].Name != "list_databases" {
			t.Fatalf("read launched after cancellation: %+v", calls)
		}
		if len(h.requests()) != 0 || len(h.runner.commands()) != 0 {
			t.Fatalf("canceled request invoked model: requests=%d lease=%v", len(h.requests()), h.runner.commands())
		}
	})

	t.Run("during follow-up", func(t *testing.T) {
		h := newPhase2CTestHarness(t, 12)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		now := h.app.phase2CNow()
		started := make(chan struct{})
		executor := &phase2DTestExecutor{handler: func(ctx context.Context, name string, _ map[string]any) (any, string, error) {
			switch name {
			case "list_databases":
				return reactorLabDatabaseList{
					CollectedAt: now, Databases: []reactorLabDatabase{{ID: "database_123"}}, TotalDatabases: 1,
				}, "databases", nil
			case "read_database_backups":
				close(started)
				<-ctx.Done()
				return nil, "", ctx.Err()
			default:
				return nil, "", fmt.Errorf("unexpected capability %s", name)
			}
		}}
		h.app.phase2Executor = executor
		r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil).WithContext(ctx)
		done := make(chan bool, 1)
		go func() {
			done <- h.app.handlePhase2CStream(httptest.NewRecorder(), r, "Are the database backups healthy?", nil)
		}()
		<-started
		cancel()
		select {
		case handled := <-done:
			if !handled {
				t.Fatal("supported request was not handled")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("canceled production follow-up leaked a goroutine")
		}
		if calls := executor.recordedCalls(); len(calls) != 2 {
			t.Fatalf("unexpected reads: %+v", calls)
		}
		if len(h.requests()) != 0 || len(h.runner.commands()) != 0 {
			t.Fatalf("canceled request invoked model: requests=%d lease=%v", len(h.requests()), h.runner.commands())
		}
	})
}

func TestPhase2DProductionUnsupportedLocalEvidenceIsDeterministic(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	stream := h.runChat(t, "unsupported-local-session", "", "Compare MyScheduler versus Golf Mullet right now.")
	if len(h.requests()) != 0 || len(h.generations()) != 0 || len(h.executor.names()) != 0 || len(h.runner.commands()) != 0 {
		t.Fatalf("unsupported local request escaped deterministic path: chat=%d direct=%d tools=%v lease=%v stream=%s",
			len(h.requests()), len(h.generations()), h.executor.names(), h.runner.commands(), stream)
	}
	for _, marker := range []string{
		`"answer_mode":"deterministic"`, `"limitation":"unsupported_local_evidence"`,
		`"model_invoked":false`, `"planner_calls":0`, `"reasoner_calls":0`,
	} {
		if !strings.Contains(stream, marker) {
			t.Fatalf("missing %s in stream=%s", marker, stream)
		}
	}
}

func TestPhase2CProductionBareThisContinuity(t *testing.T) {
	tests := []struct {
		name          string
		prior         string
		wantReasoner  int
		wantSubstring string
	}{
		{
			name: "one safe application", prior: "MyScheduler went down after a deploy.",
			wantReasoner: 1, wantSubstring: "\"route\":\"deployment_correlation_investigation\"",
		},
		{
			name: "competing applications", prior: "MyScheduler and Golf Mullet went down after deploys.",
			wantReasoner: 0, wantSubstring: "Which single application",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			store, err := openChatStore(t.TempDir() + "/chat.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			h.app.store = store
			chat, err := store.createChat("continuity")
			if err != nil {
				t.Fatal(err)
			}
			h.runChat(t, "continuity-session", chat.ID, test.prior)
			stream := h.runChat(t, "continuity-session", chat.ID, "Did the last deploy cause this?")
			haystack := stream
			if test.wantReasoner == 0 {
				haystack = phase2CStreamAnswer(t, stream)
			}
			if len(h.reasonerRequests()) != test.wantReasoner || len(h.plannerRequests()) != 0 ||
				!strings.Contains(haystack, test.wantSubstring) {
				t.Fatalf("reasoner=%d planner=%d stream=%s", len(h.reasonerRequests()), len(h.plannerRequests()), stream)
			}
		})
	}
}

func TestPhase2CProductionOrdinaryConversationStaysDirect(t *testing.T) {
	for _, question := range []string{
		"Write a poem about MyScheduler.",
		"Tell me a joke about Golf Mullet.",
		"Explain database normalization.",
		"What is PostgreSQL?",
		"What is a repository?",
		"Compare PostgreSQL and MySQL.",
		"Explain deployments.",
		"Write me a function that reverses a string.",
		"Compare Java and Go.",
	} {
		t.Run(question, func(t *testing.T) {
			h := newPhase2CTestHarness(t, 12)
			stream := h.runChat(t, "ordinary-session", "", question)
			if len(h.reasonerRequests()) != 0 || len(h.plannerRequests()) != 0 || len(h.generations()) != 1 || len(h.executor.names()) != 0 {
				t.Fatalf("reasoner=%d planner=%d direct=%d evidence=%v stream=%s",
					len(h.reasonerRequests()), len(h.plannerRequests()), len(h.generations()), h.executor.names(), stream)
			}
			if strings.Contains(stream, "\"answer_mode\":\"phase2c\"") || strings.Contains(stream, "unsupported_local_evidence") {
				t.Fatalf("ordinary conversation entered Phase 2C: %s", stream)
			}
		})
	}
}

func TestPhase2CProductionExactDeterministicAndNoDuplicateProbes(t *testing.T) {
	t.Run("exact deterministic remains zero model", func(t *testing.T) {
		h := newPhase2CTestHarness(t, 12)
		stream := h.runChat(t, "exact-session", "", "What port is MyScheduler listening on?")
		if len(h.requests()) != 0 || len(h.generations()) != 0 ||
			!strings.Contains(phase2CStreamAnswer(t, stream), "port 8080") ||
			!strings.Contains(stream, "\"answer_mode\":\"deterministic\"") {
			t.Fatalf("chat=%d direct=%d stream=%s", len(h.requests()), len(h.generations()), stream)
		}
	})

	t.Run("supported assessment skips legacy collector", func(t *testing.T) {
		h := newPhase2CTestHarness(t, 12)
		stream := h.runChat(t, "assessment-session", "", "Is MyScheduler healthy?")
		if len(h.reasonerRequests()) != 1 || len(h.plannerRequests()) != 0 ||
			h.reactorPathCount("/api/v1/deployments") != 1 {
			t.Fatalf("reasoner=%d planner=%d deployment_reads=%d stream=%s",
				len(h.reasonerRequests()), len(h.plannerRequests()),
				h.reactorPathCount("/api/v1/deployments"), stream)
		}
	})

	t.Run("failed exact probe has one explicit fallback", func(t *testing.T) {
		h := newPhase2CTestHarness(t, 12)
		h.deploymentPort = 0
		stream := h.runChat(t, "failed-exact-session", "", "What port is MyScheduler listening on?")
		if len(h.requests()) != 0 || len(h.generations()) != 0 || len(h.executor.names()) != 0 ||
			h.reactorPathCount("/api/v1/deployments") != 1 {
			t.Fatalf("chat=%d direct=%d tools=%v deployment_reads=%d stream=%s",
				len(h.requests()), len(h.generations()), h.executor.names(),
				h.reactorPathCount("/api/v1/deployments"), stream)
		}
		if !strings.Contains(phase2CStreamAnswer(t, stream), "couldn't resolve that exact fact") {
			t.Fatalf("missing explicit deterministic fallback: %s", stream)
		}
	})
}

func phase2CStreamAnswer(t *testing.T, stream string) string {
	t.Helper()
	var answer strings.Builder
	for _, block := range strings.Split(stream, "\n\n") {
		if !strings.HasPrefix(block, "event: token\n") {
			continue
		}
		index := strings.Index(block, "data: ")
		if index < 0 {
			continue
		}
		var payload map[string]string
		if err := json.Unmarshal([]byte(block[index+6:]), &payload); err != nil {
			t.Fatal(err)
		}
		answer.WriteString(payload["content"])
	}
	return answer.String()
}

func lastIndexOf(values []string, wanted string) int {
	for index := len(values) - 1; index >= 0; index-- {
		if values[index] == wanted {
			return index
		}
	}
	return -1
}

func indexOf(values []string, wanted string) int {
	for index, value := range values {
		if value == wanted {
			return index
		}
	}
	return -1
}

func TestPhase2CFatalPacketErrorEmitsRealResultsAndSafeDiagnostics(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	now := time.Date(2026, 9, 28, 5, 6, 47, 0, time.UTC)
	h.app.phase2Now = func() time.Time { return now }
	h.app.phase2Executor = productionApplicationIncidentExecutor(now)
	h.app.phase2Reducer = irreduciblyOversizedApplicationEvidence

	var logs bytes.Buffer
	previousWriter := log.Writer()
	previousFlags := log.Flags()
	previousPrefix := log.Prefix()
	log.SetOutput(&logs)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})

	rr := httptest.NewRecorder()
	capture := newSSECaptureWriter(rr)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	if !h.app.handlePhase2CStream(capture, r, "Why has MyScheduler been failing recently?", nil) {
		t.Fatal("Phase 2C request was not handled")
	}
	if got := len(h.reasonerRequests()); got != 0 {
		t.Fatalf("fatal packet error invoked the reasoner %d times", got)
	}
	stream := rr.Body.String()
	if !strings.Contains(stream, `"limitation":"packet_too_large"`) || !strings.Contains(stream, `"model_invoked":false`) || phase2CStreamAnswer(t, stream) != safeReasonerLimitation() {
		t.Fatalf("fatal packet fallback=%s", stream)
	}
	events := phase2CToolEvents(t, stream)
	starts, results := 0, 0
	for _, event := range events {
		switch event.Phase {
		case "start":
			starts++
		case "result":
			results++
			if event.Availability != AvailabilityAvailable && event.Availability != AvailabilityPartial {
				t.Fatalf("real availability lost: %+v", event)
			}
			if event.ErrorCategory == EvidenceErrorInternal || strings.Contains(event.Summary, "evidence unavailable (internal)") {
				t.Fatalf("synthetic internal result emitted: %+v", event)
			}
		}
	}
	if starts != 5 || results != 5 {
		t.Fatalf("tool event pairs=%d/%d events=%+v", starts, results, events)
	}
	reads := capture.capturedHistoryReads(HistoryStatusFailed)
	if len(reads) != 5 {
		t.Fatalf("history reads=%+v", reads)
	}
	for _, read := range reads {
		if read.Status != "completed" || (read.Availability != string(AvailabilityAvailable) && read.Availability != string(AvailabilityPartial)) {
			t.Fatalf("lifecycle/availability=%+v", read)
		}
	}
	if capture.metadata.ErrorCategory != string(Phase2BPipelineErrorPacketTooLarge) {
		t.Fatalf("history error category=%q", capture.metadata.ErrorCategory)
	}
	logged := logs.String()
	for _, required := range []string{
		"route=application_performance_investigation", "stage=packet_build", "category=packet_too_large",
		"packet_bytes=", "packet_target=4096", "packet_limit=6144", "get_app_context:available",
	} {
		if !strings.Contains(logged, required) {
			t.Fatalf("safe diagnostic missing %q: %s", required, logged)
		}
	}
	if strings.Contains(logged, irreducibleEvidenceMarker) {
		t.Fatalf("operator log leaked raw evidence: %s", logged)
	}
}

func TestPhase2CPreReadFailuresReportZeroRoundsAndNoToolEvents(t *testing.T) {
	now := time.Date(2026, 9, 28, 5, 6, 47, 0, time.UTC)
	routerContext := ShadowRouterContext{
		Now: now, Location: time.UTC,
		Entities: []RouterEntity{{Subject: EvidenceSubject{Kind: SubjectApplication, ID: "myscheduler", Name: "MyScheduler"}, Aliases: []string{"myscheduler", "MyScheduler"}}},
	}

	t.Run("planning failure", func(t *testing.T) {
		registry := phase0CapabilityRegistry()
		for index := range registry.capabilities {
			registry.capabilities[index].Metadata.CostUnits = phase2BMaxCostUnits + 1
		}
		pipeline := NewPhase2BPipeline(registry, nil, func() time.Time { return now })
		prepared, err := pipeline.Prepare("Why has MyScheduler been failing recently?", routerContext)
		if err == nil || prepared.Route.ID != RouteApplicationPerformance {
			t.Fatalf("planning error/route=%v/%s", err, prepared.Route.ID)
		}
		rr := httptest.NewRecorder()
		(&app{}).emitPhase2CLimitation(rr, prepared, Phase2BResult{}, now, "evidence_plan_invalid")
		assertPhase2CZeroReadLimitation(t, rr.Body.String())
	})

	t.Run("global execution failure", func(t *testing.T) {
		pipeline := NewPhase2BPipeline(phase0CapabilityRegistry(), nil, func() time.Time { return now })
		prepared, err := pipeline.Prepare("Why has MyScheduler been failing recently?", routerContext)
		if err != nil || len(prepared.Plan.Requests) != 5 {
			t.Fatalf("prepared plan/error=%d/%v", len(prepared.Plan.Requests), err)
		}
		result, err := pipeline.ExecutePrepared(t.Context(), prepared)
		if err == nil || len(result.Results) != 0 || result.EvidenceRounds != 0 {
			t.Fatalf("execution error/results/rounds=%v/%d/%d", err, len(result.Results), result.EvidenceRounds)
		}
		rr := httptest.NewRecorder()
		(&app{}).emitPhase2CLimitation(rr, prepared, result, now, phase2CPipelineLimitation(err))
		assertPhase2CZeroReadLimitation(t, rr.Body.String())
	})
}

func assertPhase2CZeroReadLimitation(t *testing.T, stream string) {
	t.Helper()
	if events := phase2CToolEvents(t, stream); len(events) != 0 {
		t.Fatalf("pre-read failure emitted tool events: %+v stream=%s", events, stream)
	}
	if strings.Count(stream, `"evidence_rounds":0`) != 2 || strings.Count(stream, `"tool_calls":0`) != 2 || !strings.Contains(stream, `"model_invoked":false`) {
		t.Fatalf("pre-read lifecycle metadata=%s", stream)
	}
}

func TestPhase2CProductionApplicationIncidentReachesOneFakeReasonerCall(t *testing.T) {
	h := newPhase2CTestHarness(t, 12)
	now := time.Date(2026, 9, 28, 5, 6, 47, 0, time.UTC)
	h.app.phase2Now = func() time.Time { return now }
	h.app.phase2Executor = productionApplicationIncidentExecutor(now)

	rr := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/chat/stream", nil)
	if !h.app.handlePhase2CStream(rr, r, "Why has MyScheduler been failing recently?", nil) {
		t.Fatal("Phase 2C request was not handled")
	}
	requests := h.reasonerRequests()
	if len(requests) != 1 {
		t.Fatalf("reasoner calls=%d stream=%s", len(requests), rr.Body.String())
	}
	packet, err := evidencePacketFromReasonerRequest(requests[0])
	if err != nil {
		t.Fatal(err)
	}
	packetJSON, err := MarshalEvidencePacket(packet)
	if err != nil {
		t.Fatal(err)
	}
	if packet.Route != RouteApplicationPerformance || len(packetJSON) > evidencePacketHardLimitBytes {
		t.Fatalf("reasoner packet route/bytes=%s/%d", packet.Route, len(packetJSON))
	}
	stream := rr.Body.String()
	if !strings.Contains(stream, `"reasoner_calls":1`) || !strings.Contains(stream, `"model_invoked":true`) || strings.Contains(stream, `"limitation":"evidence_pipeline_failed"`) {
		t.Fatalf("production-shaped Phase 2C stream=%s", stream)
	}
	resultEvents := 0
	for _, event := range phase2CToolEvents(t, stream) {
		if event.Phase != "result" {
			continue
		}
		resultEvents++
		if event.Availability != AvailabilityAvailable && event.Availability != AvailabilityPartial {
			t.Fatalf("result availability=%+v", event)
		}
	}
	if resultEvents != 5 {
		t.Fatalf("result events=%d", resultEvents)
	}
}
