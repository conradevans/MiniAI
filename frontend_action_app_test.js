'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const controls = require('./frontend/action_controls.js');

// Small DOM adapter for executing the actual served application without an npm
// dependency. HTML parsing is unnecessary: action cards use DOM/textContent.
class Element {
  constructor(tag = 'div', root = false) {
    Object.assign(this, { tagName: tag, root, children: [], parent: null,
      dataset: {}, style: {}, events: {}, className: '', value: '', disabled: false, open: false, text: '' });
    this.classList = {
      add: (name) => { this.className += ' ' + name; },
      remove: (name) => { this.className = this.className.split(' ').filter((v) => v !== name).join(' '); },
    };
  }
  get isConnected() { return this.root || Boolean(this.parent?.isConnected); }
  set textContent(value) { this.text = String(value); }
  get textContent() { return this.text + this.children.map((child) => child.textContent).join(' '); }
  set innerHTML(value) { this.text = value; this.replaceChildren(); }
  appendChild(child) { child.parent = this; this.children.push(child); return child; }
  append(...children) { children.forEach((child) => this.appendChild(child)); }
  insertBefore(child, reference) { child.parent = this; this.children.splice(this.children.indexOf(reference), 0, child); }
  replaceChildren(...children) { this.children.forEach((child) => { child.parent = null; }); this.children = []; this.append(...children); }
  remove() { if (this.parent) this.parent.children = this.parent.children.filter((child) => child !== this); this.parent = null; }
  setAttribute(name, value) { this[name] = value; }
  addEventListener(name, callback) { this.events[name] = callback; }
  matches(selector) {
    if (selector.includes(':')) return false;
    if (!selector.startsWith('.')) return this.tagName === selector;
    return selector.slice(1).split('.').every((name) => this.className.split(' ').includes(name));
  }
  querySelectorAll(selector) {
    const selectors = selector.split(',').map((part) => part.trim());
    return this.children.flatMap((child) => [
      ...(selectors.some((part) => child.matches(part)) ? [child] : []),
      ...child.querySelectorAll(selector),
    ]);
  }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  closest(selector) { return this.matches(selector) ? this : this.parent?.closest(selector); }
  focus() {}
  scrollTo() {}
  click() {
    if (this.disabled) return;
    if (this.tagName === 'summary' && this.parent?.tagName === 'details') {
      this.parent.open = !this.parent.open;
      this.parent.events.toggle?.({});
      return;
    }
    this.events.click?.({ preventDefault() {}, stopPropagation() {} });
  }
}

