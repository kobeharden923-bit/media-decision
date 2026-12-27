import { api, escapeHtml } from './api.js';
import { state, emit, on, persistenceSet, currentSource, toast, confirmAction } from './state.js';

let visionStatusSeq = 0;
let visionState = null;
let visionSourceId = '';
let visionWasRunning = false;
let embedStatusSeq = 0;
let embedSourceId = '';
let embedWasRunning = false;
let scopeFormOpen = false;

function emptyEmbedStatus() {
  return {
    available: false, running: false, indexed: 0, total: 0,
    model_id: '', device: '', dim: 0, last_error: '',
  };
}

function normalizeEmbedStatus(raw) {
  const st = raw && typeof raw === 'object' ? raw : {};
  return {
    available: Boolean(st.available),
    running: Boolean(st.running),
    indexed: Number(st.indexed || 0),
    total: Number(st.total || 0),
    model_id: st.model_id || '',
    device: st.device || '',
    dim: Number(st.dim || 0),
    last_error: st.last_error || st.lastError || '',
  };
}

async function loadFolders() {
  const src = currentSource();
  if (!src) {
    state.folders = [];
    renderFolders();
    return;
  }
  try {
    const folders = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/folders`);
    state.folders = Array.isArray(folders) ? folders : [];
  } catch (err) {
    state.folders = [];
  }
  renderFolders();
}

function renderFolders() {
  const sel = document.getElementById('scopeFolder');
  if (!sel) return;
  const cur = state.scope.folder;
  const opts = ['<option value="">全部文件夹</option>'];
  for (const f of state.folders) {
    const label = f === '' ? '（根目录）' : f;
    opts.push(`<option value="${escapeHtml(f)}"${f === cur ? ' selected' : ''}>${escapeHtml(label)}</option>`);
  }
  if (cur && !state.folders.includes(cur)) {
    opts.push(`<option value="${escapeHtml(cur)}" selected>${escapeHtml(cur)}</option>`);
  }
  sel.innerHTML = opts.join('');
}

export function renderSources() {
  const list = document.getElementById('sourceList');
  if (!list) return;
  if (!state.sources.length) {
    list.innerHTML = '<div class="empty-state">还没有媒体源<br><small>请先新增一个本地目录或连接手机</small></div>';
  } else {
    list.innerHTML = state.sources.map((s) => {
      const active = s.id === state.currentSourceId ? ' active' : '';
      const kind = String(s.kind || 'local');
      const badgeCls = kind === 'mobile' ? 'badge-mobile' : kind === 'nas_agent' ? 'badge-nas' : 'badge-local';
      const kindLabel = kind === 'mobile' ? 'MOBILE' : kind === 'nas_agent' ? 'NAS' : 'LOCAL';
      const model = String(s.device_info?.model || '').trim();
      const sub = kind === 'mobile'
        ? (model && model !== s.name ? model : String(s.id || '').slice(0, 8))
        : (s.root_path || s.device_info?.name || s.id);
      const presence = kind === 'mobile'
        ? `<span class="badge ${s.online ? 'badge-kept' : 'badge-muted'}">${s.online ? '在线' : '离线'}</span>`
        : '';
      return `<button class="source-item${active}" data-source-id="${escapeHtml(s.id)}" type="button">
        <span class="source-name">${escapeHtml(s.name)}<small>${escapeHtml(sub)}</small></span>
        <span class="source-badges">${presence}<span class="badge ${badgeCls}">${kindLabel}</span></span>
      </button>`;
    }).join('');
  }
  const src = currentSource();
  const line = document.getElementById('sourceBadgeLine');
  if (line) {
    if (src && state.mobileSyncing && state.mobileSyncing.sourceId === src.id) {
      const up = Number(state.mobileSyncing.upserted || 0);
      const frames = Number(state.mobileSyncing.uploadedFrames || 0);
      line.textContent = `${src.name} · 手机同步中（已接收 ${up} 项 / ${frames} 帧）…`;
    } else {
      line.textContent = src ? `${src.name} · ${src.kind === 'mobile' ? '手机同步源' : src.kind === 'nas_agent' ? 'NAS 代理' : '本地目录'}` : '本地素材决策工作台';
    }
  }
  const actions = document.getElementById('sourceManageActions');
  if (actions) {
    if (!src) {
      actions.innerHTML = '';
    } else if (src.kind === 'local') {
      actions.innerHTML = `
        <button class="btn btn-mini" data-source-action="rescan" type="button">重新扫描</button>
        <button class="btn btn-mini danger-text" data-source-action="delete" type="button">删除源</button>`;
    } else {
      actions.innerHTML = `<button class="btn btn-mini danger-text" data-source-action="delete" type="button">删除源</button>`;
    }
  }
  renderScopeControls();
}

function renderEngineStatusButton() {
  const src = currentSource();
  const vision = src && visionSourceId === src.id ? visionState : null;
  const embed = state.embedStatus || emptyEmbedStatus();
  const visionAvail = Boolean(vision?.available);
  const embedAvail = Boolean(embed?.available);
  const anyRunning = Boolean(vision?.running || embed?.running);
  const dot = document.getElementById('engineStatusDot');
  const label = document.getElementById('engineStatusLabel');
  const btn = document.getElementById('engineStatusBtn');
  if (dot) {
    dot.className = `engine-dot${anyRunning ? ' running' : (visionAvail || embedAvail ? ' ready' : '')}`;
  }
  if (label) label.textContent = anyRunning ? '索引中' : '引擎';
  if (btn) btn.title = anyRunning ? '本机引擎正在后台索引' : '查看本机引擎状态';
  const empty = document.getElementById('enginePopoverEmpty');
  if (empty) empty.classList.toggle('hidden', visionAvail || embedAvail);
}

function setEnginePopoverOpen(open) {
  const pop = document.getElementById('engineStatusPopover');
  const btn = document.getElementById('engineStatusBtn');
  if (!pop) return;
  pop.classList.toggle('hidden', !open);
  if (btn) btn.setAttribute('aria-expanded', String(open));
}

function renderVisionStatus(st) {
  const bar = document.getElementById('visionStatusBar');
  if (!bar) return;
  const src = currentSource();
  if (!src) {
    bar.classList.add('hidden');
    renderEngineStatusButton();
    return;
  }
  bar.classList.remove('hidden');
  const dot = document.getElementById('visionStatusDot');
  const text = document.getElementById('visionStatusText');
  const btn = document.getElementById('visionReindexBtn');
  if (!st || !st.available) {
    if (dot) dot.className = 'vision-status-dot unavailable';
    if (text) text.textContent = '本机 Vision 暂不可用（仅 macOS 且已构建 bin/vision-helper 时启用）';
    if (btn) btn.classList.add('hidden');
    renderEngineStatusButton();
    return;
  }
  const indexed = Number(st.indexed || 0);
  const total = Number(st.total || 0);
  const people = Number(st.with_people ?? st.withPeople ?? 0);
  const withText = Number(st.with_text ?? st.withText ?? 0);
  const running = Boolean(st.running);
  if (dot) dot.className = `vision-status-dot ${running ? 'running' : 'ready'}`;
  let msg = running ? `正在后台索引 ${indexed}/${total}` : `已索引 ${indexed}/${total}`;
  msg += ` · 含人物 ${people} · 含文字 ${withText}`;
  const err = st.last_error || st.lastError || '';
  if (err) msg += ` · 最近错误：${err}`;
  if (text) {
    text.textContent = msg;
    text.title = err || msg;
  }
  if (btn) {
    btn.classList.remove('hidden');
    btn.disabled = running;
    btn.textContent = running ? '索引中…' : '重建索引';
  }
  renderEngineStatusButton();
}

async function loadVisionStatus() {
  const src = currentSource();
  const seq = ++visionStatusSeq;
  if (!src) {
    visionState = null;
    visionSourceId = '';
    visionWasRunning = false;
    renderVisionStatus(null);
    return;
  }
  if (visionSourceId !== src.id) visionWasRunning = false;
  visionSourceId = src.id;
  renderVisionStatus(visionState && visionSourceId === src.id ? visionState : { available: true, running: false, indexed: 0, total: 0 });
  try {
    const st = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/vision/status`);
    if (seq !== visionStatusSeq || state.currentSourceId !== src.id) return;
    visionState = st || null;
    visionWasRunning = Boolean(visionState?.running);
    renderVisionStatus(visionState);
  } catch (err) {
    if (seq !== visionStatusSeq || state.currentSourceId !== src.id) return;
    visionState = null;
    const text = document.getElementById('visionStatusText');
    if (text) text.textContent = `Vision 索引状态获取失败：${err?.message || err}`;
  }
}

