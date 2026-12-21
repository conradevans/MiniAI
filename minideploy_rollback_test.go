package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func rollbackIdentityWire(binding DeploymentBinding) miniDeployRollbackIdentity {
	return miniDeployRollbackIdentity{
		IdentityVersion: binding.IdentityVersion,
		Fingerprint:     binding.Fingerprint,
		CommitSHA:       binding.CommitSHA,
		ActivatedAt:     binding.ActivatedAt,
	}
}

func TestMiniDeployRollbackClientPlansObservesAndExecutesBoundTransition(t *testing.T) {
	arguments := rollbackTestArguments()
	active := arguments.ExpectedPrevious
	active.Fingerprint = "sha256:" + strings.Repeat("3", 64)
	active.ActivatedAt = active.ActivatedAt.Add(2)
	requests := []string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/rollback-plan"):
			_ = json.NewEncoder(w).Encode(miniDeployRollbackPlanResponse{
				App: "myscheduler", Current: rollbackIdentityWire(arguments.ExpectedCurrent),
				Previous: rollbackIdentityWire(arguments.ExpectedPrevious),
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/identity"):
			_ = json.NewEncoder(w).Encode(miniDeployDeploymentIdentityResponse{
				App: "myscheduler", Current: rollbackIdentityWire(active),
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rollback"):
			var request struct {
				ExpectedCurrentFingerprint  string `json:"expectedCurrentFingerprint"`
				ExpectedPreviousFingerprint string `json:"expectedPreviousFingerprint"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
				request.ExpectedCurrentFingerprint != arguments.ExpectedCurrent.Fingerprint ||
				request.ExpectedPreviousFingerprint != arguments.ExpectedPrevious.Fingerprint {

				t.Fatalf("rollback request=%+v err=%v", request, err)
			}
			_ = json.NewEncoder(w).Encode(miniDeployRollbackResponse{
				Status: "succeeded", App: "myscheduler",
				AuthorizedPrevious: rollbackIdentityWire(arguments.ExpectedPrevious),
				Active:             rollbackIdentityWire(active),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := newMiniDeployRollbackClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	planned, err := client.PlanRollback(context.Background(), "myscheduler")
	if err != nil || planned != arguments {
		t.Fatalf("plan=%+v err=%v", planned, err)
	}
	observed, err := client.CurrentDeployment(context.Background(), "myscheduler")
	if err != nil || observed != active {
		t.Fatalf("observation=%+v err=%v", observed, err)
	}
	result, err := client.RollbackDeployment(context.Background(), "myscheduler", arguments)
	if err != nil || result != active {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	want := []string{
		"GET /internal/miniai/deployments/myscheduler/rollback-plan",
		"GET /internal/miniai/deployments/myscheduler/identity",
		"POST /internal/miniai/deployments/myscheduler/rollback",
	}
	if strings.Join(requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests=%v", requests)
	}
}

func TestMiniDeployRollbackClientTreatsStaleAndMismatchedSuccessSafely(t *testing.T) {
	arguments := rollbackTestArguments()
	tests := []struct {
		name         string
		status       int
		response     any
		precondition bool
	}{
		{
			name: "stale precondition", status: http.StatusConflict,
			response:     miniDeployRollbackErrorResponse{Status: "rejected", Category: "precondition_changed"},
			precondition: true,
		},
		{
			name: "mismatched active result", status: http.StatusOK,
			response: miniDeployRollbackResponse{
				Status: "succeeded", App: "myscheduler",
				AuthorizedPrevious: rollbackIdentityWire(arguments.ExpectedPrevious),
				Active: rollbackIdentityWire(DeploymentBinding{
					IdentityVersion: DeploymentIdentityVersion,
					Fingerprint:     "sha256:" + strings.Repeat("4", 64),
					CommitSHA:       strings.Repeat("c", 40),
					ActivatedAt:     actionTestTime().Add(3),
				}),
			},
		},
		{
			name: "unexpected private fields", status: http.StatusOK,
			response: map[string]any{
				"status": "succeeded", "app": "myscheduler",
				"authorizedPrevious": rollbackIdentityWire(arguments.ExpectedPrevious),
				"active":             rollbackIdentityWire(arguments.ExpectedPrevious),
				"privateSecret":      "DATABASE_URL=private",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_ = json.NewEncoder(w).Encode(test.response)
			}))
			defer server.Close()
			client, err := newMiniDeployRollbackClient(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.RollbackDeployment(context.Background(), "myscheduler", arguments)
			var failure miniDeployRollbackFailure
			if !errors.As(err, &failure) {
				t.Fatalf("error=%v", err)
			}
			if failure.preconditionChanged != test.precondition {
				t.Fatalf("failure=%+v", failure)
			}
			if test.precondition {
				if !failure.outcomeKnown || failure.mutationDispatched ||
					failure.category != ActionExecutionFailurePreconditionChanged {

					t.Fatalf("precondition failure=%+v", failure)
				}
			} else if failure.outcomeKnown || !failure.mutationDispatched ||
				failure.category != ActionExecutionFailureInvalidResponse {

				t.Fatalf("ambiguous mismatch failure=%+v", failure)
			}
			if strings.Contains(err.Error(), "DATABASE_URL") || strings.Contains(err.Error(), "private") {
				t.Fatalf("error leaked upstream data: %v", err)
			}
		})
	}
}

func TestMiniDeployRollbackClientRejectsMalformedPlanAndObservation(t *testing.T) {
	for _, path := range []string{"rollback-plan", "identity"} {
		t.Run(path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"app":"myscheduler","current":{"identityVersion":"deployment_identity_v1","fingerprint":"sha256:` + strings.Repeat("1", 64) + `","commitSha":"` + strings.Repeat("a", 40) + `","activatedAt":"2026-12-20T00:00:00Z"},"privateSecret":"token"}`))
			}))
			defer server.Close()
			client, err := newMiniDeployRollbackClient(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if path == "rollback-plan" {
				if _, err := client.PlanRollback(context.Background(), "myscheduler"); err == nil {
					t.Fatal("accepted malformed rollback plan")
				}
			} else if _, err := client.CurrentDeployment(context.Background(), "myscheduler"); err == nil {
				t.Fatal("accepted malformed deployment observation")
			}
		})
	}
}
