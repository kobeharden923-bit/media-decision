import { api, withToken, qs, escapeHtml, formatDuration } from './api.js';
import { state, emit, on, currentSource, currentRuleSet, scopeDays, toast } from './state.js';
import { ensureRuleReadyForRun, cancelPendingReroute } from './rulesets.js';

let refreshTimer = null;
let sse = null;
let startingTask = false;

function scheduleRefresh(delay = 650) {
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(() => {
    emit('refresh-assets');
  }, delay);
}

function statusLabel(status) {
  switch (status) {
    case 'running': return '运行中';
    case 'queued': return '排队中';
    case 'paused': return '已暂停';
    case 'done': return '已完成';
    case 'failed': return '失败';
    case 'cancelled': return '已取消';
    default: return '尚未启动';
  }
}

function notifyTaskChanged() {
  emit('task-state-changed', state.task);
}

export function renderTaskUI() {
  const task = state.task;
  const bar = document.getElementById('taskBar');
  const fill = document.getElementById('taskProgressFill');
  const statusText = document.getElementById('taskStatusText');
  const btnStart = document.getElementById('startTaskBtn');
  const btnRuleStart = document.getElementById('ruleStartTaskBtn');
  const btnPause = document.getElementById('pauseTaskBtn');
  const btnResume = document.getElementById('resumeTaskBtn');
  const btnCancel = document.getElementById('cancelTaskBtn');
  const mTotal = document.getElementById('metricTotal');
  const mDone = document.getElementById('metricDone');
  const mLatency = document.getElementById('metricLatency');

  const status = task?.status || '';
  const active = ['running', 'queued', 'paused'].includes(status);
  const total = task?.total_count || 0;
  const done = task?.done_count || 0;
  const errCount = task?.error_count || 0;
  const pct = total > 0 ? Math.min(100, Math.round((done / total) * 100)) : (status === 'done' ? 100 : 0);
  if (bar) bar.classList.toggle('is-idle', !active);
  if (fill) {
    fill.style.width = `${pct}%`;
    fill.className = `progress-fill${status === 'paused' ? ' paused' : status === 'done' ? ' done' : status === 'failed' ? ' failed' : ''}`;
  }
  if (statusText) {
    if (!active) {
      if (!task) statusText.textContent = '';
      else if (status === 'done') statusText.textContent = `上次筛选完成 · ${done}/${total}`;
      else if (status === 'failed') statusText.textContent = `上次筛选失败 · ${done}/${total}`;
      else if (status === 'cancelled') statusText.textContent = `上次筛选已取消 · ${done}/${total}`;
      else statusText.textContent = '';
    } else {
      const parts = [`${statusLabel(status)}`, `${done}/${total}`];
      if (errCount > 0) parts.push(`错误 ${errCount}`);
      const effConc = task.scope?.concurrency;
      const effFrames = task.scope?.frame_count;
      if (effConc || effFrames) parts.push(`并发 ${effConc ?? '—'} · 抽帧 ${effFrames ?? '—'}`);
      if (task.last_error) parts.push(task.last_error.slice(0, 80));
      if (task.id) parts.push(`任务 ${task.id.slice(0, 8)}`);
      statusText.textContent = parts.join(' · ');
    }
  }
  const hasRule = Boolean(state.workingRule || state.activeRule);
  const startDisabled = !state.currentSourceId || !hasRule || startingTask || active;
  if (btnStart) {
    btnStart.disabled = startDisabled;
    btnStart.classList.toggle('hidden', active);
  }
  if (btnRuleStart) {
    btnRuleStart.disabled = startDisabled;
    if (!startingTask) btnRuleStart.textContent = active ? '筛选进行中…' : '开始筛选';
  }
  if (btnPause) {
    btnPause.classList.toggle('hidden', status !== 'running');
    btnPause.disabled = status !== 'running';
  }
  if (btnResume) {
    btnResume.classList.toggle('hidden', status !== 'paused');
    btnResume.disabled = status !== 'paused';
  }
  if (btnCancel) {
    btnCancel.classList.toggle('hidden', !active);
    btnCancel.disabled = !active;
  }
  if (mTotal) mTotal.textContent = String(total);
  if (mDone) mDone.textContent = String(done);
  if (mLatency) mLatency.textContent = `${Math.round(task?.avg_latency_ms || 0)}ms`;
  if (!task) {
    if (mTotal) mTotal.textContent = '0';
    if (mDone) mDone.textContent = '0';
    if (mLatency) mLatency.textContent = '0ms';
  }
}

