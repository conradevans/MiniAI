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
	Status     string                    `json:"status,omitempty"`
	Deployment *DeploymentBinding        `json:"deployment,omitempty"`
	ObservedAt time.Time                 `json:"observed_at"`
}

func (a *app) handleGetAdminActionObservation(
	deploymentObserver MiniDeployDeploymentObserver,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		if (proposal.Kind() != ActionKindRestartApplication && proposal.Kind() != ActionKindRollbackDeployment) ||
			!record.SupportsExecution ||
			target.Type != ActionTargetApplication ||
			!validActionApplicationTargetID(target.ID) ||
			!actionStateSupportsObservation(proposal.State()) {

			writeError(w, http.StatusConflict, "target observation is unavailable for this action")
			return
		}
		response := adminActionObservationResponse{
			ActionID:   id,
			Target:     adminActionTargetResponse{Type: target.Type, ID: target.ID},
			ObservedAt: time.Now().UTC(),
		}
		if proposal.Kind() == ActionKindRollbackDeployment {
			if deploymentObserver == nil {
				writeError(w, http.StatusBadGateway, "current deployment observation unavailable")
				return
			}
			deployment, err := deploymentObserver.CurrentDeployment(r.Context(), target.ID)
			if errors.Is(err, errMiniDeployDeploymentNotFound) {
				writeError(w, http.StatusNotFound, "action target not found")
				return
			}
			if err != nil {
				writeError(w, http.StatusBadGateway, "current deployment observation unavailable")
				return
			}
			response.Deployment = &deployment
			writeJSON(w, http.StatusOK, response)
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

		response.Status = status
		writeJSON(w, http.StatusOK, response)
	}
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
