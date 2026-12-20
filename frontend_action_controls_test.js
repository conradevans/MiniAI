'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const controls = require('./frontend/action_controls.js');

const actionID = 'action_0123456789abcdef0123456789abcdef';
const historyID = 'history_0123456789abcdef';
const eventID = (ordinal) => 'action_event_' + String(ordinal + 1).padStart(32, '0');

function liveSuggestion(overrides = {}) {
  return {
    action_id: actionID,
    kind: 'restart_application',
    target: { type: 'application', id: 'myscheduler' },
    state: 'awaiting_confirmation',
    confirmation_required: true,
    warning_required: false,
    supports_execution: true,
    reason: 'Restarting is supported by the collected recovery evidence.',
    ...overrides,
  };
}

function restoredAction(state = 'awaiting_confirmation', overrides = {}) {
  return {
    ...liveSuggestion({ reason: undefined }),
    origin: 'assistant_suggested',
    safety_class: 'recoverable',
    history_id: historyID,
    state,
    ...overrides,
  };
}

test('SSE done consumes only the supported assistant restart shape', () => {
  const rendered = [];
  assert.equal(controls.consumeDoneAction(
    { action_suggestion: liveSuggestion() },
    (action) => rendered.push(action),
  ), true);
  assert.equal(rendered.length, 1);
  assert.equal(rendered[0].action_id, actionID);
  assert.equal(rendered[0].reason, 'Restarting is supported by the collected recovery evidence.');

  for (const action_suggestion of [
    liveSuggestion({ kind: 'deploy_repository' }),
    liveSuggestion({ target: { type: 'repository', id: 'myscheduler' } }),
    liveSuggestion({ target: { type: 'application', id: '<script>' } }),
    liveSuggestion({ confirmation_required: false }),
    liveSuggestion({ warning_required: true }),
    liveSuggestion({ supports_execution: false }),
    liveSuggestion({ state: 'authorized' }),
    liveSuggestion({ reason: '' }),
  ]) {
    assert.equal(controls.consumeDoneAction({ action_suggestion }, () => {
      throw new Error('malformed suggestion rendered');
    }), false);
  }

  assert.equal(controls.consumeDoneAction({ tokens: 10 }, () => {
    throw new Error('normal answer rendered an action');
  }), false);
});

test('confirmation, dismissal, and execution have distinct request contracts', () => {
  const confirm = controls.requestFor('confirm', actionID);
  const dismiss = controls.requestFor('dismiss', actionID);
  const execute = controls.requestFor('execute', actionID);

  assert.deepEqual(confirm, {
    method: 'POST',
    path: '/api/admin/actions/' + actionID + '/confirm',
    body: '{"confirm":true}',
  });
  assert.deepEqual(dismiss, {
    method: 'POST',
    path: '/api/admin/actions/' + actionID + '/cancel',
    body: '',
  });
  assert.deepEqual(execute, {
    method: 'POST',
    path: '/api/admin/actions/' + actionID + '/execute',
    body: '',
  });
  assert.doesNotMatch(confirm.path, /execute/);
  assert.doesNotMatch(execute.path, /confirm/);
  assert.equal(controls.requestFor('confirm-and-execute', actionID), null);
});

test('controls follow authoritative state without implicit transitions', () => {
  const awaiting = controls.restoredAction(restoredAction(), historyID);
  const authorized = controls.restoredAction(restoredAction('authorized'), historyID);
  assert.deepEqual(controls.controlsFor(awaiting), ['confirm', 'dismiss']);
  assert.deepEqual(controls.controlsFor(authorized), ['execute']);
  assert.deepEqual(controls.presentationFor(authorized), {
    label: 'Restart authorized',
    status: 'The restart is authorized but has not run yet.',
  });

  for (const state of ['executing', 'succeeded', 'failed', 'cancelled']) {
    const action = controls.restoredAction(restoredAction(state, state === 'failed' ? {
      execution_outcome: 'failed', failure_category: 'internal_error',
    } : {}), historyID);
    assert.deepEqual(controls.controlsFor(action), state === 'executing' ? ['refresh'] : []);
    assert.ok(controls.presentationFor(action));
  }
});

