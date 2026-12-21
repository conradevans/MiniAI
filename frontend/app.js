(() => {
  'use strict';

  const state = {
    sessionId: null,
    currentChatId: null,
    chats: [],
    sending: false,
    heartbeat: null,
    statusTimer: null,
    elapsedTimer: null,
    sendStarted: 0,
    liveToolEvents: [],
    historyCache: new Map(),
    historyRequests: new Map(),
    actionRequests: new Map(),
    conversationRevision: 0,
  };

  const actionControls = window.MiniAIActionControls || null;
  const actionCardStates = new WeakMap();
  const standaloneRollbackStorageKey = 'miniai.rollback_action_id.v1';

  const $ = (id) => document.getElementById(id);
  const els = {
    chatList: $('chatList'), chatTitle: $('chatTitle'), conversation: $('conversation'), emptyState: $('emptyState'),
    composer: $('composer'), input: $('messageInput'), send: $('sendButton'), newChat: $('newChatButton'),
    refreshChats: $('refreshChats'), runtimePill: $('runtimePill'), runtimeDot: $('runtimeDot'), runtimeLabel: $('runtimeLabel'),
    runtimeSub: $('runtimeSub'), modelHint: $('modelHint'), activityLine: $('activityLine'), activityText: $('activityText'),
    elapsed: $('elapsed'), toast: $('toast'), sidebar: $('sidebar'), openSidebar: $('openSidebar'), closeSidebar: $('closeSidebar'),
    rollbackAction: $('rollbackActionButton'),
  };

  async function api(path, options = {}) {
    const response = await fetch(path, {
      cache: 'no-store',
      headers: { 'Content-Type': 'application/json', ...(options.headers || {}) },
      ...options,
    });
    if (response.status === 204) return null;
    const text = await response.text();
    let body = null;
    try { body = text ? JSON.parse(text) : null; } catch { body = { error: text }; }
    if (!response.ok) {
      const error = new Error(body?.error || `Request failed (${response.status})`);
      error.status = response.status;
      throw error;
    }
    return body;
  }

  function showToast(message) {
    els.toast.textContent = message;
    els.toast.classList.add('show');
    window.setTimeout(() => els.toast.classList.remove('show'), 1800);
  }

  async function ensureSession() {
    if (state.sessionId) return state.sessionId;
    const data = await api('/api/v1/session', { method: 'POST', body: '{}' });
    state.sessionId = data.session_id;
    if (state.heartbeat) clearInterval(state.heartbeat);
    state.heartbeat = setInterval(async () => {
      if (!state.sessionId) return;
      try {
        await fetch(`/api/v1/session/${encodeURIComponent(state.sessionId)}/heartbeat`, { method: 'POST', cache: 'no-store' });
      } catch {}
    }, Math.max(5000, (data.heartbeat_interval_s || 15) * 1000));
    return state.sessionId;
  }

  async function closeSession() {
    const id = state.sessionId;
    state.sessionId = null;
    if (!id) return;
    try { await fetch(`/api/v1/session/${encodeURIComponent(id)}`, { method: 'DELETE', keepalive: true }); } catch {}
  }

  async function refreshStatus() {
    try {
      const status = await api('/api/v1/status');
      const loaded = status.ollama?.loaded_models || [];
      const policy = status.model_policy || {};
      const primaryLoaded = loaded.some((name) => String(name).includes('qwen3:8b'));
      const fallbackLoaded = loaded.some((name) => String(name).includes('qwen3:4b'));

      els.runtimeDot.className = 'status-dot';
      if (!status.ollama?.reachable || !policy.allowed) {
        els.runtimeDot.classList.add('error');
        els.runtimeLabel.textContent = !status.ollama?.reachable ? 'Ollama unavailable' : 'Resource hold';
        els.runtimeSub.textContent = policy.reason || 'Production apps have priority';
      } else if (primaryLoaded) {
        els.runtimeLabel.textContent = '8B · Warm';
        els.runtimeSub.textContent = 'Local · CPU';
      } else if (fallbackLoaded) {
        els.runtimeLabel.textContent = '4B · Fallback';
        els.runtimeSub.textContent = 'Local · CPU';
      } else {
        els.runtimeDot.classList.add('sleeping');
        els.runtimeLabel.textContent = 'Sleeping';
        els.runtimeSub.textContent = `${policy.model?.includes('8b') ? '8B ready' : '4B ready'} · ${status.system?.available_memory_gib ?? '?'} GiB free`;
      }
    } catch {
      els.runtimeDot.className = 'status-dot error';
      els.runtimeLabel.textContent = 'Status unavailable';
      els.runtimeSub.textContent = 'MiniAI API';
    }
  }

  function groupFor(dateText) {
    const d = new Date(dateText);
    const now = new Date();
    const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    const that = new Date(d.getFullYear(), d.getMonth(), d.getDate());
    const days = Math.round((today - that) / 86400000);
    if (days <= 0) return 'Today';
    if (days === 1) return 'Yesterday';
    if (days <= 7) return 'Previous 7 days';
    if (days <= 30) return 'Previous 30 days';
    return 'Older';
  }

  async function loadChats() {
    try {
      const data = await api('/api/v1/chats?limit=200');
      state.chats = data.chats || [];
      renderChatList();
    } catch (err) {
      showToast(err.message);
    }
  }

  function renderChatList() {
    els.chatList.innerHTML = '';
    let lastGroup = '';
    for (const chat of state.chats) {
      const group = groupFor(chat.updated_at);
      if (group !== lastGroup) {
        const label = document.createElement('div');
        label.className = 'chat-group-label';
        label.textContent = group;
        els.chatList.appendChild(label);
        lastGroup = group;
      }
      const row = document.createElement('div');
      row.className = `chat-row${chat.id === state.currentChatId ? ' active' : ''}`;
      const select = document.createElement('button');
      select.className = 'chat-select';
      select.textContent = chat.title || 'New chat';
      select.title = chat.title || 'New chat';
      select.addEventListener('click', () => openChat(chat.id));
      const menu = document.createElement('button');
      menu.className = 'icon-button chat-menu';
      menu.textContent = '•••';
      menu.setAttribute('aria-label', 'Chat options');
      menu.addEventListener('click', (event) => {
        event.stopPropagation();
        chatOptions(chat);
      });
      row.append(select, menu);
      els.chatList.appendChild(row);
    }
  }

  async function chatOptions(chat) {
    const action = window.prompt('Type “rename” or “delete”.');
    if (!action) return;
    if (action.toLowerCase() === 'rename') {
      const title = window.prompt('Chat title:', chat.title || '');
      if (!title?.trim()) return;
      try {
        await api(`/api/v1/chats/${encodeURIComponent(chat.id)}`, { method: 'PATCH', body: JSON.stringify({ title: title.trim() }) });
        await loadChats();
        if (state.currentChatId === chat.id) els.chatTitle.textContent = title.trim();
      } catch (err) { showToast(err.message); }
    }
    if (action.toLowerCase() === 'delete') {
      if (!window.confirm(`Delete “${chat.title || 'New chat'}”?`)) return;
      try {
        await api(`/api/v1/chats/${encodeURIComponent(chat.id)}`, { method: 'DELETE' });
        if (state.currentChatId === chat.id) await newChat(false);
        await loadChats();
      } catch (err) { showToast(err.message); }
    }
  }

  async function newChat(create = true) {
    if (state.sending) return;
    state.currentChatId = null;
    els.chatTitle.textContent = 'New chat';
    clearConversation();
    renderChatList();
    els.input.focus();
    if (create) {
      try {
        const chat = await api('/api/v1/chats', { method: 'POST', body: '{}' });
        state.currentChatId = chat.id;
        els.chatTitle.textContent = chat.title || 'New chat';
        await loadChats();
      } catch (err) { showToast(err.message); }
    }
    await hydrateStandaloneRollbackAction();
    closeMobileSidebar();
  }

  async function openChat(id) {
    if (state.sending || !id) return;
    try {
      const detail = await api(`/api/v1/chats/${encodeURIComponent(id)}`);
      state.currentChatId = id;
      els.chatTitle.textContent = detail.chat?.title || 'Chat';
      renderChatList();
      renderConversation(detail.messages || []);
      await hydrateStandaloneRollbackAction();
      closeMobileSidebar();
    } catch (err) { showToast(err.message); }
  }

  function clearConversation() {
    state.conversationRevision += 1;
    els.conversation.querySelectorAll('.message').forEach((el) => el.remove());
    els.emptyState.hidden = false;
  }

  function renderConversation(messages) {
    clearConversation();
    if (!messages.length) return;
    els.emptyState.hidden = true;
    for (const message of messages) appendStoredMessage(message);
    scrollBottom(false);
  }

  function appendStoredMessage(message) {
    if (message.role === 'user') appendUser(message.content);
    if (message.role === 'assistant') appendAssistant(message.content, message.evidence || [], message.history_entry_id);
  }

  function appendUser(content) {
    els.emptyState.hidden = true;
    const wrap = document.createElement('div');
    wrap.className = 'message user';
    const bubble = document.createElement('div');
    bubble.className = 'user-bubble';
    bubble.textContent = content;
    wrap.appendChild(bubble);
    els.conversation.appendChild(wrap);
    scrollBottom();
  }

  function appendAssistant(content = '', evidence = [], historyEntryId = '') {
    els.emptyState.hidden = true;
    const wrap = document.createElement('div');
    wrap.className = 'message assistant';
    const head = document.createElement('div');
    head.className = 'assistant-head';
    head.innerHTML = '<div class="assistant-avatar">AI</div><div><strong>MiniAI</strong><br><span>Local · read-only</span></div>';
    const body = document.createElement('div');
    body.className = 'assistant-body';
    body.innerHTML = renderMarkdown(content);
    wrap.append(head, body);
    const historyId = String(historyEntryId || '').trim();
    if (historyId) wrap.dataset.historyId = historyId;
    if (historyId) wrap.appendChild(renderExecutionDetails(historyId));
    else if (evidence.length) wrap.appendChild(renderEvidence(evidence));
    els.conversation.appendChild(wrap);
    wireCopyButtons(wrap);
    if (historyId) hydrateHistoryActions(wrap, historyId, state.conversationRevision);
    return { wrap, body };
  }

  function renderEvidence(evidence) {
    const details = document.createElement('details');
    details.className = 'evidence-box';
    const summary = document.createElement('summary');
    summary.textContent = `Sources · ${evidence.length}`;
    const list = document.createElement('div');
    list.className = 'evidence-list';
    for (const item of evidence) {
      const row = document.createElement('div');
      row.className = 'evidence-item';
      const name = document.createElement('div');
      name.className = 'tool-name';
      name.textContent = item.tool_name || 'source';
      const info = document.createElement('div');
      info.innerHTML = `<div class="source-path">${escapeHTML(item.path || item.source || item.app || '')}</div><div>${escapeHTML(item.summary || '')}</div>`;
      row.append(name, info);
      list.appendChild(row);
    }
    details.append(summary, list);
    return details;
  }

  function renderExecutionDetails(historyEntryId) {
    const historyId = String(historyEntryId || '').trim();
    const details = document.createElement('details');
    details.className = 'execution-box';
    details.dataset.historyId = historyId;
    const summary = document.createElement('summary');
    summary.textContent = 'Details';
    const content = document.createElement('div');
    content.className = 'execution-content';
    details.append(summary, content);

    if (state.historyCache.has(historyId)) renderExecutionContent(details, summary, content, state.historyCache.get(historyId));
    details.addEventListener('toggle', () => {
      if (details.open && !details.dataset.loaded && !details.dataset.loading) {
        loadExecutionDetails(details, summary, content, historyId);
      }
    });
    return details;
  }

  async function fetchHistoryEntry(historyId) {
    if (state.historyCache.has(historyId)) return state.historyCache.get(historyId);
    if (state.historyRequests.has(historyId)) return state.historyRequests.get(historyId);
    const request = api(`/api/v1/history/${encodeURIComponent(historyId)}`)
      .then((history) => {
        state.historyCache.set(historyId, history);
        state.historyRequests.delete(historyId);
        return history;
      })
      .catch((error) => {
        state.historyRequests.delete(historyId);
        throw error;
      });
    state.historyRequests.set(historyId, request);
    return request;
  }

  async function loadExecutionDetails(details, summary, content, historyId) {
    details.dataset.loading = '1';
    content.replaceChildren(makeElement('div', 'execution-loading', 'Loading execution details…'));
    try {
      const history = await fetchHistoryEntry(historyId);
      if (!details.isConnected || details.dataset.historyId !== historyId) return;
      renderExecutionContent(details, summary, content, history);
    } catch {
      if (!details.isConnected || details.dataset.historyId !== historyId) return;
      renderExecutionError(details, summary, content, historyId);
    } finally {
      delete details.dataset.loading;
    }
  }

  function renderExecutionError(details, summary, content, historyId) {
    summary.textContent = 'Details';
    const error = makeElement('div', 'execution-error');
    error.setAttribute('role', 'status');
    error.appendChild(makeElement('span', '', 'Execution details unavailable.'));
    const retry = makeElement('button', 'execution-retry', 'Retry');
    retry.type = 'button';
    retry.addEventListener('click', () => loadExecutionDetails(details, summary, content, historyId));
    error.appendChild(retry);
    content.replaceChildren(error);
  }

  function renderExecutionContent(details, summary, content, history) {
    const reads = Array.isArray(history?.evidence_reads) ? history.evidence_reads : [];
    summary.textContent = executionSummary(history, reads);
    content.replaceChildren();

    const execution = makeElement('section', 'execution-section');
    execution.appendChild(makeElement('h4', 'execution-section-title', 'Execution'));
    const facts = makeElement('div', 'execution-facts');
    appendExecutionFact(facts, 'Status', friendlyStatus(history?.status), statusClass(history?.status));
    const mode = friendlyMode(history);
    appendExecutionFact(facts, 'Mode', mode);
    if (history?.model_invoked || mode === 'Deterministic' || history?.model) {
      appendExecutionFact(facts, 'Model', history?.model_invoked ? friendlyModel(history.model, history.model_mode) : 'Not used');
    }
    const confidence = friendlyConfidence(history?.confidence);
    if (confidence) appendExecutionFact(facts, 'Confidence', confidence, `confidence-${confidence.toLowerCase()}`);
    const duration = executionDuration(history);
    if (duration) appendExecutionFact(facts, duration.label, duration.value);
    execution.appendChild(facts);

    const targets = Array.isArray(history?.targets) ? history.targets.filter((target) => target?.display_name || target?.canonical_id) : [];
    if (targets.length) {
      const targetBlock = makeElement('div', 'execution-targets');
      targetBlock.appendChild(makeElement('div', 'execution-label', targets.length === 1 ? 'Target' : 'Targets'));
      const targetList = makeElement('div', 'execution-target-list');
      for (const target of targets) {
        const item = makeElement('div', 'execution-target');
        item.append(
          makeElement('span', 'execution-target-kind', humanizeIdentifier(target.kind || 'target')),
          makeElement('span', 'execution-target-name', target.display_name || target.canonical_id),
        );
        targetList.appendChild(item);
      }
      targetBlock.appendChild(targetList);
      execution.appendChild(targetBlock);
    }

    const auditNotes = [];
    if (history?.request_redacted || history?.result_redacted) auditNotes.push('Audit copy redacted for safety.');
    if (history?.request_truncated || history?.result_truncated) auditNotes.push('Audit copy truncated to storage limit.');
    if (auditNotes.length) {
      const notes = makeElement('div', 'execution-notes');
      for (const note of auditNotes) notes.appendChild(makeElement('p', '', note));
      execution.appendChild(notes);
    }
    content.appendChild(execution);

    if (reads.length) content.appendChild(renderHistoryEvidence(reads));

    const technical = renderExecutionTechnical(history);
    if (technical) content.appendChild(technical);
    details.dataset.loaded = '1';
  }

  function executionSummary(history, reads) {
    const parts = ['Details'];
    const status = friendlyStatus(history?.status);
    const confidence = friendlyConfidence(history?.confidence);
    const mode = friendlyMode(history);
    if (status && status !== 'Completed') parts.push(status);
    if (confidence) parts.push(`${confidence} confidence`);
    else if (mode === 'Deterministic') parts.push(mode);
    else if (!reads.length && history?.model_invoked) parts.push(friendlyModel(history.model));
    else if (mode && mode !== 'Conversation') parts.push(mode);
    if (reads.length) parts.push(`${reads.length} source${reads.length === 1 ? '' : 's'}`);
    return parts.join(' · ');
  }

  function friendlyStatus(status) {
    const labels = {
      running: 'Running', succeeded: 'Completed', failed: 'Failed', canceled: 'Canceled', interrupted: 'Interrupted',
    };
    return labels[String(status || '').toLowerCase()] || humanizeIdentifier(status || 'Unknown');
  }

  function statusClass(status) {
    const value = String(status || '').toLowerCase();
    if (value === 'succeeded') return 'status-completed';
    if (value === 'failed') return 'status-failed';
    if (value === 'canceled' || value === 'interrupted') return 'status-muted';
    return '';
  }

  function friendlyMode(history) {
    const answerMode = String(history?.answer_mode || '').toLowerCase();
    if (answerMode === 'deterministic') return 'Deterministic';
    if (answerMode === 'phase2c' || answerMode === 'agent') return 'Investigation';
    if (answerMode === 'conversation' || history?.kind === 'conversation') return 'Conversation';
    if (history?.kind === 'investigation') return 'Investigation';
    return humanizeIdentifier(answerMode || history?.kind || 'Execution');
  }

  function friendlyModel(model, modelMode = '') {
    const value = String(model || '').trim();
    const match = value.match(/^qwen3:(\d+(?:\.\d+)?b)/i);
    const name = match ? `Qwen3 ${match[1].toUpperCase()}` : (value || 'Local model');
    const mode = String(modelMode || '').toLowerCase();
    if (mode === 'primary') return `${name} · Primary`;
    if (mode === 'fallback') return `${name} · Fallback`;
    return name;
  }

  function friendlyConfidence(confidence) {
    const value = String(confidence || '').toLowerCase();
    if (value === 'high') return 'High';
    if (value === 'medium') return 'Medium';
    if (value === 'low') return 'Low';
    return '';
  }

  function executionDuration(history) {
    if (positiveNumber(history?.investigation_seconds)) {
      return { label: 'Investigation', value: formatDuration(Number(history.investigation_seconds)) };
    }
    if (positiveNumber(history?.total_seconds)) {
      return { label: 'Model time', value: formatDuration(Number(history.total_seconds)) };
    }
    const started = Date.parse(history?.started_at || '');
    const completed = Date.parse(history?.completed_at || '');
    if (Number.isFinite(started) && Number.isFinite(completed) && completed > started) {
      return { label: 'Elapsed', value: formatDuration((completed - started) / 1000) };
    }
    return null;
  }

  function formatDuration(seconds) {
    if (seconds >= 60) {
      let minutes = Math.floor(seconds / 60);
      let remainder = Math.round(seconds - minutes * 60);
      if (remainder === 60) { minutes += 1; remainder = 0; }
      return remainder ? `${minutes}m ${remainder}s` : `${minutes}m`;
    }
    const rounded = Math.round(seconds * 10) / 10;
    return `${rounded}s`;
  }

  function positiveNumber(value) {
    return Number.isFinite(Number(value)) && Number(value) > 0;
  }

  function appendExecutionFact(container, label, value, valueClass = '') {
    if (!value) return;
    const fact = makeElement('div', 'execution-fact');
    fact.append(
      makeElement('div', 'execution-label', label),
      makeElement('div', `execution-value${valueClass ? ` ${valueClass}` : ''}`, value),
    );
    container.appendChild(fact);
  }

  function renderHistoryEvidence(reads) {
    const section = makeElement('section', 'execution-section execution-evidence');
    section.appendChild(makeElement('h4', 'execution-section-title', 'Evidence'));
    const followUp = reads.filter((read) => Number(read?.evidence_round) === 2);
    if (followUp.length) {
      const firstPass = reads.filter((read) => Number(read?.evidence_round) !== 2);
      if (firstPass.length) appendEvidenceGroup(section, 'First pass', firstPass);
      appendEvidenceGroup(section, 'Follow-up', followUp);
    } else {
      section.appendChild(renderHistoryEvidenceList(reads));
    }
    return section;
  }

  function appendEvidenceGroup(section, label, reads) {
    section.appendChild(makeElement('h5', 'execution-evidence-group', label));
    section.appendChild(renderHistoryEvidenceList(reads));
  }

  function renderHistoryEvidenceList(reads) {
    const list = makeElement('div', 'execution-evidence-list');
    for (const read of reads) {
      const item = makeElement('div', 'execution-evidence-item');
      item.appendChild(makeElement('div', 'execution-evidence-name', friendlyCapability(read?.capability)));
      const body = makeElement('div', 'execution-evidence-body');
      const context = evidenceContext(read?.arguments);
      if (context) body.appendChild(makeElement('div', 'execution-evidence-context', context));
      if (read?.safe_summary) body.appendChild(makeElement('div', 'execution-evidence-summary', read.safe_summary));
      const readState = evidenceReadState(read);
      if (readState) body.appendChild(makeElement('div', 'execution-evidence-state', readState));
      item.appendChild(body);
      list.appendChild(item);
    }
    return list;
  }

  function friendlyCapability(capability) {
    const labels = {
      get_app_context: 'ReactorLab', list_apps: 'Applications', get_platform_overview: 'Platform overview',
      read_host_history: 'Host history', read_temperature_history: 'Temperature history',
      read_infrastructure_events: 'Infrastructure events', read_activity: 'Recent activity',
      read_recovery: 'Restart & recovery', read_service_history: 'Service history',
      read_application_history: 'Application history', read_deployment_history: 'Deployment history',
      list_databases: 'Databases', read_database_backups: 'Database backups',
      list_repository: 'Repository', search_repository: 'Repository search', read_repository_file: 'Repository file',
      read_runtime_logs: 'Runtime logs', read_deployment_logs: 'Deployment logs',
    };
    return labels[capability] || humanizeIdentifier(capability || 'Source');
  }

  function evidenceContext(args) {
    if (!args || typeof args !== 'object') return '';
    const values = [];
    const push = (value) => {
      if (['string', 'number', 'boolean'].includes(typeof value) && String(value).trim()) values.push(String(value).trim());
    };
    push(args.app);
    push(args.service);
    push(args.database_id);
    push(args.path);
    push(args.range);
    if (args.from || args.to) {
      const from = ['string', 'number'].includes(typeof args.from) ? String(args.from) : '';
      const to = ['string', 'number'].includes(typeof args.to) ? String(args.to) : '';
      push(from && to ? `${from} → ${to}` : (from || to));
    }
    return [...new Set(values)].join(' · ');
  }

  function evidenceReadState(read) {
    const values = [];
    const status = String(read?.status || '').toLowerCase();
    const availability = String(read?.availability || '').toLowerCase();
    if (status && status !== 'completed') values.push(humanizeIdentifier(status));
    if (availability && availability !== 'available') values.push(humanizeIdentifier(availability));
    return values.join(' · ');
  }

  function renderExecutionTechnical(history) {
    const rows = [];
    if (history?.route) rows.push(['Route', friendlyRoute(history.route)]);
    if (Number(history?.evidence_rounds) > 0) rows.push(['Evidence passes', String(history.evidence_rounds)]);
    if (Number(history?.tool_calls) > 0) rows.push(['Reads', String(history.tool_calls)]);
    if (Number(history?.second_round_reads) > 0) rows.push(['Follow-up reads', String(history.second_round_reads)]);
    if (Number(history?.reasoner_calls) > 0) rows.push(['Reasoner calls', String(history.reasoner_calls)]);
    if (Number(history?.planner_calls) > 0) rows.push(['Planner calls', String(history.planner_calls)]);
    if (history?.answer_validation) rows.push(['Validation', friendlyValidation(history.answer_validation)]);
    if (history?.model_invoked && Number(history?.prompt_tokens) > 0) rows.push(['Prompt', `${formatInteger(history.prompt_tokens)} tokens`]);
    if (history?.model_invoked && Number(history?.generated_tokens) > 0) rows.push(['Generated', `${formatInteger(history.generated_tokens)} tokens`]);

    const links = Array.isArray(history?.links) ? history.links : [];
    if (!rows.length && !links.length && !history?.links_truncated) return null;
    const details = document.createElement('details');
    details.className = 'execution-technical';
    const summary = document.createElement('summary');
    summary.textContent = 'Technical';
    const body = makeElement('div', 'execution-technical-body');
    if (rows.length) {
      const grid = makeElement('div', 'execution-technical-grid');
      for (const [label, value] of rows) appendExecutionFact(grid, label, value);
      body.appendChild(grid);
    }
    if (links.length) {
      const linkBlock = makeElement('div', 'execution-links');
      linkBlock.appendChild(makeElement('div', 'execution-label', 'Related executions'));
      for (const link of links) {
        linkBlock.appendChild(makeElement('div', 'execution-link', `${friendlyRelation(link?.relation)} related execution`));
      }
      body.appendChild(linkBlock);
    }
    if (history?.links_truncated) body.appendChild(makeElement('p', 'execution-technical-note', 'Additional links not shown.'));
    details.append(summary, body);
    return details;
  }

  function friendlyValidation(validation) {
    const labels = {
      valid: 'Validated', invalid: 'Fallback used (validation failed)', transport_error: 'Model unavailable / transport issue',
    };
    return labels[String(validation || '').toLowerCase()] || humanizeIdentifier(validation);
  }

  function friendlyRoute(route) {
    const labels = {
      current_platform_health: 'Platform health', thermal_investigation: 'Thermal investigation',
      restart_investigation: 'Restart & recovery', restart_recovery_investigation: 'Restart & recovery',
      application_current: 'Application status', application_current_status: 'Application status',
      application_performance: 'Application performance', application_performance_investigation: 'Application performance',
      deployment_correlation: 'Deployment correlation', deployment_correlation_investigation: 'Deployment correlation',
      database_investigation: 'Database investigation', database_backup_investigation: 'Database investigation',
      repository_investigation: 'Repository investigation', repository_source_investigation: 'Repository investigation',
      exact_current_fact: 'Exact current fact',
    };
    return labels[route] || humanizeIdentifier(route);
  }

  function friendlyRelation(relation) {
    const labels = { undo_of: 'Undo of', recovery_for: 'Recovery for', preview_for: 'Preview for', code_change_for: 'Code change for' };
    return labels[relation] || humanizeIdentifier(relation || 'Related to');
  }

  function humanizeIdentifier(value) {
    const text = String(value || '').replace(/[_-]+/g, ' ').trim();
    return text ? text.charAt(0).toUpperCase() + text.slice(1) : '';
  }

  function formatInteger(value) {
    return new Intl.NumberFormat().format(Math.max(0, Math.round(Number(value) || 0)));
  }

  function makeElement(tag, className = '', text = '') {
    const element = document.createElement(tag);
    if (className) element.className = className;
    if (text !== '') element.textContent = String(text);
    return element;
  }

  function replaceLiveToolsWithStoredDetails(assistant, stored) {
    if (!assistant?.wrap?.isConnected || stored?.role !== 'assistant') return;
    const historyId = String(stored.history_entry_id || '').trim();
    const evidence = Array.isArray(stored.evidence) ? stored.evidence : [];
    if (historyId) {
      assistant.wrap.dataset.historyId = historyId;
      assistant.wrap.querySelector('.tool-box')?.remove();
      assistant.wrap.querySelector('.evidence-box')?.remove();
      assistant.wrap.querySelector('.execution-box')?.remove();
      assistant.wrap.appendChild(renderExecutionDetails(historyId));
      hydrateHistoryActions(assistant.wrap, historyId, state.conversationRevision);
    } else if (evidence.length) {
      assistant.wrap.querySelector('.tool-box')?.remove();
      assistant.wrap.querySelector('.execution-box')?.remove();
      assistant.wrap.appendChild(renderEvidence(evidence));
    }
  }

  async function fetchHistoryActions(historyId) {
    if (state.actionRequests.has(historyId)) return state.actionRequests.get(historyId);
    const request = api('/api/admin/actions?history_id=' + encodeURIComponent(historyId));
    state.actionRequests.set(historyId, request);
    try {
      return await request;
    } finally {
      if (state.actionRequests.get(historyId) === request) state.actionRequests.delete(historyId);
    }
  }

  async function hydrateHistoryActions(wrap, historyId, revision) {
    if (!actionControls) return;
    try {
      const payload = await fetchHistoryActions(historyId);
      if (!actionOwnerMatches(wrap, historyId, revision)
        || payload?.history_id !== historyId
        || !Array.isArray(payload?.actions)) return;

      for (const value of payload.actions) {
        const action = actionControls.restoredAction(value, historyId);
        if (action) upsertActionCard(wrap, action);
      }
    } catch (error) {
      if (!actionOwnerMatches(wrap, historyId, revision)) return;
      if (error.status === 401 || error.status === 403) markActionCardsAccessRequired(wrap);
    }
  }

  function actionOwnerMatches(wrap, historyId, revision) {
    return wrap?.isConnected
      && wrap.dataset.historyId === historyId
      && state.conversationRevision === revision;
  }

  function markActionCardsAccessRequired(wrap) {
    for (const card of wrap.querySelectorAll('.action-card')) {
      const cardState = actionCardStates.get(card);
      if (!cardState) continue;
      cardState.accessRequired = true;
      cardState.notice = 'Administrator access is required to manage this action.';
      renderActionCard(card);
    }
  }

  function upsertActionCard(wrap, action, reason = '') {
    if (!wrap?.isConnected || !actionControls) return null;
    let card = Array.from(wrap.querySelectorAll('.action-card'))
      .find((candidate) => candidate.dataset.actionId === action.action_id);
    if (!card) {
      card = document.createElement('section');
      card.className = 'action-card';
      card.dataset.actionId = action.action_id;
      const reference = wrap.querySelector('.tool-box, .evidence-box, .execution-box');
      if (reference) wrap.insertBefore(card, reference);
      else wrap.appendChild(card);
    }

    const previous = actionCardStates.get(card);
    if (previous?.pending) return card;
    if (previous?.action.updated_at && action.updated_at
      && Date.parse(action.updated_at) < Date.parse(previous.action.updated_at)) return card;
    const safeReason = typeof reason === 'string' && reason.trim()
      ? reason.trim()
      : (previous?.reason || (action.kind === 'rollback_deployment'
        ? 'Direct rollback request bound to the exact deployment transition shown below.'
        : 'MiniAI recommended this restart during the investigation.'));
    actionCardStates.set(card, {
      action,
      reason: safeReason,
      pending: false,
      accessRequired: false,
      notice: '',
      refreshAvailable: false,
      detailsOpen: previous?.detailsOpen || false,
      detailsLoaded: previous?.action.updated_at === action.updated_at && previous?.detailsLoaded || false,
      detailsLoading: false,
      detailsError: '',
      timeline: previous?.action.updated_at === action.updated_at ? previous?.timeline || null : null,
      observation: previous?.action.updated_at === action.updated_at ? previous?.observation || null : null,
      observationLoading: false,
      observationError: '',
      warningAcknowledged: previous?.action.updated_at === action.updated_at
        && previous?.warningAcknowledged || false,
    });
    renderActionCard(card);
    return card;
  }

  function renderActionCard(card) {
    const cardState = actionCardStates.get(card);
    if (!cardState || !actionControls) return;
    const action = cardState.action;
    const presentation = actionControls.presentationFor(action);
    if (!presentation) return;
    card.className = 'action-card action-card-' + action.state;
    card.replaceChildren();

    card.appendChild(makeElement('div', 'action-card-label', presentation.label));
    const rollback = action.kind === 'rollback_deployment';
    card.appendChild(makeElement('h3', 'action-card-title',
      (rollback ? 'Rollback deployment · ' : 'Restart ') + action.target.id));
    if (cardState.reason) {
      card.appendChild(makeElement('p', 'action-card-reason', cardState.reason));
    }
    if (presentation.status) {
      card.appendChild(makeElement('p', 'action-card-status', presentation.status));
    }
    if (action.state === 'awaiting_confirmation') {
      card.appendChild(makeElement('div', 'action-card-meta', rollback
        ? 'Confirmation required · Irreversible'
        : 'Confirmation required · Recoverable'));
      if (rollback) {
        const warning = makeElement('section', 'action-card-warning');
        warning.appendChild(makeElement('strong', '', 'Irreversible rollback warning'));
        warning.appendChild(makeElement('p', '', 'This changes the active application to the exact previous deployment authorized by this action. Database or schema changes may not be automatically reversed.'));
        if (cardState.warningAcknowledged) {
          warning.appendChild(makeElement('div', 'action-warning-acknowledged', 'Warning acknowledged. Confirm authorizes only; it does not execute rollback.'));
        } else {
          warning.appendChild(actionButton('Acknowledge warning', 'action-card-secondary', cardState.pending, () => {
            const latest = actionCardStates.get(card);
            if (!latest || latest.action.state !== 'awaiting_confirmation') return;
            latest.warningAcknowledged = true;
            renderActionCard(card);
          }));
        }
        card.appendChild(warning);
      }
    }
    if (cardState.notice) {
      const notice = makeElement('div', 'action-card-notice', cardState.notice);
      notice.setAttribute('role', 'status');
      card.appendChild(notice);
    }

    card.appendChild(renderActionDetails(card, cardState));

    const controls = actionControls.controlsFor(action);
    if (controls.length || cardState.refreshAvailable) {
      const actions = makeElement('div', 'action-card-actions');
      for (const control of controls) {
        if (control === 'confirm') {
          actions.appendChild(actionButton(rollback ? 'Confirm rollback' : 'Confirm restart', 'action-card-primary',
            cardState.pending || (rollback && !cardState.warningAcknowledged), () => confirmAction(card)));
        } else if (control === 'dismiss') {
          actions.appendChild(actionButton('Dismiss', 'action-card-secondary', cardState.pending, () => dismissAction(card)));
        } else if (control === 'execute') {
          actions.appendChild(actionButton(rollback ? 'Execute rollback' : 'Execute restart', 'action-card-primary', cardState.pending, () => executeAction(card)));
        } else if (control === 'refresh') {
          actions.appendChild(actionButton('Refresh action record', 'action-card-secondary', cardState.pending, () => refreshActionCard(card)));
        }
      }
      if (cardState.refreshAvailable && !controls.includes('refresh')) {
        actions.appendChild(actionButton('Refresh action record', 'action-card-secondary', cardState.pending, () => refreshActionCard(card)));
      }
      card.appendChild(actions);
    }
    if (cardState.detailsOpen && !cardState.detailsLoaded && !cardState.detailsLoading) {
      Promise.resolve().then(() => {
        if (actionCardStates.get(card) === cardState && cardState.detailsOpen
          && !cardState.detailsLoaded && !cardState.detailsLoading) loadActionDetails(card);
      });
    }
  }

  function renderActionDetails(card, cardState) {
    const action = cardState.action;
    const details = makeElement('details', 'action-card-details');
    details.open = cardState.detailsOpen;
    const summary = makeElement('summary', 'action-card-details-summary', 'Action details');
    const content = makeElement('div', 'action-card-details-content');
    details.append(summary, content);
    if (details.open) renderActionDetailsContent(card, cardState, content);
    details.addEventListener('toggle', () => {
      if (actionCardStates.get(card) !== cardState) return;
      cardState.detailsOpen = Boolean(details.open);
      if (details.open && !cardState.detailsLoaded && !cardState.detailsLoading) loadActionDetails(card);
    });
    return details;
  }

  function renderActionDetailsContent(card, cardState, content) {
    const action = cardState.action;
    const details = actionControls.detailsFor(action);
    if (!details) {
      content.appendChild(makeElement('p', 'action-details-safe-error', 'Action details are unavailable.'));
      return;
    }

    const facts = makeElement('dl', 'action-details-facts');
    appendActionDetail(facts, 'Action type', details.action_type);
    appendActionDetail(facts, 'Target', details.target);
    appendActionDetail(facts, 'Origin', details.origin);
    appendActionDetail(facts, 'Safety', details.safety_class);
    appendActionDetail(facts, 'Lifecycle', details.lifecycle);
    appendActionDetail(facts, 'Execution outcome', details.outcome);
    if (details.intended_current_commit) appendActionDetail(facts, 'Intended current deployment', details.intended_current_commit);
    if (details.intended_previous_commit) appendActionDetail(facts, 'Intended rollback target', details.intended_previous_commit);
    if (details.intended_current_activated_at) appendActionDetail(facts, 'Intended current activated', formatActionTimestamp(details.intended_current_activated_at));
    if (details.intended_previous_activated_at) appendActionDetail(facts, 'Rollback target activated', formatActionTimestamp(details.intended_previous_activated_at));
    appendActionDetail(facts, 'Created', formatActionTimestamp(details.created_at));
    appendActionDetail(facts, 'Last updated', formatActionTimestamp(details.updated_at));
    if (details.execution_started_at) appendActionDetail(facts, 'Execution started', formatActionTimestamp(details.execution_started_at));
    if (details.execution_completed_at) appendActionDetail(facts, 'Completed', formatActionTimestamp(details.execution_completed_at));
    if (details.outcome_recorded_at) appendActionDetail(facts, 'Outcome recorded', formatActionTimestamp(details.outcome_recorded_at));
    if (details.duration_milliseconds !== null) appendActionDetail(facts, 'Duration', formatActionDuration(details.duration_milliseconds));
    content.appendChild(facts);

    const failure = actionControls.failureFor(action);
    if (failure) {
      const failureSection = makeElement('section', 'action-details-section action-details-failure');
      failureSection.appendChild(makeElement('h4', 'action-details-heading', 'Failure information'));
      failureSection.appendChild(makeElement('p', '', failure.explanation));
      failureSection.appendChild(makeElement('p', 'action-details-guidance', failure.guidance));
      failureSection.appendChild(makeElement('div', 'action-details-category', 'Category · ' + failure.category));
      content.appendChild(failureSection);
    }

    if (action.state === 'executing') {
      const unknown = makeElement('section', 'action-details-section action-details-unknown');
      unknown.appendChild(makeElement('h4', 'action-details-heading', 'Outcome remains unknown'));
      const operation = action.kind === 'rollback_deployment' ? 'rollback' : 'restart';
      unknown.appendChild(makeElement('p', '', `MiniAI cannot confirm whether the ${operation} completed. This action will not automatically execute again.`));
      unknown.appendChild(makeElement('p', '', `Refreshing reads durable state only and does not resend the ${operation}. A current application observation is not proof of this action’s outcome.`));
      content.appendChild(unknown);
    }

    if (['executing', 'succeeded', 'failed'].includes(action.state)) {
      const observation = makeElement('section', 'action-details-section action-observation');
      observation.appendChild(makeElement('h4', 'action-details-heading', 'Current application observation'));
      if (cardState.observationLoading) {
        observation.appendChild(makeElement('p', 'action-details-loading', 'Reading current application state…'));
      } else if (cardState.observation) {
        if (action.kind === 'rollback_deployment') {
          observation.appendChild(makeElement('p', 'action-observation-value',
            cardState.observation.deployment.commitSha + ' · observed ' + formatActionTimestamp(cardState.observation.observed_at)));
          observation.appendChild(makeElement('p', 'action-observation-note', 'This read-only deployment identity does not establish whether this rollback caused the current state.'));
        } else {
          const current = actionControls.friendlyObservationStatus(cardState.observation.status);
          observation.appendChild(makeElement('p', 'action-observation-value', current + ' · observed ' + formatActionTimestamp(cardState.observation.observed_at)));
          observation.appendChild(makeElement('p', 'action-observation-note', 'This read-only observation does not establish whether this restart caused the current state.'));
        }
      } else if (cardState.observationError) {
        observation.appendChild(makeElement('p', 'action-details-safe-error', cardState.observationError));
      } else {
        observation.appendChild(makeElement('p', 'action-details-loading', 'Current state has not been observed.'));
      }
      observation.appendChild(actionButton('Refresh observation', 'action-card-secondary', cardState.observationLoading, () => refreshActionObservation(card)));
      content.appendChild(observation);
    }

    const timeline = makeElement('section', 'action-details-section action-timeline');
    timeline.appendChild(makeElement('h4', 'action-details-heading', 'Timeline'));
    if (cardState.detailsLoading) {
      timeline.appendChild(makeElement('p', 'action-details-loading', 'Loading durable events…'));
    } else if (Array.isArray(cardState.timeline)) {
      const list = makeElement('ol', 'action-timeline-list');
      for (const event of cardState.timeline) {
        const item = makeElement('li', 'action-timeline-item');
        const copy = makeElement('div', 'action-timeline-copy');
        copy.appendChild(makeElement('strong', '', event.label));
        copy.appendChild(makeElement('span', '', formatActionTimestamp(event.timestamp)));
        if (event.failure_category) copy.appendChild(makeElement('span', 'action-details-category', 'Category · ' + event.failure_category));
        item.appendChild(copy);
        list.appendChild(item);
      }
      timeline.appendChild(list);
    } else {
      timeline.appendChild(makeElement('p', 'action-details-safe-error', cardState.detailsError || 'Durable timeline unavailable.'));
    }
    content.appendChild(timeline);

    const technical = makeElement('details', 'action-technical-details');
    technical.appendChild(makeElement('summary', '', 'Technical reference'));
    technical.appendChild(makeElement('div', 'action-technical-id', details.action_id));
    content.appendChild(technical);
  }

  function appendActionDetail(list, label, value) {
    if (!value) return;
    const row = makeElement('div', 'action-detail-row');
    row.appendChild(makeElement('dt', '', label));
    row.appendChild(makeElement('dd', '', value));
    list.appendChild(row);
  }

  function formatActionTimestamp(value) {
    if (!value || !Number.isFinite(Date.parse(value))) return 'Unavailable';
    return new Date(value).toLocaleString();
  }

  function formatActionDuration(milliseconds) {
    const value = Number(milliseconds);
    if (!Number.isFinite(value) || value < 0) return 'Unavailable';
    if (value < 1000) return (value / 1000).toFixed(1) + 's';
    if (value < 60000) return (value / 1000).toFixed(value < 10000 ? 1 : 0) + 's';
    const minutes = Math.floor(value / 60000);
    const seconds = Math.round((value % 60000) / 1000);
    return minutes + 'm ' + seconds + 's';
  }

  async function loadActionDetails(card) {
    const cardState = actionCardStates.get(card);
    if (!cardState || cardState.detailsLoading) return;
    const revision = state.conversationRevision;
    cardState.detailsLoading = true;
    cardState.detailsError = '';
    if (['executing', 'succeeded', 'failed'].includes(cardState.action.state)) {
      cardState.observationLoading = true;
      cardState.observationError = '';
      cardState.observation = null;
    }
    renderActionCard(card);

    const action = cardState.action;
    const timelineRequest = adminActionFetch(actionControls.requestFor('timeline', action.action_id));
    const observationRequest = ['executing', 'succeeded', 'failed'].includes(action.state)
      ? adminActionFetch(actionControls.requestFor('observation', action.action_id))
      : Promise.resolve(null);
    const [timelineResult, observationResult] = await Promise.allSettled([timelineRequest, observationRequest]);
    if (!actionCardStillCurrent(card, cardState, revision)) return;

    if (timelineResult.status === 'fulfilled') {
      cardState.timeline = actionControls.timelineFrom(timelineResult.value, action.action_id, action.state, action.kind);
      if (!cardState.timeline) cardState.detailsError = 'Durable timeline could not be safely validated.';
    } else {
      cardState.detailsError = timelineResult.reason?.status === 401 || timelineResult.reason?.status === 403
        ? 'Administrator access is required to read the durable timeline.'
        : 'Durable timeline unavailable.';
    }
    if (observationResult.status === 'fulfilled' && observationResult.value) {
      cardState.observation = actionControls.observationFrom(observationResult.value, action);
      if (!cardState.observation) cardState.observationError = 'Current observation could not be safely validated.';
    } else if (observationResult.status === 'rejected') {
      cardState.observationError = observationResult.reason?.status === 401 || observationResult.reason?.status === 403
        ? 'Administrator access is required to read the current observation.'
        : 'Current application observation unavailable.';
    }
    cardState.detailsLoading = false;
    cardState.observationLoading = false;
    cardState.detailsLoaded = true;
    renderActionCard(card);
  }

  async function refreshActionObservation(card) {
    const cardState = actionCardStates.get(card);
    if (!cardState || cardState.observationLoading) return;
    const revision = state.conversationRevision;
    const action = cardState.action;
    cardState.observationLoading = true;
    cardState.observationError = '';
    cardState.observation = null;
    renderActionCard(card);
    try {
      const value = await adminActionFetch(actionControls.requestFor('observation', action.action_id));
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      cardState.observation = actionControls.observationFrom(value, action);
      if (!cardState.observation) cardState.observationError = 'Current observation could not be safely validated.';
    } catch (error) {
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      cardState.observationError = error.status === 401 || error.status === 403
        ? 'Administrator access is required to read the current observation.'
        : 'Current application observation unavailable.';
    } finally {
      if (actionCardStillCurrent(card, cardState, revision)) {
        cardState.observationLoading = false;
        renderActionCard(card);
      }
    }
  }

  function actionButton(label, className, disabled, handler) {
    const button = makeElement('button', 'action-card-button ' + className, label);
    button.type = 'button';
    button.disabled = disabled;
    button.addEventListener('click', handler);
    return button;
  }

  function confirmAction(card) {
    const cardState = actionCardStates.get(card);
    const action = cardState?.action;
    const request = actionControls?.requestFor('confirm', action, cardState?.warningAcknowledged);
    if (request) submitActionMutation(card, request,
      action.kind === 'rollback_deployment' ? 'Authorizing rollback…' : 'Confirming restart…');
  }

  function dismissAction(card) {
    const action = actionCardStates.get(card)?.action;
    const request = actionControls?.requestFor('dismiss', action?.action_id);
    if (request) submitActionMutation(card, request, 'Dismissing recommendation…');
  }

  function executeAction(card) {
    const action = actionCardStates.get(card)?.action;
    const request = actionControls?.requestFor('execute', action);
    if (request) submitActionMutation(card, request, action.kind === 'rollback_deployment'
      ? 'Executing authorized rollback…' : 'Executing authorized restart…');
  }

  async function submitActionMutation(card, request, pendingMessage) {
    const cardState = actionCardStates.get(card);
    if (!cardState || cardState.pending) return;
    const revision = state.conversationRevision;
    cardState.pending = true;
    cardState.notice = pendingMessage;
    cardState.accessRequired = false;
    cardState.refreshAvailable = false;
    renderActionCard(card);

    try {
      const body = await adminActionFetch(request);
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      if (!applyAuthoritativeAction(card, cardState, body)) {
        const error = new Error('Action state could not be verified.');
        error.ambiguous = true;
        throw error;
      }
    } catch (error) {
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      if (applyAuthoritativeAction(card, cardState, error.body)) {
        // Execution failures can carry a final authoritative action response.
      } else if (error.status === 401 || error.status === 403) {
        cardState.accessRequired = true;
        cardState.notice = 'Administrator access is required to manage this action.';
      } else if (error.status === 409 || !error.status || error.status >= 500 || error.ambiguous) {
        await reconcileActionCard(card, cardState, revision);
      } else {
        cardState.notice = 'The action request was not accepted. Refresh the action state before trying again.';
        cardState.refreshAvailable = true;
      }
    } finally {
      if (actionCardStillCurrent(card, cardState, revision)) {
        cardState.pending = false;
        renderActionCard(card);
      }
    }
  }

  async function refreshActionCard(card) {
    const cardState = actionCardStates.get(card);
    if (!cardState || cardState.pending) return;
    const revision = state.conversationRevision;
    cardState.pending = true;
    cardState.notice = 'Refreshing action state…';
    cardState.refreshAvailable = false;
    renderActionCard(card);
    const refreshed = await reconcileActionCard(card, cardState, revision);
    if (actionCardStillCurrent(card, cardState, revision)) {
      if (refreshed) cardState.notice = `Durable action record refreshed. No ${cardState.action.kind === 'rollback_deployment' ? 'rollback' : 'restart'} was resent.`;
      cardState.pending = false;
      renderActionCard(card);
    }
  }

  async function reconcileActionCard(card, cardState, revision) {
    try {
      const body = await adminActionFetch(actionControls.requestFor('refresh', cardState.action.action_id));
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      if (!applyAuthoritativeAction(card, cardState, body)) throw new Error('invalid action response');
      return true;
    } catch (error) {
      if (!actionCardStillCurrent(card, cardState, revision)) return;
      if (error.status === 401 || error.status === 403) {
        cardState.accessRequired = true;
        cardState.notice = 'Administrator access is required to manage this action.';
      } else {
        cardState.notice = 'Action state could not be verified. Refresh status before trying again.';
        cardState.refreshAvailable = true;
      }
      return false;
    }
  }

  function applyAuthoritativeAction(card, cardState, value) {
    const historyId = card.closest('.message.assistant')?.dataset.historyId || '';
    const action = actionControls?.restoredAction(value, historyId);
    if (!action || action.action_id !== cardState.action.action_id) return false;
    const changed = action.updated_at !== cardState.action.updated_at || action.state !== cardState.action.state;
    cardState.action = action;
    cardState.accessRequired = false;
    cardState.notice = '';
    cardState.refreshAvailable = false;
    if (changed) {
      cardState.detailsLoaded = false;
      cardState.detailsError = '';
      cardState.timeline = null;
      cardState.observation = null;
      cardState.observationError = '';
    }
    return true;
  }

  function standaloneRollbackOwner() {
    let owner = els.conversation.querySelector('.standalone-rollback-action');
    if (!owner) {
      owner = document.createElement('div');
      owner.className = 'message assistant standalone-rollback-action';
      els.conversation.appendChild(owner);
    }
    return owner;
  }

  function rememberStandaloneRollback(actionID) {
    try { window.localStorage?.setItem(standaloneRollbackStorageKey, actionID); } catch {}
  }

  function rememberedStandaloneRollback() {
    try { return window.localStorage?.getItem(standaloneRollbackStorageKey) || ''; } catch { return ''; }
  }

  async function hydrateStandaloneRollbackAction() {
    const actionID = rememberedStandaloneRollback();
    const request = actionControls?.requestFor('refresh', actionID);
    if (!request) return;
    try {
      const value = await adminActionFetch(request);
      const action = actionControls.restoredAction(value);
      if (!action || action.kind !== 'rollback_deployment') return;
      els.emptyState.hidden = true;
      upsertActionCard(standaloneRollbackOwner(), action);
    } catch (error) {
      if (error.status !== 401 && error.status !== 403 && error.status !== 404) {
        showToast('Saved rollback action could not be refreshed.');
      }
    }
  }

  async function createStandaloneRollbackAction() {
    const applicationID = String(window.prompt?.('Application ID to roll back:') || '').trim();
    const request = actionControls?.createRollbackRequest(applicationID);
    if (!request) {
      if (applicationID) showToast('Enter a valid application ID.');
      return;
    }
    try {
      const value = await adminActionFetch(request);
      const action = actionControls.restoredAction(value);
      if (!action || action.kind !== 'rollback_deployment') throw new Error('Invalid rollback action response.');
      rememberStandaloneRollback(action.action_id);
      els.emptyState.hidden = true;
      upsertActionCard(standaloneRollbackOwner(), action);
      scrollBottom();
    } catch (error) {
      showToast(error.status === 401 || error.status === 403
        ? 'Administrator access is required to create a rollback action.'
        : (error.message || 'Rollback action could not be prepared.'));
    }
  }

  function actionCardStillCurrent(card, cardState, revision) {
    return card?.isConnected
      && actionCardStates.get(card) === cardState
      && card.dataset.actionId === cardState.action.action_id
      && state.conversationRevision === revision;
  }

  async function adminActionFetch(request) {
    const options = { method: request.method, cache: 'no-store' };
    if (request.body) {
      options.headers = { 'Content-Type': 'application/json' };
      options.body = request.body;
    }
    const response = await fetch(request.path, options);
    const text = await response.text();
    let body = null;
    try { body = text ? JSON.parse(text) : null; } catch { body = { error: text }; }
    if (!response.ok) {
      const error = new Error(body?.error || 'Action request failed (' + response.status + ')');
      error.status = response.status;
      error.body = body;
      throw error;
    }
    return body;
  }

  function renderLiveTools(container, events) {
    let details = container.querySelector('.tool-box');
    if (!details) {
      details = document.createElement('details');
      details.className = 'tool-box';
      container.appendChild(details);
    }
    const completed = events.filter((e) => e.phase === 'result');
    const names = [...new Set(completed.map((e) => friendlyTool(e.name)))];
    details.innerHTML = '';
    const summary = document.createElement('summary');
    summary.textContent = completed.length
      ? `Checked ${completed.length} source${completed.length === 1 ? '' : 's'}${names.length ? ` — ${names.join(' · ')}` : ''}`
      : 'Inspecting sources…';
    const list = document.createElement('div');
    list.className = 'tool-list';
    for (const event of events.filter((e) => e.phase === 'result')) {
      const row = document.createElement('div');
      row.className = 'tool-item';
      row.innerHTML = `<div class="tool-name">${escapeHTML(event.name)}</div><div>${escapeHTML(event.summary || 'checked')}</div>`;
      list.appendChild(row);
    }
    details.append(summary, list);
  }

  function friendlyTool(name) {
    if (name?.includes('repository')) return 'Repository';
    if (name === 'get_app_context' || name === 'list_apps') return 'ReactorLab';
    if (name?.includes('runtime_logs')) return 'Runtime logs';
    if (name?.includes('deployment_logs')) return 'Deploy logs';
    return 'Source';
  }

  async function ensureChat() {
    if (state.currentChatId) return state.currentChatId;
    const chat = await api('/api/v1/chats', { method: 'POST', body: '{}' });
    state.currentChatId = chat.id;
    els.chatTitle.textContent = chat.title || 'New chat';
    await loadChats();
    return chat.id;
  }

  async function sendMessage(message) {
    message = String(message || '').trim();
    if (!message || state.sending) return;
    state.sending = true;
    updateComposerState();
    appendUser(message);
    els.input.value = '';
    resizeTextarea();
    state.liveToolEvents = [];

    let assistant = appendAssistant('');
    startActivity('Loading local model…');
    setRuntimeLoading();

    try {
      const [sessionId, chatId] = await Promise.all([ensureSession(), ensureChat()]);
      const response = await fetch('/api/v1/chat/stream', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ session_id: sessionId, chat_id: chatId, message }),
      });
      if (!response.ok || !response.body) {
        const text = await response.text();
        let err = text;
        try { err = JSON.parse(text).error || text; } catch {}
        throw new Error(err || `Request failed (${response.status})`);
      }

      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let buffer = '';
      let eventName = '';
      let answer = '';

      const consumeBlock = (block) => {
        let dataText = '';
        for (const line of block.split('\n')) {
          if (line.startsWith('event: ')) eventName = line.slice(7).trim();
          if (line.startsWith('data: ')) dataText += line.slice(6);
        }
        if (!dataText) return;
        let data;
        try { data = JSON.parse(dataText); } catch { return; }

        if (eventName === 'meta') {
          if (data.agent) startActivity('Investigating with read-only tools…');
          else startActivity(data.mode === 'fallback' ? 'Using 4B fallback…' : 'Generating locally…');
          els.runtimeLabel.textContent = data.mode === 'fallback' ? '4B · Loading' : '8B · Loading';
        }
        if (eventName === 'tool') {
          state.liveToolEvents.push(data);
          const toolName = friendlyTool(data.name);
          startActivity(data.phase === 'start' ? `Checking ${toolName}…` : 'Reasoning over evidence…');
          renderLiveTools(assistant.wrap, state.liveToolEvents);
        }
        if (eventName === 'token') {
          answer += data.content || '';
          assistant.body.innerHTML = renderMarkdown(answer);
          wireCopyButtons(assistant.body);
          startActivity('Generating answer…');
          scrollBottom();
        }
        if (eventName === 'error') throw new Error(data.error || 'MiniAI error');
        if (eventName === 'done') {
          actionControls?.consumeDoneAction(data, (suggestion) => {
            upsertActionCard(assistant.wrap, suggestion, suggestion.reason);
          });
          stopActivity();
          const tps = data.tokens_per_second;
          els.modelHint.textContent = tps ? `${data.model} · ${tps} tok/s` : `${data.model || 'Local model'} · complete`;
        }
      };

      while (true) {
        const { value, done } = await reader.read();
        buffer += decoder.decode(value || new Uint8Array(), { stream: !done });
        let idx;
        while ((idx = buffer.indexOf('\n\n')) >= 0) {
          const block = buffer.slice(0, idx);
          buffer = buffer.slice(idx + 2);
          consumeBlock(block);
        }
        if (done) break;
      }

      await loadChats();
      if (state.currentChatId === chatId) {
        const detail = await api(`/api/v1/chats/${encodeURIComponent(chatId)}`);
        if (state.currentChatId !== chatId) return;
        els.chatTitle.textContent = detail.chat?.title || 'Chat';
        const messages = detail.messages || [];
        let stored = null;
        for (let index = messages.length - 1; index >= 0; index -= 1) {
          if (messages[index]?.role === 'assistant') { stored = messages[index]; break; }
        }
        replaceLiveToolsWithStoredDetails(assistant, stored);
      }
    } catch (err) {
      stopActivity();
      assistant.body.innerHTML = `<p><strong>MiniAI couldn't complete that request.</strong></p><p>${escapeHTML(err.message)}</p>`;
      showToast(err.message);
      if (err.status === 410) {
        state.sessionId = null;
      }
    } finally {
      state.sending = false;
      updateComposerState();
      refreshStatus();
      scrollBottom();
      els.input.focus();
    }
  }

  function setRuntimeLoading() {
    els.runtimeDot.className = 'status-dot loading';
    els.runtimeLabel.textContent = 'Loading…';
    els.runtimeSub.textContent = 'Local model';
  }

  function startActivity(text) {
    if (!state.sendStarted) state.sendStarted = Date.now();
    els.activityLine.hidden = false;
    els.activityText.textContent = text;
    if (!state.elapsedTimer) {
      state.elapsedTimer = setInterval(() => {
        const seconds = Math.floor((Date.now() - state.sendStarted) / 1000);
        els.elapsed.textContent = `${seconds}s`;
      }, 1000);
    }
  }

  function stopActivity() {
    els.activityLine.hidden = true;
    if (state.elapsedTimer) clearInterval(state.elapsedTimer);
    state.elapsedTimer = null;
    state.sendStarted = 0;
    els.elapsed.textContent = '';
  }

  function updateComposerState() {
    els.send.disabled = state.sending || !els.input.value.trim();
    els.input.disabled = state.sending;
  }

  function resizeTextarea() {
    els.input.style.height = 'auto';
    els.input.style.height = `${Math.min(180, els.input.scrollHeight)}px`;
    updateComposerState();
  }

  function scrollBottom(smooth = true) {
    requestAnimationFrame(() => {
      els.conversation.scrollTo({ top: els.conversation.scrollHeight, behavior: smooth ? 'smooth' : 'auto' });
    });
  }

  function escapeHTML(value) {
    return String(value ?? '').replace(/[&<>'"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', "'": '&#39;', '"': '&quot;' }[c]));
  }

  function renderMarkdown(markdown) {
    const source = String(markdown || '').replace(/\r\n/g, '\n');
    const blocks = [];
    const tokenized = source.replace(/```([^\n]*)\n([\s\S]*?)```/g, (_, lang, code) => {
      const token = `@@CODEBLOCK_${blocks.length}@@`;
      blocks.push({ lang: lang.trim(), code: code.replace(/\n$/, '') });
      return token;
    });

    let html = escapeHTML(tokenized);
    html = html.replace(/^### (.+)$/gm, '<h3>$1</h3>')
      .replace(/^## (.+)$/gm, '<h2>$1</h2>')
      .replace(/^# (.+)$/gm, '<h1>$1</h1>')
      .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
      .replace(/`([^`\n]+)`/g, '<code>$1</code>');

    const lines = html.split('\n');
    const out = [];
    let list = null;
    const closeList = () => { if (list) { out.push(`</${list}>`); list = null; } };
    for (const raw of lines) {
      const line = raw.trimEnd();
      if (!line.trim()) { closeList(); continue; }
      if (/^@@CODEBLOCK_\d+@@$/.test(line.trim())) { closeList(); out.push(line.trim()); continue; }
      const bullet = line.match(/^\s*[-*] (.+)$/);
      const ordered = line.match(/^\s*\d+\. (.+)$/);
      if (bullet || ordered) {
        const type = ordered ? 'ol' : 'ul';
        if (list !== type) { closeList(); out.push(`<${type}>`); list = type; }
        out.push(`<li>${(bullet || ordered)[1]}</li>`);
        continue;
      }
      closeList();
      if (/^<h[1-3]>/.test(line)) out.push(line);
      else out.push(`<p>${line}</p>`);
    }
    closeList();
    html = out.join('');

    blocks.forEach((block, index) => {
      const lang = escapeHTML(block.lang || 'text');
      const label = /^(bash|sh|shell|zsh|console)$/i.test(block.lang) ? 'Copy command' : 'Copy';
      const code = escapeHTML(block.code);
      const replacement = `<div class="code-wrap"><div class="code-head"><span>${lang}</span><button class="copy-button" type="button">${label}</button></div><pre><code>${code}</code></pre></div>`;
      html = html.replace(`@@CODEBLOCK_${index}@@`, replacement);
    });
    return html || '<p></p>';
  }

  function wireCopyButtons(root) {
    root.querySelectorAll('.copy-button:not([data-wired])').forEach((button) => {
      button.dataset.wired = '1';
      button.addEventListener('click', async () => {
        const code = button.closest('.code-wrap')?.querySelector('code')?.textContent || '';
        try {
          await navigator.clipboard.writeText(code);
          const old = button.textContent;
          button.textContent = 'Copied';
          setTimeout(() => { button.textContent = old; }, 1200);
        } catch { showToast('Copy failed'); }
      });
    });
  }

  function closeMobileSidebar() { els.sidebar.classList.remove('open'); }

  els.composer.addEventListener('submit', (event) => {
    event.preventDefault();
    sendMessage(els.input.value);
  });
  els.input.addEventListener('input', resizeTextarea);
  els.input.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && !event.shiftKey) {
      event.preventDefault();
      if (!state.sending && els.input.value.trim()) sendMessage(els.input.value);
    }
  });
  els.newChat.addEventListener('click', () => newChat(true));
  els.refreshChats.addEventListener('click', loadChats);
  els.openSidebar?.addEventListener('click', () => els.sidebar.classList.add('open'));
  els.closeSidebar?.addEventListener('click', closeMobileSidebar);
  els.rollbackAction?.addEventListener('click', createStandaloneRollbackAction);
  document.querySelectorAll('[data-prompt]').forEach((button) => button.addEventListener('click', () => sendMessage(button.dataset.prompt)));

  window.addEventListener('pagehide', () => { closeSession(); });
  document.addEventListener('visibilitychange', () => { if (!document.hidden) refreshStatus(); });

  async function init() {
    resizeTextarea();
    await Promise.all([loadChats(), refreshStatus()]);
    state.statusTimer = setInterval(refreshStatus, 15000);
    if (state.chats.length) await openChat(state.chats[0].id);
    else clearConversation();
  }

  init();
})();