const id = 'action_0123456789abcdef0123456789abcdef';
const historyID = 'history_test';
const eventID = (ordinal) => 'action_event_' + String(ordinal + 1).padStart(32, '0');
function record(state, category = '', overrides = {}) {
  const execution = {
    executing: {
      execution_outcome: 'outcome_unknown', execution_started_at: '2026-12-19T22:27:00.000Z',
      outcome_recorded_at: category ? '2026-12-19T22:29:00.000Z' : undefined,
    },
    failed: {
      execution_outcome: 'failed', execution_started_at: '2026-12-19T22:27:00.000Z',
      execution_completed_at: '2026-12-19T22:27:00.200Z', outcome_recorded_at: '2026-12-19T22:27:00.200Z',
    },
    succeeded: {
      execution_outcome: 'succeeded', execution_started_at: '2026-12-19T22:27:00.000Z',
      execution_completed_at: '2026-12-19T22:27:00.200Z', outcome_recorded_at: '2026-12-19T22:27:00.200Z',
    },
  }[state] || {};
  return { action_id: id, kind: 'restart_application', origin: 'assistant_suggested', safety_class: 'recoverable',
    target: { type: 'application', id: 'miniai-restart-canary' }, history_id: historyID,
    confirmation_required: true, warning_required: false, supports_execution: true, state,
    created_at: '2026-12-19T22:26:58.000Z',
    updated_at: ({ awaiting_confirmation: '2026-12-19T22:26:58.000Z', authorized: '2026-12-19T22:26:59.000Z',
      executing: category ? '2026-12-19T22:29:00.000Z' : '2026-12-19T22:27:00.000Z',
      failed: '2026-12-19T22:27:00.200Z', succeeded: '2026-12-19T22:27:00.200Z',
      cancelled: '2026-12-19T22:26:59.000Z' })[state],
    ...execution, failure_category: category, ...overrides };
}
function rollbackRecord(state, category = '', overrides = {}) {
  const current = { identityVersion: 'deployment_identity_v1', fingerprint: 'sha256:' + '1'.repeat(64),
    commitSha: 'a'.repeat(40), activatedAt: '2026-12-20T12:00:00.000Z' };
  const previous = { identityVersion: 'deployment_identity_v1', fingerprint: 'sha256:' + '2'.repeat(64),
    commitSha: 'b'.repeat(40), activatedAt: '2026-12-19T12:00:00.000Z' };
  const execution = {
    executing: { execution_outcome: 'outcome_unknown', execution_started_at: '2026-12-20T13:02:01.000Z',
      outcome_recorded_at: category ? '2026-12-20T13:03:00.000Z' : undefined },
    failed: { execution_outcome: 'failed', outcome_recorded_at: '2026-12-20T13:02:01.000Z',
      ...(category === 'precondition_changed' ? {} : { execution_started_at: '2026-12-20T13:02:01.000Z', execution_completed_at: '2026-12-20T13:03:00.000Z' }) },
    succeeded: { execution_outcome: 'succeeded', execution_started_at: '2026-12-20T13:02:01.000Z',
      execution_completed_at: '2026-12-20T13:03:00.000Z', outcome_recorded_at: '2026-12-20T13:03:00.000Z' },
  }[state] || {};
  return { action_id: id, kind: 'rollback_deployment', origin: 'direct_user', safety_class: 'irreversible',
    target: { type: 'application', id: 'miniai-restart-canary' }, arguments: { expectedCurrent: current, expectedPrevious: previous },
    confirmation_required: true, warning_required: true, supports_execution: true, state,
    created_at: '2026-12-20T13:00:00.000Z',
    updated_at: ({ awaiting_confirmation: '2026-12-20T13:00:00.000Z', authorized: '2026-12-20T13:01:00.000Z',
      executing: category ? '2026-12-20T13:03:00.000Z' : '2026-12-20T13:02:00.000Z',
      failed: category === 'precondition_changed' ? '2026-12-20T13:02:01.000Z' : '2026-12-20T13:03:00.000Z',
      succeeded: '2026-12-20T13:03:00.000Z', cancelled: '2026-12-20T13:01:00.000Z' })[state],
    ...execution, failure_category: category, ...overrides };
}
function eventsFor(action) {
  if (action.kind === 'rollback_deployment') {
    const events = [
      { event_id: eventID(0), event_type: 'proposal_created', from_state: null, to_state: 'awaiting_confirmation', ordinal: 0, timestamp: action.created_at },
    ];
    if (action.state === 'cancelled') {
      events.push({ event_id: eventID(1), event_type: 'cancelled', from_state: 'awaiting_confirmation', to_state: 'cancelled', ordinal: 1, timestamp: action.updated_at });
      return { action_id: id, events };
    }
    if (action.state !== 'awaiting_confirmation') events.push({ event_id: eventID(1), event_type: 'confirmation_granted', from_state: 'awaiting_confirmation', to_state: 'authorized', ordinal: 1, timestamp: '2026-12-20T13:01:00.000Z' });
    if (['executing', 'failed', 'succeeded'].includes(action.state)) events.push({ event_id: eventID(2), event_type: 'execution_dispatch_reserved', from_state: 'authorized', to_state: 'executing', ordinal: 2, timestamp: '2026-12-20T13:02:00.000Z' });
    if (action.state === 'failed' && action.failure_category === 'precondition_changed') {
      events.push({ event_id: eventID(3), event_type: 'execution_precondition_failed', from_state: 'executing', to_state: 'failed', ordinal: 3, timestamp: action.outcome_recorded_at, failure_category: action.failure_category });
      return { action_id: id, events };
    }
    if (['executing', 'failed', 'succeeded'].includes(action.state)) events.push({ event_id: eventID(3), event_type: 'execution_started', from_state: 'executing', to_state: 'executing', ordinal: 3, timestamp: action.execution_started_at });
    if (action.state === 'failed') events.push({ event_id: eventID(4), event_type: 'execution_failed', from_state: 'executing', to_state: 'failed', ordinal: 4, timestamp: action.outcome_recorded_at, failure_category: action.failure_category });
    else if (action.state === 'succeeded') events.push({ event_id: eventID(4), event_type: 'execution_succeeded', from_state: 'executing', to_state: 'succeeded', ordinal: 4, timestamp: action.outcome_recorded_at });
    else if (action.state === 'executing' && action.failure_category) events.push({ event_id: eventID(4), event_type: 'execution_outcome_unknown', from_state: 'executing', to_state: 'executing', ordinal: 4, timestamp: action.outcome_recorded_at, failure_category: action.failure_category });
    return { action_id: id, events };
  }
  const events = [
    { event_id: eventID(0), event_type: 'proposal_created', from_state: null, to_state: 'awaiting_confirmation', ordinal: 0, timestamp: action.created_at },
  ];
  if (action.state === 'cancelled') {
    events.push({ event_id: eventID(1), event_type: 'cancelled', from_state: 'awaiting_confirmation', to_state: 'cancelled', ordinal: 1, timestamp: action.updated_at });
    return { action_id: id, events };
  }
  if (action.state !== 'awaiting_confirmation') {
    events.push({ event_id: eventID(1), event_type: 'confirmation_granted', from_state: 'awaiting_confirmation', to_state: 'authorized', ordinal: 1, timestamp: '2026-12-19T22:26:59.000Z' });
  }
  if (['executing', 'failed', 'succeeded'].includes(action.state)) {
    events.push({ event_id: eventID(2), event_type: 'execution_started', from_state: 'authorized', to_state: 'executing', ordinal: 2, timestamp: action.execution_started_at });
  }
  if (action.state === 'failed') {
    events.push({ event_id: eventID(3), event_type: 'execution_failed', from_state: 'executing', to_state: 'failed', ordinal: 3, timestamp: action.outcome_recorded_at, failure_category: action.failure_category });
  } else if (action.state === 'succeeded') {
    events.push({ event_id: eventID(3), event_type: 'execution_succeeded', from_state: 'executing', to_state: 'succeeded', ordinal: 3, timestamp: action.outcome_recorded_at });
  } else if (action.state === 'executing' && action.failure_category) {
    events.push({ event_id: eventID(3), event_type: 'execution_outcome_unknown', from_state: 'executing', to_state: 'executing', ordinal: 3, timestamp: action.outcome_recorded_at, failure_category: action.failure_category });
  }
  return { action_id: id, events };
}
const flush = async () => { for (let i = 0; i < 12; i++) await new Promise((resolve) => setImmediate(resolve)); };