async function reindexVision() {
  const src = currentSource();
  if (!src) return;
  const btn = document.getElementById('visionReindexBtn');
  if (btn) btn.disabled = true;
  try {
    const st = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/vision/reindex`, { method: 'POST' });
    visionState = st || null;
    visionSourceId = src.id;
    visionWasRunning = Boolean(visionState?.running);
    renderVisionStatus(visionState);
    toast('已开始重建本机 Apple Vision 索引', 'success');
  } catch (err) {
    toast(`重建 Vision 索引失败: ${err.message}`, 'error');
    loadVisionStatus();
  }
}

function renderEmbedStatus() {
  const bar = document.getElementById('embedStatusBar');
  if (!bar) return;
  const src = currentSource();
  const st = state.embedStatus || emptyEmbedStatus();
  if (!src || !st.available) {
    bar.classList.add('hidden');
    renderEngineStatusButton();
    return;
  }
  bar.classList.remove('hidden');
  const dot = document.getElementById('embedStatusDot');
  const text = document.getElementById('embedStatusText');
  const btn = document.getElementById('embedReindexBtn');
  const running = Boolean(st.running);
  if (dot) dot.className = `vision-status-dot ${running ? 'running' : 'ready'}`;
  const indexed = Number(st.indexed || 0);
  const total = Number(st.total || 0);
  let msg = `SigLIP 2 图文向量 · ${running ? '正在索引' : '已索引'} ${indexed}/${total}`;
  if (st.device) msg += ` (${st.device})`;
  if (st.last_error) msg += ` · 最近错误：${st.last_error}`;
  if (text) {
    text.textContent = msg;
    text.title = st.last_error || msg;
  }
  if (btn) {
    btn.disabled = running;
    btn.textContent = running ? '索引中…' : '重建索引';
  }
  renderEngineStatusButton();
}

function publishEmbedStatus(next) {
  state.embedStatus = normalizeEmbedStatus(next);
  renderEmbedStatus();
  emit('embed-status-changed', state.embedStatus);
}

async function loadEmbedStatus() {
  const src = currentSource();
  const seq = ++embedStatusSeq;
  if (!src) {
    embedSourceId = '';
    embedWasRunning = false;
    publishEmbedStatus(emptyEmbedStatus());
    return;
  }
  if (embedSourceId !== src.id) embedWasRunning = false;
  embedSourceId = src.id;
  try {
    const st = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/embed/status`);
    if (seq !== embedStatusSeq || state.currentSourceId !== src.id) return;
    embedWasRunning = Boolean(st?.running);
    publishEmbedStatus(st);
  } catch (err) {
    if (seq !== embedStatusSeq || state.currentSourceId !== src.id) return;
    const fallback = emptyEmbedStatus();
    fallback.last_error = err?.message || String(err);
    publishEmbedStatus(fallback);
  }
}