export async function loadTasks() {
  if (!state.currentSourceId) {
    state.task = null;
    renderTaskUI();
    notifyTaskChanged();
    return;
  }
  try {
    const list = await api(`/api/v1/tasks${qs({ source_id: state.currentSourceId })}`);
    state.taskList = Array.isArray(list) ? list : [];
    const active = state.taskList.find((t) => ['running', 'queued', 'paused'].includes(t.status));
    const current = state.task && state.task.source_id === state.currentSourceId
      ? state.taskList.find((t) => t.id === state.task.id)
      : null;
    state.task = current || active || state.taskList[0] || null;
    renderTaskUI();
    notifyTaskChanged();
  } catch (err) {
    console.error('loadTasks failed', err);
  }
}

function hasActiveTask() {
  const active = (s) => Boolean(s && ['running', 'queued', 'paused'].includes(s.status));
  if (state.task && (!state.task.source_id || state.task.source_id === state.currentSourceId) && active(state.task)) return true;
  return (state.taskList || []).some((t) => t && t.source_id === state.currentSourceId && active(t));
}

async function runTaskStart({ assetIDs = null, overrides = null } = {}) {
  if (startingTask) return false;
  const src = currentSource();
  if (!src) {
    toast('请先选择或创建一个媒体源', 'warn');
    return false;
  }
  const ids = assetIDs
    ? [...new Set(assetIDs.map((x) => Number(x)).filter((x) => Number.isInteger(x) && x > 0))]
    : null;
  if (assetIDs && (!ids || !ids.length)) {
    toast('请先选择要重筛的素材', 'warn');
    return false;
  }
  if (hasActiveTask()) {
    toast('当前已有运行中 / 排队中 / 已暂停的筛选任务，请先等待或取消', 'warn');
    return false;
  }
  startingTask = true;
  renderTaskUI();
  const ruleStartBtn = document.getElementById('ruleStartTaskBtn');
  let statusToastShown = false;
  const onRuleStatus = (msg) => {
    if (!msg) return;
    if (ruleStartBtn) ruleStartBtn.textContent = msg.includes('生成') ? '正在理解需求…' : '正在应用规则…';
    if (!statusToastShown) {
      statusToastShown = true;
      toast(msg, 'info');
    }
  };
  try {
    cancelPendingReroute();
    const hadPendingRuleEdits = Boolean(
      state.workingDirty || state.thresholdDirty || state.briefDirtyForAutoGen || !state.activeRule?.signature,
    );
    const ready = await ensureRuleReadyForRun({ applyToServer: true, onStatus: onRuleStatus });
    if (!ready) return false;
    const needApply = hadPendingRuleEdits;
    const rs = currentRuleSet();
    if (!rs || !rs.id || !rs.signature) {
      toast('当前筛选规则尚未生效，请先应用当前检测项', 'warn');
      return false;
    }
    const cfg = state.settings || {};
    const scope = ids
      ? {
        asset_ids: ids,
        force: true,
        sort: state.gallery.sort || undefined,
        concurrency: cfg.concurrency || undefined,
        frame_count: cfg.frame_count || undefined,
        max_width: cfg.max_width || undefined,
      }
      : {
        since_days: scopeDays() || undefined,
        folder: state.scope.folder || undefined,
        media_type: state.scope.mediaType || undefined,
        vision_filter: state.scope.visionFilter || undefined,
        force: !state.scope.unprocessedOnly,
        sort: state.gallery.sort || undefined,
        concurrency: cfg.concurrency || undefined,
        frame_count: cfg.frame_count || undefined,
        max_width: cfg.max_width || undefined,
      };
    if (overrides && typeof overrides === 'object') {
      for (const [key, value] of Object.entries(overrides)) {
        if (value !== undefined && value !== null && value !== '') scope[key] = value;
      }
    }
    const task = await api('/api/v1/tasks', {
      method: 'POST',
      body: {
        source_id: src.id,
        rule_set_id: rs.id,
        rule_signature: rs.signature,
        scope,
      },
    });
    state.task = task;
    notifyTaskChanged();
    emit('task-screening-started', {
      sourceId: src.id,
      force: Boolean(scope.force),
      assetIds: Array.isArray(scope.asset_ids) ? scope.asset_ids : null,
    });
    if (ids) {
      toast(needApply ? `已应用最新检测项并启动重筛（${ids.length} 项）` : `已启动重筛（${ids.length} 项）`, 'success');
    } else {
      toast(needApply ? '已应用最新检测项并启动筛选' : '筛选任务已启动', 'success');
    }
    return true;
  } catch (err) {
    toast(`启动筛选失败: ${err.message}`, 'error');
    return false;
  } finally {
    startingTask = false;
    if (ruleStartBtn) ruleStartBtn.textContent = '开始筛选';
    renderTaskUI();
  }
}