async function loadPage(server, executeGate = null, executeResponse = null, standaloneActionID = '') {
  const roots = new Map();
  const document = {
    getElementById(id) { if (!roots.has(id)) roots.set(id, new Element('div', true)); return roots.get(id); },
    createElement: (tag) => new Element(tag), querySelectorAll: () => [], addEventListener() {},
  };
  const requests = [];
  const requestBodies = [];
  const fetch = async (path, options = {}) => {
    const method = options.method || 'GET';
    requests.push({ method, path });
    requestBodies.push(options.body || '');
    let body;
    let status = 200;
    if (path.includes('/confirm')) { server.action = server.action.kind === 'rollback_deployment'
      ? rollbackRecord('authorized') : record('authorized'); body = server.action; }
    else if (path.includes('/execute')) {
      if (executeGate) await executeGate;
      if (executeResponse) return executeResponse(server);
      body = server.action;
      status = body.state === 'failed' ? 502 : body.state === 'executing' ? 202 : 200;
    }
    else if (path.startsWith('/api/admin/actions?')) body = { history_id: historyID, actions: [server.action] };
    else if (path.endsWith('/events')) body = server.events || eventsFor(server.action);
    else if (path.endsWith('/observation')) body = server.observation || (server.action.kind === 'rollback_deployment' ? {
      action_id: id, target: server.action.target,
      deployment: { identityVersion: 'deployment_identity_v1', fingerprint: 'sha256:' + '3'.repeat(64),
        commitSha: 'b'.repeat(40), activatedAt: '2026-12-20T13:03:00.000Z' },
      observed_at: '2026-12-20T13:04:00.000Z',
    } : { action_id: id, target: server.action.target, status: 'running', observed_at: '2026-12-19T22:30:00.000Z' });
    else if (path.startsWith('/api/admin/actions/')) body = server.action;
    else if (path.startsWith('/api/v1/chats?')) body = { chats: [{ id: 'chat', title: 'canary', updated_at: '2026-11-17' }] };
    else if (path === '/api/v1/chats/chat') body = { chat: { id: 'chat' }, messages: [{ role: 'assistant', content: 'Canary investigation', history_entry_id: historyID }] };
    else if (path === '/api/v1/status') body = {};
    else throw new Error('unexpected request: ' + method + ' ' + path);
    return { ok: status < 400, status, text: async () => JSON.stringify(body) };
  };
  const storage = new Map(standaloneActionID ? [['miniai.rollback_action_id.v1', standaloneActionID]] : []);
  const window = { MiniAIActionControls: controls, addEventListener() {}, setTimeout() {},
    localStorage: { getItem: (key) => storage.get(key) || null, setItem: (key, value) => storage.set(key, value) } };
  vm.runInNewContext(fs.readFileSync(require.resolve('./frontend/app.js'), 'utf8'), {
    document, window, fetch, setInterval() {}, clearInterval() {}, requestAnimationFrame: (fn) => fn(),
  });
  await flush();
  return { requests, requestBodies, conversation: roots.get('conversation'), button(label) {
    return roots.get('conversation').querySelectorAll('button').find((button) => button.textContent === label);
  }, details() {
    return roots.get('conversation').querySelector('.action-card-details');
  }, openDetails() {
    const details = roots.get('conversation').querySelector('.action-card-details');
    if (!details.open) details.querySelector('summary').click();
  }, closeDetails() {
    const details = roots.get('conversation').querySelector('.action-card-details');
    if (details.open) details.querySelector('summary').click();
  } };
}