test('restored actions remain bound to their History owner and assistant policy', () => {
  const action = controls.restoredAction(restoredAction('succeeded'), historyID);
  assert.equal(action.history_id, historyID);
  assert.equal(action.state, 'succeeded');
  assert.equal(controls.restoredAction(restoredAction(), 'another_history'), null);
  assert.equal(controls.restoredAction(restoredAction('authorized', {
    origin: 'direct_user',
  }), historyID), null);
  assert.equal(controls.restoredAction(restoredAction('authorized', {
    safety_class: 'irreversible',
  }), historyID), null);
  assert.equal(controls.restoredAction(restoredAction('authorized', {
    supports_execution: false,
  }), historyID), null);
});

test('unknown outcome and safe categories survive GET and History restoration', () => {
  const wire = restoredAction('executing', {
    execution_outcome: 'outcome_unknown', failure_category: 'timeout',
    execution_started_at: '2026-11-17T10:00:00Z',
    outcome_recorded_at: '2026-11-17T10:02:00Z',
  });
  const first = controls.restoredAction(wire, historyID);
  const reload = controls.restoredAction(JSON.parse(JSON.stringify(wire)), historyID);
  assert.deepEqual(first, reload);
  assert.equal(reload.execution_outcome, 'outcome_unknown');
  assert.equal(reload.failure_category, 'timeout');
  assert.equal(reload.execution_started_at, wire.execution_started_at);
  assert.match(controls.presentationFor(reload).label, /unknown/);
  assert.match(controls.presentationFor(reload).status, /cannot confirm/);
  assert.deepEqual(controls.controlsFor(reload), ['refresh']);
  assert.deepEqual(controls.requestFor('refresh', actionID), {
    method: 'GET', path: '/api/admin/actions/' + actionID, body: '',
  });
  assert.equal(controls.requestFor('retry', actionID), null);
  // A fresh target observation is not an execution receipt.
  const running = controls.restoredAction({ ...wire, target_status: 'running' }, historyID);
  assert.equal(running.execution_outcome, 'outcome_unknown');
  assert.doesNotMatch(controls.presentationFor(running).status, /completed successfully/);
});

test('failed cards explain closed categories and reject conflicting execution truth', () => {
  const action = controls.restoredAction(restoredAction('failed', {
    execution_outcome: 'failed', failure_category: 'upstream_rejected',
  }), historyID);
  assert.equal(controls.presentationFor(action).label, 'Restart failed');
  assert.match(controls.presentationFor(action).status, /rejected/);
  assert.deepEqual(controls.controlsFor(action), []);
  for (const fields of [
    { execution_outcome: 'succeeded' },
    { failure_category: '<script>private error</script>' },
    { execution_started_at: 'bad' },
  ]) {
    assert.equal(controls.restoredAction(restoredAction('executing', fields), historyID), null);
  }
});

test('expanded details expose safe durable fields and derive duration only for known outcomes', () => {
  const action = controls.restoredAction(restoredAction('succeeded', {
    execution_outcome: 'succeeded',
    created_at: '2026-12-19T22:26:58.000Z',
    updated_at: '2026-12-19T22:27:00.200Z',
    execution_started_at: '2026-12-19T22:27:00.000Z',
    execution_completed_at: '2026-12-19T22:27:00.200Z',
    outcome_recorded_at: '2026-12-19T22:27:00.200Z',
  }), historyID);
  assert.deepEqual(controls.detailsFor(action), {
    action_type: 'Restart application', target: 'myscheduler',
    origin: 'Assistant suggestion', safety_class: 'Recoverable',
    lifecycle: 'Succeeded', outcome: 'Succeeded',
    created_at: '2026-12-19T22:26:58.000Z', updated_at: '2026-12-19T22:27:00.200Z',
    execution_started_at: '2026-12-19T22:27:00.000Z',
    execution_completed_at: '2026-12-19T22:27:00.200Z',
    outcome_recorded_at: '2026-12-19T22:27:00.200Z',
    duration_milliseconds: 200, action_id: actionID,
  });

  const unknown = controls.restoredAction(restoredAction('executing', {
    execution_outcome: 'outcome_unknown', failure_category: 'timeout',
    execution_started_at: '2026-12-19T22:27:00.000Z',
    outcome_recorded_at: '2026-12-19T22:29:00.000Z',
  }), historyID);
  assert.equal(controls.detailsFor(unknown).duration_milliseconds, null);
  assert.equal(controls.detailsFor(unknown).outcome, 'Unknown');

  for (const malformed of [
    { created_at: 'not-a-time' },
    { created_at: '2026-02-30T00:00:00Z' },
    { created_at: '2026-12-20T00:00:00Z', updated_at: '2026-12-19T00:00:00Z' },
    { execution_completed_at: '2026-12-19T22:27:00Z' },
    { execution_started_at: '2026-12-19T22:28:00Z', execution_completed_at: '2026-12-19T22:27:00Z' },
  ]) {
    assert.equal(controls.restoredAction(restoredAction('succeeded', {
      execution_outcome: 'succeeded', ...malformed,
    }), historyID), null);
  }
});

