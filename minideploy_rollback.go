package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sync/atomic"
	"time"

	actiondomain "miniai/internal/actiondomain"
)

const (
	miniDeployRollbackPlanTimeout      = 15 * time.Second
	miniDeployRollbackExecutionTimeout = 10 * time.Minute
	miniDeployRollbackMaxResponseBytes = 16 << 10
)

type miniDeployRollbackClient struct {
	baseURL    string
	httpClient *http.Client
}

type MiniDeployRollbackPlanner interface {
	PlanRollback(context.Context, string) (RollbackDeploymentArguments, error)
}

type MiniDeployDeploymentObserver interface {
	CurrentDeployment(context.Context, string) (DeploymentBinding, error)
}

var errMiniDeployDeploymentNotFound = errors.New("MiniDeploy deployment not found")

type miniDeployRollbackFailure struct {
	category            ActionExecutionFailureCategory
	outcomeKnown        bool
	mutationDispatched  bool
	preconditionChanged bool
}

func (failure miniDeployRollbackFailure) Error() string {
	return "MiniDeploy rollback failed: " + string(failure.category)
}

type miniDeployRollbackPlanFailure struct {
	knownUnavailable bool
}

func (miniDeployRollbackPlanFailure) Error() string {
	return "MiniDeploy rollback plan unavailable"
}

type miniDeployRollbackIdentity struct {
	IdentityVersion string    `json:"identityVersion"`
	Fingerprint     string    `json:"fingerprint"`
	CommitSHA       string    `json:"commitSha"`
	ActivatedAt     time.Time `json:"activatedAt"`
}

type miniDeployRollbackPlanResponse struct {
	App      string                     `json:"app"`
	Current  miniDeployRollbackIdentity `json:"current"`
	Previous miniDeployRollbackIdentity `json:"previous"`
}

type miniDeployDeploymentIdentityResponse struct {
	App     string                     `json:"app"`
	Current miniDeployRollbackIdentity `json:"current"`
}

type miniDeployRollbackResponse struct {
	Status             string                     `json:"status"`
	App                string                     `json:"app"`
	AuthorizedPrevious miniDeployRollbackIdentity `json:"authorizedPrevious"`
	Active             miniDeployRollbackIdentity `json:"active"`
}

type miniDeployRollbackErrorResponse struct {
	Status   string `json:"status"`
	Category string `json:"category"`
}

func newMiniDeployRollbackClient(baseURL string, httpClient *http.Client) (miniDeployRollbackClient, error) {
	validated, err := newMiniDeployRestartClientWithTimeout(baseURL, httpClient, miniDeployRollbackExecutionTimeout)
	if err != nil {
		return miniDeployRollbackClient{}, errors.New("invalid MiniDeploy rollback configuration")
	}
	return miniDeployRollbackClient{
		baseURL: validated.baseURL, httpClient: validated.httpClient,
	}, nil
}