async function reindexEmbed() {
  const src = currentSource();
  if (!src) return;
  const btn = document.getElementById('embedReindexBtn');
  if (btn) btn.disabled = true;
  try {
    const st = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/embed/reindex`, { method: 'POST' });
    embedSourceId = src.id;
    embedWasRunning = Boolean(st?.running);
    publishEmbedStatus(st);
    toast('已开始重建本地 SigLIP 2 图文向量索引', 'success');
  } catch (err) {
    toast(`重建 Embedding 索引失败: ${err.message}`, 'error');
    loadEmbedStatus();
  }
}

function scopeTimeLabel() {
  if (state.scope.sinceDays === 'custom') {
    const n = parseInt(state.scope.customDays, 10);
    return Number.isFinite(n) && n > 0 ? `最近 ${n} 天` : '自定义天数';
  }
  const n = parseInt(state.scope.sinceDays, 10) || 0;
  return n > 0 ? `最近 ${n} 天` : '全部时间';
}

function renderScopeSummary() {
  const text = document.getElementById('scopeSummaryText');
  const pills = document.getElementById('scopeSummaryPills');
  if (!text || !pills) return;
  const mediaLabels = { image: '图片', video: '视频' };
  const visionLabels = {
    has_people: '含人物 / 人脸',
    multi_people: '多人合照',
    no_people: '不含人物',
    has_text: '含文字（OCR）',
  };
  const timeLabel = scopeTimeLabel();
  const mediaLabel = mediaLabels[state.scope.mediaType] || '全部类型';
  const unprocessedLabel = state.scope.unprocessedOnly ? '仅未评估' : '包含已评估';
  const parts = [`范围：${timeLabel}`];
  if (state.scope.folder) parts.push(`文件夹：${state.scope.folder}`);
  parts.push(mediaLabel);
  if (state.scope.visionFilter && visionLabels[state.scope.visionFilter]) {
    parts.push(visionLabels[state.scope.visionFilter]);
  }
  parts.push(unprocessedLabel);
  text.textContent = parts.join(' · ');

  const pillDefs = [];
  if (String(state.scope.sinceDays) !== '0') pillDefs.push(['time', timeLabel]);
  if (state.scope.folder) pillDefs.push(['folder', `文件夹：${state.scope.folder}`]);
  if (state.scope.mediaType) pillDefs.push(['media', mediaLabel]);
  if (state.scope.visionFilter) pillDefs.push(['vision', visionLabels[state.scope.visionFilter] || state.scope.visionFilter]);
  if (!state.scope.unprocessedOnly) pillDefs.push(['unprocessed', '包含已评估']);
  pills.innerHTML = pillDefs.map(([key, label]) =>
    `<button class="scope-pill" type="button" data-clear-scope="${escapeHtml(key)}" title="点击清除此筛选条件">${escapeHtml(label)} <span aria-hidden="true">×</span></button>`).join('');
  const form = document.getElementById('scopeForm');
  const toggle = document.getElementById('scopeSummaryToggle');
  if (form) form.classList.toggle('hidden', !scopeFormOpen);
  if (toggle) toggle.setAttribute('aria-expanded', String(scopeFormOpen));
  const toggleLabel = document.querySelector('.scope-toggle-label');
  if (toggleLabel) toggleLabel.textContent = scopeFormOpen ? '收起 ▴' : '调整 ▾';
}

function renderScopeControls() {
  const since = document.getElementById('scopeSinceDays');
  const custom = document.getElementById('scopeCustomDays');
  if (since) since.value = state.scope.sinceDays;
  if (custom) {
    custom.classList.toggle('hidden', state.scope.sinceDays !== 'custom');
    custom.value = state.scope.customDays;
  }
  const folder = document.getElementById('scopeFolder');
  if (folder) folder.value = state.scope.folder;
  const media = document.getElementById('scopeMediaType');
  if (media) media.value = state.scope.mediaType;
  const visionFilter = document.getElementById('scopeVisionFilter');
  if (visionFilter) visionFilter.value = state.scope.visionFilter;
  const unprocessed = document.getElementById('scopeUnprocessed');
  if (unprocessed) unprocessed.checked = state.scope.unprocessedOnly;
  renderFolders();
  renderScopeSummary();
}

export async function selectSource(id, notify = true) {
  if (!id) return;
  persistenceSet('source', id);
  state.selected.clear();
  state.currentAssetId = null;
  state.currentAsset = null;
  state.gallery.page = 1;
  state.cleanup.pendingLoaded = false;
  state.cleanup.queueLoaded = false;
  state.cleanup.duplicates = null;
  await loadFolders();
  renderSources();
  if (notify) emit('source-changed');
}

export async function loadSources(notify = true) {
  const list = await api('/api/v1/sources');
  state.sources = Array.isArray(list) ? list : [];
  if (!state.sources.some((s) => s.id === state.currentSourceId)) {
    state.currentSourceId = state.sources[0]?.id || '';
    persistenceSet('source', state.currentSourceId);
  }
  emit('sources-loaded');
  renderSources();
  if (state.currentSourceId) await loadFolders();
  if (notify) emit('source-changed');
}

async function createSource() {
  const path = document.getElementById('newSourcePath').value.trim();
  const name = document.getElementById('newSourceName').value.trim() || path.split(/[\\/]/).filter(Boolean).pop() || '本地媒体源';
  const excludeRaw = document.getElementById('newSourceExclude').value.trim();
  if (!path) return toast('请填写本地目录路径', 'warn');
  const excludeDirs = excludeRaw ? excludeRaw.split(/[,，\n]+/).map((x) => x.trim().replace(/^\/+|\/+$/g, '')).filter(Boolean) : [];
  try {
    const src = await api('/api/v1/sources', {
      method: 'POST',
      body: { name, kind: 'local', root_path: path, exclude_dirs: excludeDirs },
    });
    toast(`已创建媒体源「${src.name}」，正在扫描…`, 'success');
    try {
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/scan`, { method: 'POST' });
      toast(`扫描完成：${res.scanned ?? 0} 个媒体文件`, 'success');
    } catch (err) {
      toast(`扫描失败: ${err.message}`, 'error');
    }
    document.getElementById('newSourcePath').value = '';
    document.getElementById('newSourceName').value = '';
    document.getElementById('newSourceExclude').value = '';
    document.getElementById('addSourceBox').open = false;
    await loadSources(false);
    await selectSource(src.id);
  } catch (err) {
    toast(`创建失败: ${err.message}`, 'error');
  }
}