test('closed failure categories provide safe explanations and recovery guidance', () => {
  for (const category of [
    'upstream_unavailable', 'upstream_rejected', 'timeout', 'invalid_response', 'internal_error',
  ]) {
    const action = controls.restoredAction(restoredAction('failed', {
      execution_outcome: 'failed', failure_category: category,
    }), historyID);
    const failure = controls.failureFor(action);
    assert.equal(failure.category, category);
    assert.ok(failure.explanation.length > 10);
    assert.ok(failure.guidance.length > 10);
    assert.doesNotMatch(failure.guidance, /retry now|execute again|resend now|click/i);
    if (/resend/i.test(failure.guidance)) assert.match(failure.guidance, /do not resend/i);
  }
  assert.equal(controls.restoredAction(restoredAction('failed', {
    execution_outcome: 'failed', failure_category: 'private_upstream_secret',
  }), historyID), null);
});

test('durable event timeline keeps authoritative order and humanizes only valid events', () => {
  const events = [
    { event_id: eventID(0), event_type: 'proposal_created', from_state: null, to_state: 'awaiting_confirmation', ordinal: 0, timestamp: '2026-12-19T22:26:58Z' },
    { event_id: eventID(1), event_type: 'confirmation_granted', from_state: 'awaiting_confirmation', to_state: 'authorized', ordinal: 1, timestamp: '2026-12-19T22:26:59Z' },
    { event_id: eventID(2), event_type: 'execution_started', from_state: 'authorized', to_state: 'executing', ordinal: 2, timestamp: '2026-12-19T22:27:00Z' },
    { event_id: eventID(3), event_type: 'execution_succeeded', from_state: 'executing', to_state: 'succeeded', ordinal: 3, timestamp: '2026-12-19T22:27:00.200Z', private_error: '<script>secret</script>' },
  ];
  const timeline = controls.timelineFrom({ action_id: actionID, events }, actionID);
  assert.deepEqual(timeline.map((event) => event.label), [
    'Recommendation created', 'Confirmation granted', 'Execution started', 'Restart succeeded',
  ]);
  assert.doesNotMatch(JSON.stringify(timeline), /script|secret|private_error/);

  for (const mutate of [
    (copy) => { copy[1].ordinal = 2; },
    (copy) => { copy[1].event_id = copy[0].event_id; },
    (copy) => { copy[1].event_type = 'private_event'; },
    (copy) => { copy[1].from_state = 'authorized'; },
    (copy) => { copy[1].timestamp = 'bad'; },
    (copy) => { copy[1].timestamp = '2026-02-30T22:26:59Z'; },
    (copy) => { copy[1].timestamp = '2026-12-19T22:26:57Z'; },
    (copy) => { copy[1].failure_category = '<script>secret</script>'; },
    (copy) => { copy.splice(1, 1); copy.forEach((event, index) => { event.ordinal = index; }); },
  ]) {
    const malformed = JSON.parse(JSON.stringify(events));
    mutate(malformed);
    assert.equal(controls.timelineFrom({ action_id: actionID, events: malformed }, actionID), null);
  }
  assert.equal(controls.timelineFrom({ action_id: 'action_' + 'f'.repeat(32), events }, actionID), null);
  assert.equal(controls.timelineFrom({ action_id: actionID, events }, actionID, 'failed'), null);
});