test('actual page reload restores failed, unknown and success cards using GET only', async () => {
  for (const [state, category, label] of [
    ['executing', 'timeout', 'Restart outcome unknown'],
    ['failed', 'upstream_rejected', 'Restart failed'],
    ['succeeded', '', 'Restart completed'],
  ]) {
    const server = { action: record(state, category) };
    const page = await loadPage(server);
    assert.match(page.conversation.textContent, new RegExp(label));
    if (state === 'failed') assert.match(page.conversation.textContent, /rejected/);
    assert.equal(page.button('Execute restart'), undefined);
    if (state === 'executing') {
      page.button('Refresh action record').click();
      await flush();
      assert.match(page.conversation.textContent, /cannot confirm/);
      assert.equal(page.requests.filter((r) => r.path === '/api/admin/actions/' + id).length, 1);
    }
    assert.ok(page.requests.every((r) => r.method === 'GET'));
    const reloaded = await loadPage(server);
    assert.match(reloaded.conversation.textContent, new RegExp(label));
    assert.ok(reloaded.requests.every((r) => r.method === 'GET'));
  }
});

test('actual confirm is authorization only; double execute sends one POST and preserves unknown', async () => {
  const server = { action: record('awaiting_confirmation') };
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  const page = await loadPage(server, gate);
  page.button('Confirm restart').click();
  await flush();
  assert.equal(page.requests.filter((r) => r.path.endsWith('/execute')).length, 0);
  assert.ok(page.button('Execute restart'));
  const execute = page.button('Execute restart');
  execute.click();
  execute.click();
  server.action = record('executing', 'invalid_response');
  release();
  await flush();
  assert.equal(page.requests.filter((r) => r.path.endsWith('/execute')).length, 1);
  assert.match(page.conversation.textContent, /Restart outcome unknown/);
  page.button('Refresh action record').click();
  await flush();
  assert.equal(page.requests.filter((r) => r.method === 'POST').length, 2);
  assert.equal(page.button('Execute restart'), undefined);
});

test('a gateway HTML error reconciles durable failure with GET and never retries Execute', async () => {
  const server = { action: record('authorized') };
  const page = await loadPage(server, null, () => {
    server.action = record('failed', 'upstream_rejected');
    return { ok: false, status: 502, text: async () => '<!DOCTYPE html><title>Bad Gateway</title>' };
  });
  page.button('Execute restart').click();
  await flush();
  assert.match(page.conversation.textContent, /Restart failed/);
  assert.match(page.conversation.textContent, /rejected/);
  assert.doesNotMatch(page.conversation.textContent, /DOCTYPE|Bad Gateway/);
  assert.deepEqual(page.requests.filter((request) => request.path.startsWith('/api/admin/actions/' + id)), [
    { method: 'POST', path: '/api/admin/actions/' + id + '/execute' },
    { method: 'GET', path: '/api/admin/actions/' + id },
  ]);
  assert.equal(page.button('Execute restart'), undefined);
});