async function rescanCurrent() {
  const src = currentSource();
  if (!src) return;
  try {
    toast('正在扫描目录…');
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/scan`, { method: 'POST' });
    toast(`扫描完成：${res.scanned ?? 0} 个媒体文件`, 'success');
    await loadFolders();
    emit('source-changed');
  } catch (err) {
    toast(`扫描失败: ${err.message}`, 'error');
  }
}

function clearFrontendStateForDeletedSource() {
  emit('preview-close');
  state.task = null;
  state.taskList = [];
  state.selected.clear();
  state.lastSelectedAssetId = null;
  state.batchMode = false;
  state.currentAssetId = null;
  state.currentAsset = null;
  state.inspectorFrames = [];
  state.inspectorPreviewIndex = 0;
  const g = state.gallery;
  g.items = [];
  g.total = 0;
  g.page = 0;
  g.hasMore = false;
  g.loading = false;
  g.loadingMore = false;
  g.error = '';
  g.statusTab = 'all';
  g.q = '';
  g.counts = { all: 0, kept: 0, review: 0, filtered: 0, pending: 0, error: 0 };
  g.semanticMode = false;
  g.semanticActive = false;
  g.semanticQuery = '';
  g.semanticLoading = false;
  g.semanticError = '';
  g.semanticTotal = 0;
  g.semanticIndexed = 0;
  const input = document.getElementById('gallerySearch');
  if (input) input.value = '';
  emit('render-task');
  emit('task-status-changed', { status: 'cancelled' });
}

async function deleteCurrent() {
  const src = currentSource();
  if (!src) return;
  const ok = await confirmAction(
    '删除媒体源',
    `确定删除「${src.name}」吗？\n仅删除 Hub 上的索引、决策、任务记录与预览缓存，不会删除手机或磁盘上的原图文件，也不会删除磁盘上的本地源目录。`,
    '删除源',
  );
  if (!ok) return;
  try {
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}`, { method: 'DELETE' });
    const removed = Number(res?.removed_previews || 0);
    toast(removed > 0 ? `媒体源已删除，同时清理 ${removed} 个预览缓存` : '媒体源已删除', 'success');
    clearFrontendStateForDeletedSource();
    await loadSources(true);
  } catch (err) {
    toast(`删除失败: ${err.message}`, 'error');
  }
}