async function startTask() {
  return runTaskStart({});
}

export async function startTaskForAssets(ids, overrides = null) {
  return runTaskStart({ assetIDs: Array.isArray(ids) ? ids : [], overrides });
}

async function taskAction(action) {
  if (!state.task?.id) return;
  const labels = { pause: '暂停', resume: '继续', cancel: '取消' };
  try {
    const task = await api(`/api/v1/tasks/${encodeURIComponent(state.task.id)}/${action}`, { method: 'POST' });
    state.task = task;
    const idx = (state.taskList || []).findIndex((t) => t && t.id === task.id);
    if (idx >= 0) state.taskList[idx] = task;
    renderTaskUI();
    notifyTaskChanged();
    toast(`已${labels[action]}任务`, 'success');
    if (action === 'cancel' || action === 'resume') scheduleRefresh(300);
    if (action === 'resume') loadTasks();
  } catch (err) {
    toast(`${labels[action]}任务失败: ${err.message}`, 'error');
  }
}

function ssePayload(evt) {
  let data = evt?.data;
  if (typeof data === 'string') {
    try { data = JSON.parse(data); } catch { data = null; }
  }
  return data && typeof data === 'object' ? data : {};
}

function onTaskEvent(evt) {
  const task = evt?.task;
  if (!task) return;
  const prevId = state.task?.id || '';
  const prevStatus = state.task?.status || '';
  const listIdx = (state.taskList || []).findIndex((t) => t && t.id === task.id);
  if (listIdx >= 0) state.taskList[listIdx] = task;
  let assigned = false;
  if (state.task && state.task.id === task.id) {
    state.task = task;
    renderTaskUI();
    assigned = true;
  } else if (task.source_id === state.currentSourceId && ['running', 'queued', 'paused'].includes(task.status)) {
    state.task = task;
    renderTaskUI();
    assigned = true;
  } else if (!state.task && task.source_id === state.currentSourceId) {
    state.task = task;
    renderTaskUI();
    assigned = true;
  }
  if (assigned && (state.task?.id !== prevId || state.task?.status !== prevStatus)) {
    notifyTaskChanged();
  }
  if (evt.type === 'task.status') {
    if (['queued', 'running', 'paused', 'done', 'cancelled', 'failed'].includes(task.status)) {
      emit('task-status-changed', task);
    }
    if (task.status === 'done' || task.status === 'cancelled' || task.status === 'failed' || task.status === 'paused') {
      scheduleRefresh(150);
    }
  }
}

