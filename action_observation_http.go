package main

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

type adminActionObservationResponse struct {
	ActionID   ActionID                  `json:"action_id"`
	Target     adminActionTargetResponse `json:"target"`
	Status     string                    `json:"status"`
	ObservedAt time.Time                 `json:"observed_at"`
}

func (a *app) handleGetAdminActionObservation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id := ActionID(r.PathValue("action_id"))
	if !validActionID(id) {
		writeError(w, http.StatusBadRequest, "invalid action observation request")
		return
	}
	record, err := a.store.getActionProposal(id)
	if err != nil {
		writeAdminActionLoadError(w, err)
		return
	}
	proposal := record.Proposal
	target := proposal.Target()
	if proposal.Kind() != ActionKindRestartApplication ||
		!record.SupportsExecution ||
		target.Type != ActionTargetApplication ||
		!validActionApplicationTargetID(target.ID) ||
		!actionStateSupportsObservation(proposal.State()) {

		writeError(w, http.StatusConflict, "target observation is unavailable for this action")
		return
	}

	deployment, err := a.reactorLabReads().Deployment(r.Context(), target.ID)
	if err != nil {
		if errors.Is(err, errReactorLabNotFound) {
			writeError(w, http.StatusNotFound, "action target not found")
			return
		}
		writeError(w, http.StatusBadGateway, "current application observation unavailable")
		return
	}
	status := strings.TrimSpace(deployment.Status)
	if status != deployment.Status || !validAdminActionObservationStatus(status) {
		writeError(w, http.StatusBadGateway, "current application observation unavailable")
		return
	}

	writeJSON(w, http.StatusOK, adminActionObservationResponse{
		ActionID: id,
		Target: adminActionTargetResponse{
			Type: target.Type,
			ID:   target.ID,
		},
		Status:     status,
		ObservedAt: time.Now().UTC(),
	})
}

func validAdminActionObservationStatus(status string) bool {
	switch status {
	case "created", "running", "paused", "restarting", "removing",
		"stopped", "exited", "dead", "failed", "missing",
		"healthy", "degraded", "unhealthy", "unavailable", "unknown",
		"database-detached":
		return true
	default:
		return false
	}
}

func actionStateSupportsObservation(state ActionState) bool {
	switch state {
	case ActionStateExecuting, ActionStateSucceeded, ActionStateFailed:
		return true
	default:
		return false
	}
}