test('failed and unknown timeline events require a closed safe failure category', () => {
  for (const [eventType, toState, label] of [
    ['execution_failed', 'failed', 'Restart failed'],
    ['execution_outcome_unknown', 'executing', 'Outcome became unknown'],
  ]) {
    const events = [
      { event_id: eventID(0), event_type: 'policy_authorized_on_creation', from_state: null, to_state: 'authorized', ordinal: 0, timestamp: '2026-12-19T22:26:59Z' },
      { event_id: eventID(1), event_type: 'execution_started', from_state: 'authorized', to_state: 'executing', ordinal: 1, timestamp: '2026-12-19T22:27:00Z' },
      { event_id: eventID(2), event_type: eventType, from_state: 'executing', to_state: toState, ordinal: 2, timestamp: '2026-12-19T22:29:00Z', failure_category: 'timeout' },
    ];
    const timeline = controls.timelineFrom({ action_id: actionID, events }, actionID);
    assert.equal(timeline[2].label, label);
    assert.equal(timeline[2].failure_category, 'timeout');
    delete events[2].failure_category;
    assert.equal(controls.timelineFrom({ action_id: actionID, events }, actionID), null);
  }
});

test('current observation stays separate from an unknown execution outcome and every read is GET only', () => {
  const action = controls.restoredAction(restoredAction('executing', {
    execution_outcome: 'outcome_unknown', failure_category: 'timeout',
  }), historyID);
  const observation = controls.observationFrom({
    action_id: actionID,
    target: { type: 'application', id: 'myscheduler' },
    status: 'running',
    observed_at: '2026-12-19T22:30:00Z',
  }, action);
  assert.deepEqual(observation, { status: 'running', observed_at: '2026-12-19T22:30:00Z' });
  assert.equal(action.execution_outcome, 'outcome_unknown');
  assert.match(controls.presentationFor(action).label, /unknown/);
  assert.equal(controls.friendlyObservationStatus(observation.status), 'Running');
  assert.deepEqual(controls.requestFor('timeline', actionID), {
    method: 'GET', path: '/api/admin/actions/' + actionID + '/events', body: '',
  });
  assert.deepEqual(controls.requestFor('observation', actionID), {
    method: 'GET', path: '/api/admin/actions/' + actionID + '/observation', body: '',
  });
  assert.equal(controls.requestFor('retry', actionID), null);
  assert.equal(controls.friendlyObservationStatus('private_secret'), 'Unavailable');

  for (const malformed of [
    { status: '<script>secret</script>' },
    { status: 'private_secret' },
    { observed_at: 'not-a-time' },
    { observed_at: '2026-02-30T22:30:00Z' },
    { action_id: 'action_' + 'f'.repeat(32) },
    { target: { type: 'application', id: 'another-app' } },
  ]) {
    assert.equal(controls.observationFrom({
      action_id: actionID,
      target: { type: 'application', id: 'myscheduler' },
      status: 'running', observed_at: '2026-12-19T22:30:00Z',
      ...malformed,
    }, action), null);
  }
});

test('a running observation cannot relabel a failed execution outcome', () => {
  const action = controls.restoredAction(restoredAction('failed', {
    execution_outcome: 'failed', failure_category: 'upstream_rejected',
  }), historyID);
  const observation = controls.observationFrom({
    action_id: actionID,
    target: { type: 'application', id: 'myscheduler' },
    status: 'running',
    observed_at: '2026-12-19T22:30:00Z',
  }, action);
  assert.deepEqual(observation, { status: 'running', observed_at: '2026-12-19T22:30:00Z' });
  assert.equal(action.execution_outcome, 'failed');
  assert.equal(controls.presentationFor(action).label, 'Restart failed');
  assert.deepEqual(controls.controlsFor(action), []);
});
