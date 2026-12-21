(function (root, factory) {
  'use strict';

  const controls = factory();
  if (typeof module === 'object' && module.exports) module.exports = controls;
  else root.MiniAIActionControls = controls;
})(typeof globalThis !== 'undefined' ? globalThis : this, () => {
  'use strict';

  const actionIDPattern = /^action_[0-9a-f]{32}$/;
  const actionEventIDPattern = /^action_event_[0-9a-f]{32}$/;
  const applicationIDPattern = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
  const historyIDPattern = /^[A-Za-z0-9_-]{1,128}$/;
  const deploymentFingerprintPattern = /^sha256:[0-9a-f]{64}$/;
  const gitObjectIDPattern = /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/;
  const timestampPattern = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d{1,9})?(?:Z|([+-])(\d{2}):(\d{2}))$/;
  const supportedStates = new Set([
    'awaiting_confirmation',
    'authorized',
    'executing',
    'succeeded',
    'failed',
    'cancelled',
  ]);
  const failureMessages = Object.freeze({
    upstream_unavailable: 'MiniDeploy could not be reached before the restart was sent.',
    upstream_rejected: 'MiniDeploy rejected the restart request.',
    timeout: 'MiniAI stopped waiting before it could confirm a final restart result.',
    invalid_response: 'MiniDeploy returned a restart response MiniAI could not safely validate.',
    internal_error: 'MiniAI could not record a confirmed restart result.',
    precondition_changed: 'The deployment changed after this rollback action was prepared.',
  });
  const failureGuidance = Object.freeze({
    upstream_unavailable: 'Check MiniDeploy availability before creating another action.',
    upstream_rejected: 'Review the target application and deployment state before creating another action.',
    timeout: 'Inspect the current application state and durable timeline. Do not resend this action.',
    invalid_response: 'Inspect the current application state and durable timeline before creating another action.',
    internal_error: 'Inspect MiniAI health and the durable action record before creating another action.',
    precondition_changed: 'Create a new rollback action from the current deployment state.',
  });
  const unknownFailureMessages = Object.freeze({
    upstream_unavailable: 'MiniAI lost contact with MiniDeploy after dispatch may have begun, so the final result is unknown.',
    upstream_rejected: 'MiniDeploy rejected the request, but MiniAI cannot prove whether the restart took effect.',
    timeout: failureMessages.timeout,
    invalid_response: failureMessages.invalid_response,
    internal_error: failureMessages.internal_error,
    precondition_changed: failureMessages.precondition_changed,
  });
  const restartEventShapes = Object.freeze({
    proposal_created: { from: null, to: 'awaiting_confirmation', label: 'Recommendation created' },
    policy_authorized_on_creation: { from: null, to: 'authorized', label: 'Restart authorized' },
    confirmation_granted: { from: 'awaiting_confirmation', to: 'authorized', label: 'Confirmation granted' },
    cancelled: { from: 'awaiting_confirmation', to: 'cancelled', label: 'Recommendation dismissed' },
    execution_started: { from: 'authorized', to: 'executing', label: 'Execution started' },
    execution_succeeded: { from: 'executing', to: 'succeeded', label: 'Restart succeeded' },
    execution_failed: { from: 'executing', to: 'failed', label: 'Restart failed', failure: true },
    execution_outcome_unknown: { from: 'executing', to: 'executing', label: 'Outcome became unknown', failure: true },
  });
  const rollbackEventShapes = Object.freeze({
    proposal_created: { from: null, to: 'awaiting_confirmation', label: 'Rollback requested' },
    confirmation_granted: { from: 'awaiting_confirmation', to: 'authorized', label: 'Confirmation granted' },
    cancelled: { from: 'awaiting_confirmation', to: 'cancelled', label: 'Rollback dismissed' },
    execution_dispatch_reserved: { from: 'authorized', to: 'executing', label: 'Rollback dispatch reserved' },
    execution_started: { from: 'executing', to: 'executing', label: 'Rollback dispatched' },
    execution_succeeded: { from: 'executing', to: 'succeeded', label: 'Rollback succeeded' },
    execution_failed: { from: 'executing', to: 'failed', label: 'Rollback failed', failure: true },
    execution_precondition_failed: { from: 'executing', to: 'failed', label: 'Rollback blocked — deployment changed', failure: true },
    execution_outcome_unknown: { from: 'executing', to: 'executing', label: 'Rollback outcome unknown', failure: true },
  });
  const observationStatusLabels = Object.freeze({
    created: 'Created', running: 'Running', paused: 'Paused', restarting: 'Restarting',
    removing: 'Removing', stopped: 'Stopped', exited: 'Exited', dead: 'Dead',
    failed: 'Failed', missing: 'Missing', healthy: 'Healthy', degraded: 'Degraded',
    unhealthy: 'Unhealthy', unavailable: 'Unavailable', unknown: 'Unknown',
    'database-detached': 'Database detached',
  });

  function validTimestamp(value) {
    if (typeof value !== 'string' || value.length > 64) return false;
    const match = timestampPattern.exec(value);
    if (!match) return false;
    const [year, month, day, hour, minute, second, offsetHour, offsetMinute] = [
      match[1], match[2], match[3], match[4], match[5], match[6], match[8] || '0', match[9] || '0',
    ].map(Number);
    const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
    const daysInMonth = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31];
    return month >= 1 && month <= 12 && day >= 1 && day <= daysInMonth[month - 1]
      && hour <= 23 && minute <= 59 && second <= 59
      && offsetHour <= 23 && offsetMinute <= 59 && Number.isFinite(Date.parse(value));
  }

  function validDeploymentBinding(value) {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
    const keys = Object.keys(value).sort();
    if (keys.join(',') !== 'activatedAt,commitSha,fingerprint,identityVersion') return false;
    return value.identityVersion === 'deployment_identity_v1'
      && deploymentFingerprintPattern.test(value.fingerprint || '')
      && gitObjectIDPattern.test(value.commitSha || '')
      && validTimestamp(value.activatedAt);
  }

  function validRollbackArguments(value) {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
    const keys = Object.keys(value).sort();
    return keys.join(',') === 'expectedCurrent,expectedPrevious'
      && validDeploymentBinding(value.expectedCurrent)
      && validDeploymentBinding(value.expectedPrevious)
      && value.expectedCurrent.fingerprint !== value.expectedPrevious.fingerprint;
  }

  function executionFields(value) {
    const expected = { succeeded: 'succeeded', failed: 'failed', executing: 'outcome_unknown' }[value.state] || '';
    if (value.execution_outcome && value.execution_outcome !== expected) return null;
    if (value.failure_category && !Object.hasOwn(failureMessages, value.failure_category)) return null;
    if (value.failure_category && expected !== 'failed' && expected !== 'outcome_unknown') return null;
    if (expected === 'failed' && !value.failure_category) return null;
    const fields = { execution_outcome: expected, failure_category: value.failure_category || '' };
    for (const key of ['created_at', 'updated_at', 'execution_started_at', 'execution_completed_at', 'outcome_recorded_at']) {
      if (value[key] !== undefined) {
        if (!validTimestamp(value[key])) return null;
        fields[key] = value[key];
      }
    }
    if (!expected && (fields.failure_category || fields.execution_started_at
      || fields.execution_completed_at || fields.outcome_recorded_at)) return null;
    if (fields.created_at && fields.updated_at
      && Date.parse(fields.updated_at) < Date.parse(fields.created_at)) return null;
    if (fields.created_at && fields.execution_started_at
      && Date.parse(fields.execution_started_at) < Date.parse(fields.created_at)) return null;
    if (fields.execution_completed_at && (!fields.execution_started_at
      || Date.parse(fields.execution_completed_at) < Date.parse(fields.execution_started_at))) return null;
    if (fields.outcome_recorded_at && fields.execution_started_at
      && Date.parse(fields.outcome_recorded_at) < Date.parse(fields.execution_started_at)) return null;
    if (fields.outcome_recorded_at && !fields.execution_started_at && expected !== 'failed') return null;
    return fields;
  }

  function supportedBase(value) {
    return value && typeof value === 'object' && !Array.isArray(value)
      && actionIDPattern.test(value.action_id)
      && (value.kind === 'restart_application' || value.kind === 'rollback_deployment')
      && value.target && typeof value.target === 'object' && !Array.isArray(value.target)
      && value.target.type === 'application'
      && applicationIDPattern.test(value.target.id)
      && supportedStates.has(value.state)
      && value.confirmation_required === true && value.supports_execution === true
      && ((value.kind === 'restart_application' && value.warning_required === false)
        || (value.kind === 'rollback_deployment' && value.warning_required === true));
  }

  function normalizedBase(value) {
    return {
      action_id: value.action_id,
      kind: value.kind,
      target: { type: value.target.type, id: value.target.id },
      state: value.state,
      confirmation_required: true,
      warning_required: value.warning_required,
      supports_execution: true,
      arguments: value.arguments,
    };
  }

  function actionFromDoneEvent(done) {
    if (!done || typeof done !== 'object' || Array.isArray(done)) return null;
    const value = done.action_suggestion;
    if (!supportedBase(value) || value.kind !== 'restart_application'
      || value.warning_required !== false || value.state !== 'awaiting_confirmation') return null;
    if (typeof value.reason !== 'string') return null;
    const reason = value.reason.trim();
    if (!reason || Array.from(reason).length > 240 || /[\u0000-\u001f\u007f]/.test(reason)) return null;
    return {
      ...normalizedBase(value),
      origin: 'assistant_suggested',
      safety_class: 'recoverable',
      reason,
    };
  }

  function consumeDoneAction(done, render) {
    if (typeof render !== 'function') return false;
    const action = actionFromDoneEvent(done);
    if (!action) return false;
    render(action);
    return true;
  }

  function restoredAction(value, expectedHistoryID = '') {
    if (!supportedBase(value)) {
      return null;
    }
    if (value.kind === 'restart_application') {
      if (value.origin !== 'assistant_suggested' || value.safety_class !== 'recoverable'
        || !historyIDPattern.test(value.history_id || '')
        || (expectedHistoryID && value.history_id !== expectedHistoryID)) return null;
    } else if (value.origin !== 'direct_user' || value.safety_class !== 'irreversible'
      || value.history_id || expectedHistoryID || !validRollbackArguments(value.arguments)) return null;
    const execution = executionFields(value);
    if (!execution) return null;
    if (execution.failure_category === 'precondition_changed'
      && value.kind !== 'rollback_deployment') return null;
    const restored = {
      ...normalizedBase(value),
      ...execution,
      origin: value.origin,
      safety_class: value.safety_class,
    };
    if (value.kind === 'restart_application') restored.history_id = value.history_id;
    return restored;
  }

  function presentationFor(action) {
    if (!supportedBase(action)) return null;
    const rollback = action.kind === 'rollback_deployment';
    switch (action.state) {
      case 'awaiting_confirmation':
        return { label: rollback ? 'Rollback requested' : 'Recommended action', status: '' };
      case 'authorized':
        return { label: rollback ? 'Rollback authorized' : 'Restart authorized', status: rollback
          ? 'The rollback is authorized but has not run yet.'
          : 'The restart is authorized but has not run yet.' };
      case 'executing':
        return { label: rollback ? 'Rollback outcome unknown' : 'Restart outcome unknown', status: rollback
          ? 'MiniAI cannot confirm whether the rollback completed. Refresh reads the durable record only; the rollback will not be sent again.'
          : 'MiniAI cannot confirm whether the restart completed. Refresh reads the durable record only; the restart will not be sent again.' };
      case 'succeeded':
        return { label: rollback ? 'Rollback completed' : 'Restart completed', status: rollback
          ? 'The exact authorized rollback completed successfully.' : 'The restart completed successfully.' };
      case 'failed':
        return { label: rollback ? 'Rollback failed' : 'Restart failed', status: action.failure_category === 'precondition_changed'
          ? failureMessages.precondition_changed
          : (failureMessages[action.failure_category] || `The ${rollback ? 'rollback' : 'restart'} did not complete successfully.`) };
      case 'cancelled':
        return { label: rollback ? 'Rollback dismissed' : 'Restart dismissed', status: rollback
          ? 'This rollback request was dismissed.' : 'This recommendation was dismissed.' };
      default:
        return null;
    }
  }

  function controlsFor(action) {
    if (!supportedBase(action)) return [];
    if (action.state === 'awaiting_confirmation') return ['confirm', 'dismiss'];
    if (action.state === 'authorized') return ['execute'];
    if (action.state === 'executing') return ['refresh'];
    return [];
  }

  function detailsFor(action) {
    if (!supportedBase(action)) return null;
    const lifecycle = {
      awaiting_confirmation: 'Awaiting confirmation',
      authorized: 'Authorized',
      executing: 'Executing / outcome unknown',
      succeeded: 'Succeeded',
      failed: 'Failed',
      cancelled: 'Cancelled',
    }[action.state];
    const outcome = {
      awaiting_confirmation: 'Not started',
      authorized: 'Not started',
      executing: 'Unknown',
      succeeded: 'Succeeded',
      failed: 'Failed',
      cancelled: 'Not run',
    }[action.state];
    let durationMilliseconds = null;
    if ((action.state === 'succeeded' || action.state === 'failed')
      && validTimestamp(action.execution_started_at)
      && validTimestamp(action.execution_completed_at)) {
      const duration = Date.parse(action.execution_completed_at) - Date.parse(action.execution_started_at);
      if (Number.isFinite(duration) && duration >= 0) durationMilliseconds = duration;
    }
    const rollback = action.kind === 'rollback_deployment';
    const details = {
      action_type: rollback ? 'Rollback deployment' : 'Restart application',
      target: action.target.id,
      origin: action.origin === 'assistant_suggested' ? 'Assistant suggestion' : 'Direct user',
      safety_class: rollback ? 'Irreversible' : (action.safety_class === 'recoverable' ? 'Recoverable' : ''),
      lifecycle,
      outcome,
      created_at: action.created_at || '',
      updated_at: action.updated_at || '',
      execution_started_at: action.execution_started_at || '',
      execution_completed_at: action.execution_completed_at || '',
      outcome_recorded_at: action.outcome_recorded_at || '',
      duration_milliseconds: durationMilliseconds,
      action_id: action.action_id,
    };
    if (rollback && validRollbackArguments(action.arguments)) {
      details.intended_current_commit = action.arguments.expectedCurrent.commitSha;
      details.intended_previous_commit = action.arguments.expectedPrevious.commitSha;
      details.intended_current_activated_at = action.arguments.expectedCurrent.activatedAt;
      details.intended_previous_activated_at = action.arguments.expectedPrevious.activatedAt;
    }
    return details;
  }

  function failureFor(action) {
    if (!supportedBase(action) || !Object.hasOwn(failureMessages, action.failure_category)) return null;
    const rollback = action.kind === 'rollback_deployment';
    let explanation = action.state === 'executing'
      ? unknownFailureMessages[action.failure_category]
      : failureMessages[action.failure_category];
    if (rollback && action.failure_category !== 'precondition_changed') {
      explanation = explanation.replaceAll('restart', 'rollback');
    }
    return {
      category: action.failure_category,
      explanation,
      guidance: failureGuidance[action.failure_category],
    };
  }

  function timelineFrom(value, actionID, expectedState = '', actionKind = 'restart_application') {
    if (!actionIDPattern.test(actionID || '') || !value || typeof value !== 'object'
      || Array.isArray(value) || value.action_id !== actionID || !Array.isArray(value.events)
      || (expectedState && !supportedStates.has(expectedState))
      || !['restart_application', 'rollback_deployment'].includes(actionKind)) return null;
    const eventShapes = actionKind === 'rollback_deployment' ? rollbackEventShapes : restartEventShapes;
    const timeline = [];
    const eventIDs = new Set();
    let previousTimestamp = -Infinity;
    let previousState = null;
    for (let index = 0; index < value.events.length; index += 1) {
      const event = value.events[index];
      const shape = event && typeof event === 'object' && !Array.isArray(event)
        ? eventShapes[event.event_type] : null;
      if (!shape || !actionEventIDPattern.test(event.event_id || '') || eventIDs.has(event.event_id)
        || event.ordinal !== index || event.from_state !== shape.from || event.to_state !== shape.to
        || event.from_state !== previousState || !validTimestamp(event.timestamp)) return null;
      const timestamp = Date.parse(event.timestamp);
      if (timestamp < previousTimestamp) return null;
      previousTimestamp = timestamp;
      previousState = event.to_state;
      eventIDs.add(event.event_id);
      const category = event.failure_category || '';
      if (shape.failure) {
        if (!Object.hasOwn(failureMessages, category)) return null;
      } else if (category) return null;
      timeline.push({
        label: shape.label,
        timestamp: event.timestamp,
        failure_category: category,
      });
    }
    return timeline.length && (!expectedState || previousState === expectedState) ? timeline : null;
  }

  function observationFrom(value, action) {
    if (!supportedBase(action) || !['executing', 'succeeded', 'failed'].includes(action.state)
      || !value || typeof value !== 'object' || Array.isArray(value)
      || value.action_id !== action.action_id
      || !value.target || typeof value.target !== 'object' || Array.isArray(value.target)
      || value.target.type !== action.target.type || value.target.id !== action.target.id
      || !validTimestamp(value.observed_at)) return null;
    if (action.kind === 'rollback_deployment') {
      if (value.status !== undefined || !validDeploymentBinding(value.deployment)) return null;
      return { deployment: { ...value.deployment }, observed_at: value.observed_at };
    }
    if (typeof value.status !== 'string' || !Object.hasOwn(observationStatusLabels, value.status)
      || value.deployment !== undefined) return null;
    return { status: value.status, observed_at: value.observed_at };
  }

  function friendlyObservationStatus(value) {
    return observationStatusLabels[value] || 'Unavailable';
  }

  function requestFor(control, actionOrID, warningAcknowledged = false) {
    const actionID = typeof actionOrID === 'string' ? actionOrID : actionOrID?.action_id;
    if (!actionIDPattern.test(actionID || '')) return null;
    const base = `/api/admin/actions/${encodeURIComponent(actionID)}`;
    if (control === 'refresh') {
      return { method: 'GET', path: base, body: '' };
    }
    if (control === 'timeline') {
      return { method: 'GET', path: `${base}/events`, body: '' };
    }
    if (control === 'observation') {
      return { method: 'GET', path: `${base}/observation`, body: '' };
    }
    if (control === 'confirm') {
      if (actionOrID?.kind === 'rollback_deployment') {
        if (!warningAcknowledged) return null;
        return { method: 'POST', path: `${base}/confirm`, body: '{"confirm":true,"acknowledge_warning":true}' };
      }
      return { method: 'POST', path: `${base}/confirm`, body: '{"confirm":true}' };
    }
    if (control === 'dismiss') {
      return { method: 'POST', path: `${base}/cancel`, body: '' };
    }
    if (control === 'execute') {
      return { method: 'POST', path: `${base}/execute`, body: '' };
    }
    return null;
  }

  function createRollbackRequest(applicationID) {
    if (!applicationIDPattern.test(applicationID || '')) return null;
    return {
      method: 'POST', path: '/api/admin/actions',
      body: JSON.stringify({
        kind: 'rollback_deployment',
        target: { type: 'application', id: applicationID },
        arguments: {},
      }),
    };
  }

  return Object.freeze({
    actionFromDoneEvent,
    consumeDoneAction,
    restoredAction,
    presentationFor,
    controlsFor,
    detailsFor,
    failureFor,
    timelineFrom,
    observationFrom,
    friendlyObservationStatus,
    requestFor,
    createRollbackRequest,
  });
});