test('successful restored action stays compact and expands into GET-only durable details', async () => {
  const server = { action: record('succeeded') };
  const page = await loadPage(server);
  assert.match(page.conversation.textContent, /Restart completed/);
  assert.match(page.conversation.textContent, /Action details/);
  assert.doesNotMatch(page.conversation.textContent, /Action type|Timeline|Current application observation/);
  assert.equal(page.button('Confirm restart'), undefined);
  assert.equal(page.button('Execute restart'), undefined);

  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Action type Restart application/);
  assert.match(page.conversation.textContent, /Target miniai-restart-canary/);
  assert.match(page.conversation.textContent, /Execution outcome Succeeded/);
  assert.match(page.conversation.textContent, /Duration 0\.2s/);
  assert.match(page.conversation.textContent, /Recommendation created/);
  assert.match(page.conversation.textContent, /Confirmation granted/);
  assert.match(page.conversation.textContent, /Execution started/);
  assert.match(page.conversation.textContent, /Restart succeeded/);
  assert.match(page.conversation.textContent, /Current application observation/);
  assert.match(page.conversation.textContent, /Running · observed/);
  assert.match(page.conversation.textContent, /does not establish whether this restart caused/);
  assert.deepEqual(page.requests.filter((request) => request.path.startsWith('/api/admin/actions/' + id)), [
    { method: 'GET', path: '/api/admin/actions/' + id + '/events' },
    { method: 'GET', path: '/api/admin/actions/' + id + '/observation' },
  ]);
  assert.ok(page.requests.every((request) => request.method === 'GET'));

  const requestCount = page.requests.length;
  page.closeDetails();
  await flush();
  assert.equal(page.requests.length, requestCount);
  page.openDetails();
  await flush();
  assert.equal(page.requests.length, requestCount);

  page.button('Refresh observation').click();
  await flush();
  assert.equal(page.requests.filter((request) => request.path.endsWith('/observation')).length, 2);
  assert.ok(page.requests.every((request) => request.method === 'GET'));

  const reloaded = await loadPage(server);
  reloaded.openDetails();
  await flush();
  assert.match(reloaded.conversation.textContent, /Restart succeeded/);
  assert.equal(reloaded.requests.filter((request) => request.path.endsWith('/events')).length, 1);
  assert.ok(reloaded.requests.every((request) => request.method === 'GET'));
});

test('rollback warning acknowledgement authorizes only, then separate Execute is one-shot', async () => {
  const server = { action: rollbackRecord('awaiting_confirmation') };
  const page = await loadPage(server, null, () => {
    server.action = rollbackRecord('succeeded');
    return { ok: true, status: 200, text: async () => JSON.stringify(server.action) };
  }, id);
  assert.match(page.conversation.textContent, /Irreversible rollback warning/);
  assert.match(page.conversation.textContent, /exact previous deployment/);
  assert.equal(page.button('Confirm rollback').disabled, true);
  page.button('Acknowledge warning').click();
  assert.equal(page.button('Confirm rollback').disabled, false);
  page.button('Confirm rollback').click();
  await flush();
  assert.equal(page.requests.filter((request) => request.path.endsWith('/execute')).length, 0);
  assert.ok(page.requestBodies.includes('{"confirm":true,"acknowledge_warning":true}'));
  assert.match(page.conversation.textContent, /Rollback authorized/);
  const execute = page.button('Execute rollback');
  execute.click();
  execute.click();
  await flush();
  assert.equal(page.requests.filter((request) => request.path.endsWith('/execute')).length, 1);
  assert.match(page.conversation.textContent, /Rollback completed/);
  assert.equal(page.button('Execute rollback'), undefined);
  assert.equal(page.button('Retry'), undefined);
});