export function connectSSE() {
  if (sse) {
    try { sse.close(); } catch { /* ignore */ }
    sse = null;
  }
  const url = withToken('/api/v1/events');
  try {
    sse = new EventSource(url);
  } catch (err) {
    state.sseStatus = 'error';
    return;
  }
  state.sseStatus = 'connecting';
  sse.addEventListener('connected', () => {
    state.sseStatus = 'connected';
    document.body.dataset.sse = 'connected';
  });
  sse.addEventListener('heartbeat', () => { state.sseStatus = 'connected'; });
  sse.addEventListener('task.status', (e) => {
    try { onTaskEvent(JSON.parse(e.data)); } catch { /* ignore */ }
  });
  sse.addEventListener('task.progress', (e) => {
    try {
      const evt = JSON.parse(e.data);
      onTaskEvent(evt);
    } catch { /* ignore */ }
  });
  sse.addEventListener('decision.updated', (e) => {
    try {
      const evt = JSON.parse(e.data);
      if (evt.source_id && evt.source_id !== state.currentSourceId) return;
      emit('sse-decision', evt);
    } catch { /* ignore */ }
  });
  sse.addEventListener('asset.evaluating', (e) => {
    try {
      const evt = JSON.parse(e.data);
      if (evt.source_id && evt.source_id !== state.currentSourceId) return;
      emit('sse-evaluating', {
        source_id: evt.source_id,
        task_id: evt.task_id,
        asset_id: evt.asset_id,
      });
    } catch { /* ignore */ }
  });
  sse.addEventListener('source.scanned', (e) => {
    try {
      const evt = JSON.parse(e.data);
      if (!evt.source_id || evt.source_id === state.currentSourceId) {
        emit('folders-changed');
        scheduleRefresh(300);
      }
    } catch { /* ignore */ }
  });
  sse.addEventListener('ruleset.rerouted', () => {
    scheduleRefresh(200);
  });
  sse.addEventListener('decisions.batch_updated', (e) => {
    try {
      const evt = JSON.parse(e.data);
      const payload = ssePayload(evt);
      if (!payload.source_id && evt?.source_id) payload.source_id = evt.source_id;
      emit('decisions-batch-updated', payload);
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('active_rule.updated', (e) => {
    try {
      emit('active-rule-updated', ssePayload(JSON.parse(e.data)));
    } catch {
      emit('active-rule-updated', {});
    }
  });
  sse.addEventListener('sources.changed', (e) => {
    try {
      emit('sources-changed', JSON.parse(e.data));
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('mobile.syncing', (e) => {
    try {
      const evt = JSON.parse(e.data);
      const payload = ssePayload(evt);
      const sourceId = evt?.source_id || payload.source_id;
      if (!sourceId || sourceId !== state.currentSourceId) return;
      state.mobileSyncing = {
        sourceId,
        upserted: Number(payload.upserted ?? evt.upserted ?? 0),
        uploadedFrames: Number(payload.uploaded_frames ?? payload.uploadedFrames ?? evt.uploaded_frames ?? 0),
      };
      emit('render-sources');
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('mobile.synced', (e) => {
    try {
      const evt = JSON.parse(e.data);
      const payload = ssePayload(evt);
      const sourceId = evt?.source_id || payload.source_id;
      if (state.mobileSyncing?.sourceId === sourceId) {
        state.mobileSyncing = null;
        emit('render-sources');
      }
      if (!sourceId || sourceId !== state.currentSourceId) return;
      const upserted = Number(payload.upserted ?? evt.upserted ?? 0);
      const uploaded = Number(payload.uploaded_frames ?? payload.uploadedFrames ?? evt.uploaded_frames ?? 0);
      emit('folders-changed');
      scheduleRefresh(150);
      toast(`手机同步完成（更新 ${upserted} 项，上传 ${uploaded} 帧），已刷新列表`, 'success');
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('mobile.ack', () => {
    scheduleRefresh(200);
    emit('cleanup-refresh');
  });
  sse.addEventListener('delete_intents.changed', () => {
    emit('cleanup-refresh');
  });
  sse.addEventListener('vision.indexing', (e) => {
    try {
      emit('vision-status', ssePayload(JSON.parse(e.data)));
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('embed.indexing', (e) => {
    try {
      emit('embed-status', ssePayload(JSON.parse(e.data)));
    } catch { /* ignore malformed event */ }
  });
  sse.addEventListener('mobile.presence', (e) => {
    try {
      const evt = JSON.parse(e.data);
      const payload = ssePayload(evt);
      const sourceId = evt?.source_id || payload.source_id;
      const online = Boolean(payload.online ?? evt?.online);
      const src = state.sources.find((s) => s.id === sourceId);
      if (src) src.online = online;
      emit('mobile-presence-changed', { source_id: sourceId, online });
    } catch { /* ignore malformed event */ }
  });
  sse.onerror = () => {
    state.sseStatus = 'reconnecting';
    document.body.dataset.sse = 'reconnecting';
  };
}

export function initTasks() {
  document.getElementById('startTaskBtn')?.addEventListener('click', startTask);
  document.getElementById('ruleStartTaskBtn')?.addEventListener('click', startTask);
  document.getElementById('pauseTaskBtn')?.addEventListener('click', () => taskAction('pause'));
  document.getElementById('resumeTaskBtn')?.addEventListener('click', () => taskAction('resume'));
  document.getElementById('cancelTaskBtn')?.addEventListener('click', () => taskAction('cancel'));
  on('render-task', renderTaskUI);
  on('source-changed', () => {
    state.task = null;
    state.taskList = [];
    renderTaskUI();
    notifyTaskChanged();
    loadTasks();
  });
  on('ruleset-changed', renderTaskUI);
  connectSSE();
}