func (client miniDeployRollbackClient) PlanRollback(
	ctx context.Context,
	applicationID string,
) (RollbackDeploymentArguments, error) {
	if ctx == nil || !actiondomain.ValidApplicationTargetID(applicationID) {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{knownUnavailable: true}
	}
	requestContext, cancel := context.WithTimeout(ctx, miniDeployRollbackPlanTimeout)
	defer cancel()
	endpoint := client.baseURL + "/internal/miniai/deployments/" + url.PathEscape(applicationID) + "/rollback-plan"
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, endpoint, nil)
	if err != nil {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusConflict {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{knownUnavailable: true}
	}
	if response.StatusCode != http.StatusOK {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	payload, err := readMiniDeployRollbackPayload(response.Body)
	if err != nil {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	var plan miniDeployRollbackPlanResponse
	if decodeStrictMiniDeployRollbackJSON(payload, &plan) != nil || plan.App != applicationID {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	arguments := RollbackDeploymentArguments{
		ExpectedCurrent:  deploymentBindingFromMiniDeploy(plan.Current),
		ExpectedPrevious: deploymentBindingFromMiniDeploy(plan.Previous),
	}
	if !actiondomain.ValidRollbackDeploymentArguments(arguments) {
		return RollbackDeploymentArguments{}, miniDeployRollbackPlanFailure{}
	}
	return arguments, nil
}

func (client miniDeployRollbackClient) CurrentDeployment(
	ctx context.Context,
	applicationID string,
) (DeploymentBinding, error) {
	if ctx == nil || !actiondomain.ValidApplicationTargetID(applicationID) {
		return DeploymentBinding{}, errors.New("invalid deployment observation")
	}
	requestContext, cancel := context.WithTimeout(ctx, miniDeployRollbackPlanTimeout)
	defer cancel()
	endpoint := client.baseURL + "/internal/miniai/deployments/" + url.PathEscape(applicationID) + "/identity"
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, endpoint, nil)
	if err != nil {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return DeploymentBinding{}, errMiniDeployDeploymentNotFound
	}
	if response.StatusCode != http.StatusOK {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	payload, err := readMiniDeployRollbackPayload(response.Body)
	if err != nil {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	var observed miniDeployDeploymentIdentityResponse
	if decodeStrictMiniDeployRollbackJSON(payload, &observed) != nil || observed.App != applicationID {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	binding := deploymentBindingFromMiniDeploy(observed.Current)
	if !actiondomain.ValidDeploymentBinding(binding) {
		return DeploymentBinding{}, errors.New("deployment observation unavailable")
	}
	return binding, nil
}

func (client miniDeployRollbackClient) RollbackDeployment(
	ctx context.Context,
	applicationID string,
	arguments RollbackDeploymentArguments,
) (DeploymentBinding, error) {
	if ctx == nil || !actiondomain.ValidApplicationTargetID(applicationID) ||
		!actiondomain.ValidRollbackDeploymentArguments(arguments) {

		return DeploymentBinding{}, miniDeployRollbackFailure{
			category: ActionExecutionFailureInternalError, outcomeKnown: true,
		}
	}
	requestPayload, err := json.Marshal(struct {
		ExpectedCurrentFingerprint  string `json:"expectedCurrentFingerprint"`
		ExpectedPreviousFingerprint string `json:"expectedPreviousFingerprint"`
	}{
		ExpectedCurrentFingerprint:  arguments.ExpectedCurrent.Fingerprint,
		ExpectedPreviousFingerprint: arguments.ExpectedPrevious.Fingerprint,
	})
	if err != nil {
		return DeploymentBinding{}, miniDeployRollbackFailure{
			category: ActionExecutionFailureInternalError, outcomeKnown: true,
		}
	}
	requestContext, cancel := context.WithTimeout(ctx, miniDeployRollbackExecutionTimeout)
	defer cancel()
	endpoint := client.baseURL + "/internal/miniai/deployments/" + url.PathEscape(applicationID) + "/rollback"
	request, err := http.NewRequestWithContext(requestContext, http.MethodPost, endpoint, bytes.NewReader(requestPayload))
	if err != nil {
		return DeploymentBinding{}, miniDeployRollbackFailure{
			category: ActionExecutionFailureInternalError, outcomeKnown: true,
		}
	}
	request.Header.Set("Content-Type", "application/json")
	var requestWritten atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { requestWritten.Store(true) },
	}))
	response, err := client.httpClient.Do(request)
	if err != nil {
		category := ActionExecutionFailureUpstreamUnavailable
		if requestContext.Err() != nil {
			category = ActionExecutionFailureTimeout
		}
		dispatched := requestWritten.Load()
		return DeploymentBinding{}, miniDeployRollbackFailure{
			category: category, outcomeKnown: !dispatched, mutationDispatched: dispatched,
		}
	}
	defer response.Body.Close()
	payload, readErr := readMiniDeployRollbackPayload(response.Body)
	if response.StatusCode == http.StatusConflict && readErr == nil {
		var rejected miniDeployRollbackErrorResponse
		if decodeStrictMiniDeployRollbackJSON(payload, &rejected) == nil &&
			rejected.Status == "rejected" && rejected.Category == "precondition_changed" {

			return DeploymentBinding{}, miniDeployRollbackFailure{
				category:     ActionExecutionFailurePreconditionChanged,
				outcomeKnown: true, preconditionChanged: true,
			}
		}
	}
	if response.StatusCode != http.StatusOK {
		return DeploymentBinding{}, miniDeployRollbackFailure{
			category:     ActionExecutionFailureUpstreamRejected,
			outcomeKnown: false, mutationDispatched: true,
		}
	}
	if readErr != nil {
		return DeploymentBinding{}, miniDeployRollbackFailure{
			category:     ActionExecutionFailureInvalidResponse,
			outcomeKnown: false, mutationDispatched: true,
		}
	}
	var result miniDeployRollbackResponse
	if decodeStrictMiniDeployRollbackJSON(payload, &result) != nil ||
		result.Status != "succeeded" || result.App != applicationID {

		return DeploymentBinding{}, miniDeployRollbackFailure{
			category:     ActionExecutionFailureInvalidResponse,
			outcomeKnown: false, mutationDispatched: true,
		}
	}
	authorized := deploymentBindingFromMiniDeploy(result.AuthorizedPrevious)
	active := deploymentBindingFromMiniDeploy(result.Active)
	if authorized != arguments.ExpectedPrevious ||
		active.CommitSHA != arguments.ExpectedPrevious.CommitSHA ||
		!validMiniDeployRollbackResultBinding(active) {

		return DeploymentBinding{}, miniDeployRollbackFailure{
			category:     ActionExecutionFailureInvalidResponse,
			outcomeKnown: false, mutationDispatched: true,
		}
	}
	return active, nil
}

func deploymentBindingFromMiniDeploy(identity miniDeployRollbackIdentity) DeploymentBinding {
	return DeploymentBinding{
		IdentityVersion: identity.IdentityVersion,
		Fingerprint:     identity.Fingerprint,
		CommitSHA:       identity.CommitSHA,
		ActivatedAt:     identity.ActivatedAt.UTC(),
	}
}

func validMiniDeployRollbackResultBinding(binding DeploymentBinding) bool {
	return actiondomain.ValidDeploymentBinding(binding)
}

func readMiniDeployRollbackPayload(reader io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, miniDeployRollbackMaxResponseBytes+1))
	if err != nil || len(payload) > miniDeployRollbackMaxResponseBytes {
		return nil, errors.New("invalid MiniDeploy rollback response")
	}
	return payload, nil
}

func decodeStrictMiniDeployRollbackJSON(payload []byte, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	return ensureJSONEOF(decoder)
}

func classifyMiniDeployRollbackFailure(err error) miniDeployRollbackFailure {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return miniDeployRollbackFailure{
			category:     ActionExecutionFailureTimeout,
			outcomeKnown: false, mutationDispatched: true,
		}
	}
	var failure miniDeployRollbackFailure
	if errors.As(err, &failure) && actiondomain.ValidExecutionFailureCategory(failure.category) {
		return failure
	}
	return miniDeployRollbackFailure{
		category:     ActionExecutionFailureInternalError,
		outcomeKnown: false, mutationDispatched: true,
	}
}