test('stale rollback reload is terminal, GET-only, and shows deployment truth separately', async () => {
  const server = { action: rollbackRecord('failed', 'precondition_changed') };
  const page = await loadPage(server, null, null, id);
  assert.match(page.conversation.textContent, /Rollback failed/);
  assert.match(page.conversation.textContent, /deployment changed/);
  assert.equal(page.button('Execute rollback'), undefined);
  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Intended current deployment/);
  assert.match(page.conversation.textContent, /Intended rollback target/);
  assert.match(page.conversation.textContent, /Rollback blocked — deployment changed/);
  assert.match(page.conversation.textContent, new RegExp('b'.repeat(40)));
  assert.match(page.conversation.textContent, /does not establish whether this rollback caused/);
  assert.ok(page.requests.every((request) => request.method === 'GET'));
  assert.equal(page.button('Retry'), undefined);
});

test('failed details show only closed category guidance and no terminal controls', async () => {
  const server = { action: record('failed', 'upstream_rejected') };
  const page = await loadPage(server);
  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Restart failed/);
  assert.match(page.conversation.textContent, /Execution outcome Failed/);
  assert.match(page.conversation.textContent, /Running · observed/);
  assert.match(page.conversation.textContent, /MiniDeploy rejected the restart request/);
  assert.match(page.conversation.textContent, /Review the target application and deployment state/);
  assert.match(page.conversation.textContent, /Category · upstream_rejected/);
  assert.equal(page.button('Confirm restart'), undefined);
  assert.equal(page.button('Execute restart'), undefined);
  assert.equal(page.button('Retry'), undefined);
  assert.ok(page.button('Refresh observation'));
  assert.ok(page.requests.every((request) => request.method === 'GET'));
});

test('unknown action keeps durable uncertainty despite a running current observation', async () => {
  const server = { action: record('executing', 'timeout') };
  const page = await loadPage(server);
  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Restart outcome unknown/);
  assert.match(page.conversation.textContent, /Execution outcome Unknown/);
  assert.match(page.conversation.textContent, /Current application observation/);
  assert.match(page.conversation.textContent, /Running · observed/);
  assert.match(page.conversation.textContent, /does not establish whether this restart caused/);
  assert.match(page.conversation.textContent, /will not automatically execute again/);
  assert.equal(page.button('Execute restart'), undefined);
  assert.ok(page.button('Refresh action record'));
  page.button('Refresh action record').click();
  await flush();
  assert.match(page.conversation.textContent, /Restart outcome unknown/);
  assert.match(page.conversation.textContent, /No restart was resent/);
  assert.equal(page.button('Execute restart'), undefined);
  assert.ok(page.requests.every((request) => request.method === 'GET'));
});

test('cancelled details load timeline only and terminal controls stay absent', async () => {
  const server = { action: record('cancelled') };
  const page = await loadPage(server);
  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Restart dismissed/);
  assert.match(page.conversation.textContent, /Recommendation dismissed/);
  assert.equal(page.button('Confirm restart'), undefined);
  assert.equal(page.button('Execute restart'), undefined);
  assert.equal(page.button('Refresh observation'), undefined);
  assert.equal(page.requests.filter((request) => request.path.endsWith('/events')).length, 1);
  assert.equal(page.requests.filter((request) => request.path.endsWith('/observation')).length, 0);
  assert.ok(page.requests.every((request) => request.method === 'GET'));
});

test('malformed detail payloads fail closed without rendering private or script-shaped content', async () => {
  const server = {
    action: record('executing', 'timeout'),
    events: { action_id: id, events: [{
      event_id: eventID(0), event_type: '<script>private-event</script>', from_state: null,
      to_state: 'awaiting_confirmation', ordinal: 0, timestamp: '2026-12-19T22:26:58Z',
      raw_error: 'secret-token',
    }] },
    observation: {
      action_id: id, target: { type: 'application', id: 'miniai-restart-canary' },
      status: '<script>private-status</script>', observed_at: '2026-12-19T22:30:00Z',
      upstream_error: 'secret-token',
    },
  };
  const page = await loadPage(server);
  page.openDetails();
  await flush();
  assert.match(page.conversation.textContent, /Durable timeline could not be safely validated/);
  assert.match(page.conversation.textContent, /Current observation could not be safely validated/);
  assert.doesNotMatch(page.conversation.textContent, /script|private-event|private-status|secret-token|upstream_error/);
  assert.equal(page.button('Execute restart'), undefined);
  assert.ok(page.requests.every((request) => request.method === 'GET'));
});