async function refreshSourcesSilently() {
  let list;
  try {
    list = await api('/api/v1/sources');
  } catch (err) {
    return;
  }
  const next = Array.isArray(list) ? list : [];
  const prevId = state.currentSourceId;
  const stillExists = !!prevId && next.some((s) => s.id === prevId);
  state.sources = next;
  emit('sources-loaded');
  if (stillExists) {
    // Keep the selected source and do not emit source-changed / reload gallery.
    renderSources();
    return;
  }
  // Either there was no selected source (first mobile source arrived) or the
  // selected source was deleted: switch selection and load the new context.
  const nextId = next[0]?.id || '';
  if (!prevId && !nextId) {
    renderSources();
    return;
  }
  if (prevId) clearFrontendStateForDeletedSource();
  state.currentSourceId = nextId;
  persistenceSet('source', nextId);
  renderSources();
  if (nextId) await loadFolders();
  emit('source-changed');
}

function bindScopeInput(id, handler, eventName = 'change') {
  const el = document.getElementById(id);
  if (!el) return;
  el.addEventListener(eventName, handler);
}

export function initSources() {
  document.getElementById('refreshSourcesBtn')?.addEventListener('click', () => loadSources(true).catch((e) => toast(e.message, 'error')));
  document.getElementById('createSourceBtn')?.addEventListener('click', createSource);
  document.getElementById('scopeSummaryToggle')?.addEventListener('click', () => {
    scopeFormOpen = !scopeFormOpen;
    renderScopeSummary();
  });
  document.getElementById('scopeSummaryPills')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-clear-scope]');
    if (!btn) return;
    const key = btn.dataset.clearScope;
    if (key === 'time') { state.scope.sinceDays = '0'; state.scope.customDays = ''; }
    else if (key === 'folder') state.scope.folder = '';
    else if (key === 'media') state.scope.mediaType = '';
    else if (key === 'vision') state.scope.visionFilter = '';
    else if (key === 'unprocessed') state.scope.unprocessedOnly = true;
    renderScopeControls();
    state.gallery.page = 1;
    emit('scope-changed');
  });
  document.getElementById('engineStatusBtn')?.addEventListener('click', (e) => {
    e.stopPropagation();
    const pop = document.getElementById('engineStatusPopover');
    if (!pop) return;
    setEnginePopoverOpen(pop.classList.contains('hidden'));
  });
  document.addEventListener('click', (e) => {
    const pop = document.getElementById('engineStatusPopover');
    if (!pop || pop.classList.contains('hidden')) return;
    if (e.target.closest('.engine-status-wrap')) return;
    setEnginePopoverOpen(false);
  });
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    const pop = document.getElementById('engineStatusPopover');
    if (pop && !pop.classList.contains('hidden')) setEnginePopoverOpen(false);
  });

  document.getElementById('sourceList')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-source-id]');
    if (btn) selectSource(btn.dataset.sourceId).catch((err) => toast(err.message, 'error'));
  });
  document.getElementById('sourceManageActions')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-source-action]');
    if (!btn) return;
    if (btn.dataset.sourceAction === 'rescan') rescanCurrent();
    if (btn.dataset.sourceAction === 'delete') deleteCurrent();
  });

  bindScopeInput('scopeSinceDays', (e) => {
    state.scope.sinceDays = e.target.value;
    renderScopeControls();
    state.gallery.page = 1;
    emit('scope-changed');
  });
  bindScopeInput('scopeCustomDays', (e) => {
    state.scope.customDays = e.target.value;
    state.gallery.page = 1;
    emit('scope-changed');
  }, 'input');
  bindScopeInput('scopeFolder', (e) => {
    state.scope.folder = e.target.value;
    state.gallery.page = 1;
    emit('scope-changed');
  });
  bindScopeInput('scopeMediaType', (e) => {
    state.scope.mediaType = e.target.value;
    state.gallery.page = 1;
    emit('scope-changed');
  });
  bindScopeInput('scopeVisionFilter', (e) => {
    state.scope.visionFilter = e.target.value;
    state.gallery.page = 1;
    emit('scope-changed');
  });
  bindScopeInput('scopeUnprocessed', (e) => {
    state.scope.unprocessedOnly = e.target.checked;
    emit('scope-changed');
  });

  on('render-sources', renderSources);
  on('mobile-presence-changed', renderSources);
  on('sources-changed', () => {
    refreshSourcesSilently().catch(() => {});
  });
  on('folders-changed', loadFolders);
  on('scope-changed', () => {
    renderScopeControls();
  });
  on('sources-loaded', () => {
    if (state.currentSourceId !== visionSourceId) visionState = null;
    loadVisionStatus();
    if (state.currentSourceId !== embedSourceId) {
      state.embedStatus = emptyEmbedStatus();
      renderEmbedStatus();
    }
    loadEmbedStatus();
  });
  on('source-changed', () => {
    visionState = null;
    visionWasRunning = false;
    loadVisionStatus();
    embedWasRunning = false;
    publishEmbedStatus(emptyEmbedStatus());
    loadEmbedStatus();
  });
  on('vision-status', (payload) => {
    if (!payload) return;
    const sourceId = payload.source_id || payload.sourceId || state.currentSourceId;
    if (!sourceId || sourceId !== state.currentSourceId) return;
    visionSourceId = sourceId;
    visionState = payload;
    const running = Boolean(payload.running);
    renderVisionStatus(visionState);
    if (visionWasRunning && !running) {
      emit('refresh-assets');
      if (state.scope.visionFilter) emit('folders-changed');
    }
    visionWasRunning = running;
  });
  on('embed-status', (payload) => {
    if (!payload) return;
    const sourceId = payload.source_id || payload.sourceId || state.currentSourceId;
    if (!sourceId || sourceId !== state.currentSourceId) return;
    embedSourceId = sourceId;
    embedWasRunning = Boolean(state.embedStatus?.running);
    const running = Boolean(payload.running);
    publishEmbedStatus(payload);
    if (embedWasRunning && !running) {
      emit('refresh-assets');
    }
    embedWasRunning = running;
  });
  document.getElementById('visionReindexBtn')?.addEventListener('click', reindexVision);
  document.getElementById('embedReindexBtn')?.addEventListener('click', reindexEmbed);
}
