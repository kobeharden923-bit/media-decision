import { api, qs, withToken, escapeHtml, formatBytes } from './api.js';
import { state, emit, on, currentSource, currentRuleSet, scopeDays, toast, confirmAction } from './state.js';
import { startTaskForAssets } from './tasks.js';
import { formatReasonDisplay } from './provenance.js';

let loadSeq = 0;
let searchTimer = null;
let checkFilterOpen = false;
let sentinelObserver = null;
let calibrationTimer = null;
let calibrationSeq = 0;
let calibrationPreview = null;
let calibrationContext = null;
let calibrationApplyBusy = false;
let rescueSeq = 0;
let rescueMatches = [];
let rescueMeta = { seedsCount: 0, label: '', seedIds: [], engine: '' };
let rescueBusy = false;
const cardPulseTimers = new WeakMap();
const activePulseCards = new Set();
const CARD_STATUS_CLASSES = ['status-kept', 'status-review', 'status-filtered', 'status-error', 'status-pending'];
let evaluatingIds = new Set();
let latestEvaluatingAssetId = null;
let followScreening = false;
let followPausedByUser = false;
let lastFollowScrollAt = 0;
let followLoadAttempts = 0;
let programmaticScrollUntil = 0;
let forceRescreenState = null;

function maskPendingIfForceRescreen(item) {
  if (!item || !forceRescreenState || !isTaskRunning()) return item;
  const id = Number(item.id);
  if (forceRescreenState.targetIds && !forceRescreenState.targetIds.has(id)) return item;
  if (forceRescreenState.decidedIds.has(id)) return item;
  item.status = 'pending';
  item.match_score = null;
  item.reason_tag = '';
  item.manual_override = false;
  item.error_msg = '';
  item.scores = {};
  item.decision = null;
  item.latency_ms = 0;
  return item;
}

function cardStatusClass(status) {
  switch (status) {
    case 'kept': return 'status-kept';
    case 'review': return 'status-review';
    case 'filtered': return 'status-filtered';
    case 'error': return 'status-error';
    default: return 'status-pending';
  }
}

function isTaskRunning() {
  const cur = state.currentSourceId;
  const activeForCurrent = (t) => Boolean(
    t && ['running', 'queued'].includes(t.status) && (!t.source_id || !cur || t.source_id === cur),
  );
  if (activeForCurrent(state.task)) return true;
  return (state.taskList || []).some(activeForCurrent);
}

const SCREENING_LOCK_TITLE = '筛选进行中，暂停或完成后可操作';
let screeningLocked = false;

function isScreeningLocked() {
  return isTaskRunning();
}

function lockControl(el, locked) {
  if (!el) return;
  if (locked) {
    if (!el.hasAttribute('data-lock-title')) {
      el.setAttribute('data-lock-title', el.getAttribute('title') || '');
      el.setAttribute('data-lock-disabled', el.disabled ? '1' : '0');
    }
    el.disabled = true;
    el.setAttribute('title', SCREENING_LOCK_TITLE);
    return;
  }
  if (el.hasAttribute('data-lock-title')) {
    const prevTitle = el.getAttribute('data-lock-title') || '';
    if (prevTitle) el.setAttribute('title', prevTitle);
    else el.removeAttribute('title');
    el.disabled = el.getAttribute('data-lock-disabled') === '1';
    el.removeAttribute('data-lock-title');
    el.removeAttribute('data-lock-disabled');
  }
}

function applyScreeningLockControls() {
  const locked = isScreeningLocked();
  document.querySelectorAll('#statusTabs button').forEach((btn) => lockControl(btn, locked));
  const ids = [
    'gallerySearch', 'semanticSearchToggle', 'gallerySort', 'batchModeBtn', 'viewFilterMenuBtn',
    'densityBtn', 'toggleCheckFilterBtn', 'checkFilterName', 'checkFilterMin',
    'applyCheckFilterBtn', 'clearCheckFilterBtn', 'batchMoreBtn', 'batchSelectLoadedBtn',
    'clearSelectionBtn', 'batchInvertBtn', 'batchKeepBtn', 'batchReviewBtn', 'batchFilterBtn',
    'batchRescreenBtn', 'batchRescueSimilarBtn', 'batchUpgradeRescreenBtn', 'batchTrashBtn',
    'batchIntentBtn', 'galleryRetryBtn',
  ];
  ids.forEach((id) => lockControl(document.getElementById(id), locked));
  document.querySelectorAll('#batchActionBar button').forEach((btn) => lockControl(btn, locked));
  document.querySelectorAll('#galleryGrid .asset-card input[data-select-asset]').forEach((input) => {
    lockControl(input, locked);
  });
}

function syncScreeningLock() {
  const locked = isTaskRunning();
  const center = document.getElementById('centerPanel');
  const area = document.getElementById('galleryArea');
  if (center) center.classList.toggle('is-screening-locked', locked);
  if (area) area.classList.toggle('is-screening-locked', locked);
  const bar = document.getElementById('screeningLockBar');
  if (bar) bar.classList.toggle('hidden', !locked);
  if (locked && !screeningLocked) {
    closeViewFilterMenu();
    closeBatchMoreMenu();
    const previewModal = document.getElementById('previewModal');
    if (previewModal && !previewModal.classList.contains('hidden')) {
      emit('preview-close');
    }
    if (state.batchMode || state.selected.size) {
      state.batchMode = false;
      state.selected.clear();
      state.lastSelectedAssetId = null;
    }
    followPausedByUser = false;
    followScreening = true;
    setScreeningFollowPillVisible(false);
    renderSelectionState();
  } else if (!locked && screeningLocked) {
    followPausedByUser = false;
    clearAllLiveAnimations();
    renderSelectionState();
  }
  screeningLocked = locked;
  applyScreeningLockControls();
}

function setScreeningFollowPillVisible(visible) {
  const pill = document.getElementById('screeningFollowPill');
  if (pill) pill.classList.toggle('hidden', !visible);
}

function clearCardPulse(card) {
  if (!card) return;
  const timer = cardPulseTimers.get(card);
  if (timer) {
    clearTimeout(timer);
    cardPulseTimers.delete(card);
  }
  activePulseCards.delete(card);
  card.classList.remove('just-decided');
}

function clearAllPulseTimers() {
  for (const card of Array.from(activePulseCards)) {
    const timer = cardPulseTimers.get(card);
    if (timer) clearTimeout(timer);
    cardPulseTimers.delete(card);
    card.classList.remove('just-decided');
  }
  activePulseCards.clear();
  document.querySelectorAll('#galleryGrid .asset-card').forEach((card) => {
    const timer = cardPulseTimers.get(card);
    if (timer) {
      clearTimeout(timer);
      cardPulseTimers.delete(card);
    }
    card.classList.remove('just-decided');
  });
}

function clearAllLiveAnimations() {
  evaluatingIds = new Set();
  latestEvaluatingAssetId = null;
  clearAllPulseTimers();
  document.querySelectorAll('#galleryGrid .asset-card').forEach((card) => {
    card.classList.remove('is-evaluating', 'just-decided');
  });
  followScreening = false;
  followPausedByUser = false;
  followLoadAttempts = 0;
  programmaticScrollUntil = 0;
  forceRescreenState = null;
  setScreeningFollowPillVisible(false);
}

function followActiveCard(assetId, { force = false } = {}) {
  if (!followScreening || followPausedByUser || !isTaskRunning()) return;
  const previewModal = document.getElementById('previewModal');
  if (previewModal && !previewModal.classList.contains('hidden')) return;
  if (state.gallery.semanticActive) return;
  const id = Number(assetId);
  if (!id) return;
  const grid = document.getElementById('galleryGrid');
  const card = grid ? grid.querySelector(`.asset-card[data-asset-id="${id}"]`) : null;
  if (card) {
    followLoadAttempts = 0;
    const area = document.getElementById('galleryArea');
    if (!area) return;
    const now = Date.now();
    if (!force && now - lastFollowScrollAt < 280) return;
    const areaRect = area.getBoundingClientRect();
    const cardRect = card.getBoundingClientRect();
    const cardCenter = cardRect.top + cardRect.height / 2;
    const middleTop = areaRect.top + areaRect.height * 0.3;
    const middleBottom = areaRect.top + areaRect.height * 0.7;
    const inMiddleBand = cardCenter >= middleTop && cardCenter <= middleBottom;
    if (inMiddleBand && !force) return;
    lastFollowScrollAt = now;
    programmaticScrollUntil = now + 500;
    card.scrollIntoView({ behavior: 'smooth', block: 'center', inline: 'nearest' });
    return;
  }
  const g = state.gallery;
  if (g.hasMore && !g.loadingMore && !g.loading && g.items.length < 1500 && followLoadAttempts < 12) {
    followLoadAttempts++;
    loadMoreAssets();
  }
}

function pauseFollowByUser() {
  if (isScreeningLocked()) return;
  if (!followScreening || followPausedByUser || !isTaskRunning()) return;
  followPausedByUser = true;
  setScreeningFollowPillVisible(true);
}

function applyScreeningStarted(payload) {
  if (payload?.sourceId && payload.sourceId !== state.currentSourceId) return;
  clearAllLiveAnimations();
  followScreening = true;
  followPausedByUser = false;
  followLoadAttempts = 0;
  lastFollowScrollAt = 0;
  setScreeningFollowPillVisible(false);
  if (payload?.force === true) {
    const rawIds = Array.isArray(payload.assetIds) ? payload.assetIds : null;
    const targetIds = rawIds && rawIds.length
      ? new Set(rawIds.map((id) => Number(id)).filter((id) => Number.isFinite(id) && id > 0))
      : null;
    forceRescreenState = { targetIds, decidedIds: new Set() };
    for (const item of state.gallery.items || []) {
      if (targetIds && !targetIds.has(Number(item.id))) continue;
      const oldStatus = item.status || 'pending';
      item.status = 'pending';
      item.match_score = null;
      item.reason_tag = '';
      item.manual_override = false;
      item.error_msg = '';
      item.scores = {};
      item.decision = null;
      item.latency_ms = 0;
      if (oldStatus !== 'pending') adjustCounts(oldStatus, 'pending');
      updateCardDOM(item);
    }
    renderStatusTabs();
  }
  syncScreeningLock();
}

function applySseEvaluating(payload) {
  if (!payload) return;
  if (payload.source_id && payload.source_id !== state.currentSourceId) return;
  const id = Number(payload.asset_id ?? payload.assetId ?? 0);
  if (!id) return;
  if (isTaskRunning() && !followScreening && !followPausedByUser) followScreening = true;
  evaluatingIds.add(id);
  latestEvaluatingAssetId = id;
  const card = document.querySelector(`#galleryGrid .asset-card[data-asset-id="${id}"]`);
  if (card) {
    clearCardPulse(card);
    card.classList.add('is-evaluating');
  }
  followActiveCard(id);
}

function normalizeCounts(raw) {
  const c = raw || {};
  return {
    all: Number(c.all || 0),
    kept: Number(c.kept || 0),
    review: Number(c.review || 0),
    filtered: Number(c.filtered || 0),
    pending: Number(c.pending || 0),
    error: Number(c.error || 0),
  };
}

function statusText(status) {
  return ({ kept: '已保留', review: '待复核', filtered: '已过滤', pending: '待处理', error: '错误' })[status] || status || '待处理';
}

function renderCheckFilterState() {
  const row = document.getElementById('checkFilterRow');
  const btn = document.getElementById('toggleCheckFilterBtn');
  const active = Boolean(state.gallery.checkName || state.gallery.checkMin !== '');
  if (row) row.classList.toggle('hidden', !checkFilterOpen);
  if (btn) {
    btn.classList.toggle('active', checkFilterOpen || active);
    btn.setAttribute('aria-expanded', String(checkFilterOpen));
    btn.textContent = active ? '检测项筛查 · 已启用' : '检测项筛查';
  }
  const viewBtn = document.getElementById('viewFilterMenuBtn');
  const dot = document.getElementById('viewFilterDot');
  if (dot) dot.classList.toggle('hidden', !active);
  if (viewBtn) viewBtn.classList.toggle('active', active);
}

function closeViewFilterMenu() {
  const menu = document.getElementById('viewFilterMenu');
  const btn = document.getElementById('viewFilterMenuBtn');
  if (menu) menu.classList.add('hidden');
  if (btn) btn.setAttribute('aria-expanded', 'false');
}

function closeBatchMoreMenu() {
  const menu = document.getElementById('batchMoreMenu');
  const btn = document.getElementById('batchMoreBtn');
  if (menu) menu.classList.add('hidden');
  if (btn) btn.setAttribute('aria-expanded', 'false');
}

function badgeForStatus(status) {
  const map = {
    kept: ['badge-kept', '已保留'],
    review: ['badge-review', '待复核'],
    filtered: ['badge-filtered', '已过滤'],
    pending: ['badge-pending', '待处理'],
    error: ['badge-error', '错误'],
  };
  const [cls, label] = map[status] || ['badge-pending', status || '待处理'];
  return `<span class="badge ${cls}">${label}</span>`;
}

export function updateCheckFilterOptions() {
  const sel = document.getElementById('checkFilterName');
  if (!sel) return;
  const rs = currentRuleSet();
  const cur = state.gallery.checkName;
  const enabledChecks = (Array.isArray(rs?.checks) ? rs.checks : []).filter((c) => c.enabled !== false);
  const opts = ['<option value="">按检测项筛查…</option>'];
  for (const c of enabledChecks) {
    opts.push(`<option value="${escapeHtml(c.name)}"${c.name === cur ? ' selected' : ''}>${escapeHtml(c.label || c.name)} (${escapeHtml(c.name)})</option>`);
  }
  if (cur && !enabledChecks.some((c) => c.name === cur)) {
    opts.push(`<option value="${escapeHtml(cur)}" selected>${escapeHtml(cur)}</option>`);
  }
  sel.innerHTML = opts.join('');
  const minInput = document.getElementById('checkFilterMin');
  if (minInput) minInput.value = state.gallery.checkMin;
  renderCheckFilterState();
}

function renderStatusTabs() {
  const wrap = document.getElementById('statusTabs');
  if (!wrap) return;
  const counts = state.gallery.counts || {};
  const defs = [
    ['all', '全部', counts.all],
    ['kept', '已保留', counts.kept],
    ['review', '待复核', counts.review],
    ['filtered', '已过滤', counts.filtered],
    ['pending', '待处理', counts.pending],
    ['error', '错误', counts.error],
  ];
  wrap.innerHTML = defs.map(([key, label, count]) =>
    `<button data-status="${key}" type="button" class="${state.gallery.statusTab === key ? 'active' : ''}">
      ${label}<span class="tab-count">${count ?? 0}</span>
    </button>`).join('');
  applyScreeningLockControls();
}

function renderBatchButtons() {
  const src = currentSource();
  const isLocal = !src || src.kind === 'local';
  const trashBtn = document.getElementById('batchTrashBtn');
  const intentBtn = document.getElementById('batchIntentBtn');
  if (trashBtn) trashBtn.classList.toggle('hidden', !isLocal);
  if (intentBtn) intentBtn.classList.toggle('hidden', isLocal);
}

export function renderSemanticControls() {
  const g = state.gallery;
  const input = document.getElementById('gallerySearch');
  const btn = document.getElementById('semanticSearchToggle');
  const available = Boolean(state.currentSourceId && state.embedStatus?.available);
  if (btn) {
    btn.classList.toggle('hidden', !available);
    const on = Boolean(g.semanticMode && available);
    btn.classList.toggle('active', on);
    btn.setAttribute('aria-pressed', String(on));
    btn.textContent = on ? '语义搜 · 开' : '语义搜';
  }
  if (input) {
    input.placeholder = g.semanticMode && available
      ? '输入任意中文/英文画面描述做语义秒搜（回车搜索）…'
      : '搜索文件名 / 路径 / OCR 文字 / 原因标签…';
  }
}

function renderStreamStatus() {
  const text = document.getElementById('galleryStreamText');
  const retry = document.getElementById('galleryRetryBtn');
  if (!text) return;
  const g = state.gallery;
  if (g.semanticActive || g.semanticMode) {
    if (g.semanticError) {
      text.textContent = `语义搜失败：${g.semanticError}`;
    } else if (g.semanticLoading || g.loading) {
      text.textContent = '正在语义搜索…';
    } else if (g.semanticActive) {
      text.textContent = `语义搜到 ${g.semanticTotal} 项（已显示 ${g.items.length} 项 · 已索引 ${g.semanticIndexed} 项）`;
    } else if (!state.currentSourceId) {
      text.textContent = '';
    } else {
      text.textContent = '输入画面描述后回车开始语义秒搜（清空输入恢复普通浏览）';
    }
    if (retry) retry.classList.toggle('hidden', !(g.semanticError || g.error));
    return;
  }
  if (g.error) {
    text.textContent = `加载失败：${g.error}`;
  } else if (g.loading || g.loadingMore) {
    text.textContent = '正在加载更多…';
  } else if (!state.currentSourceId) {
    text.textContent = '';
  } else if (g.hasMore) {
    text.textContent = `已加载 ${g.items.length} / ${g.total} 项`;
  } else if (g.total > 0 || g.items.length > 0) {
    text.textContent = `已全部加载 · 共 ${g.total} 项`;
  } else {
    text.textContent = '已加载 0 / 0 项';
  }
  if (retry) retry.classList.toggle('hidden', !g.error);
}

function renderSelectionState() {
  const count = state.selected.size;
  const summary = document.getElementById('selectionSummary');
  if (summary) summary.textContent = `已选 ${count} 项`;
  const showBatch = count > 0 || state.batchMode;
  const bar = document.getElementById('batchActionBar');
  if (bar) bar.classList.toggle('hidden', !showBatch);
  if (!showBatch) closeBatchMoreMenu();
  const centerPanel = document.getElementById('centerPanel');
  if (centerPanel) centerPanel.classList.toggle('has-batch-bar', showBatch);
  const modeBtn = document.getElementById('batchModeBtn');
  if (modeBtn) {
    modeBtn.textContent = state.batchMode ? '退出批量' : '批量选择';
    modeBtn.classList.toggle('active', state.batchMode);
  }
  const grid = document.getElementById('galleryGrid');
  if (grid) grid.classList.toggle('batch-mode', state.batchMode);
  const selectLoaded = document.getElementById('selectLoadedBtn');
  if (selectLoaded) selectLoaded.disabled = !state.gallery.items.length;
  const batchSelectLoaded = document.getElementById('batchSelectLoadedBtn');
  if (batchSelectLoaded) batchSelectLoaded.textContent = `全选已加载 (${state.gallery.items.length})`;
  const invertBtn = document.getElementById('batchInvertBtn');
  if (invertBtn) invertBtn.disabled = !state.gallery.items.length;
  const clearBtn = document.getElementById('clearSelectionBtn');
  if (clearBtn) clearBtn.disabled = count === 0;
  document.querySelectorAll('#batchActionBar .batch-bar-right button').forEach((btn) => {
    btn.disabled = count === 0;
  });
  renderBatchButtons();
  document.querySelectorAll('#galleryGrid .asset-card').forEach((card) => {
    const id = Number(card.dataset.assetId);
    const checked = state.selected.has(id);
    card.classList.toggle('selected', checked);
    const box = card.querySelector('[data-select-asset]');
    if (box) box.checked = checked;
  });
  applyScreeningLockControls();
}

function updateCardDOM(item, { pulse = false } = {}) {
  if (!item) return;
  const card = document.querySelector(`#galleryGrid .asset-card[data-asset-id="${item.id}"]`);
  if (!card) return;
  for (const cls of CARD_STATUS_CLASSES) card.classList.remove(cls);
  card.classList.add(cardStatusClass(item.status));
  if (!evaluatingIds.has(Number(item.id))) card.classList.remove('is-evaluating');
  if (pulse && ['kept', 'review', 'filtered'].includes(item.status)) {
    clearCardPulse(card);
    void card.offsetWidth;
    card.classList.add('just-decided');
    const timer = setTimeout(() => {
      card.classList.remove('just-decided');
      cardPulseTimers.delete(card);
      activePulseCards.delete(card);
    }, 1200);
    cardPulseTimers.set(card, timer);
    activePulseCards.add(card);
  } else if (!['kept', 'review', 'filtered'].includes(item.status)) {
    clearCardPulse(card);
  }
  const scoreEl = card.querySelector('.asset-score');
  if (scoreEl) {
    const score = item.match_score === null || item.match_score === undefined ? '—' : String(item.match_score);
    scoreEl.textContent = score;
  }
  const statusEl = card.querySelector('.asset-status');
  if (statusEl) statusEl.innerHTML = badgeForStatus(item.status);
  const reasonEl = card.querySelector('.asset-reason');
  if (reasonEl) {
    const reasonDisplay = formatReasonDisplay(item);
    if (reasonDisplay.text) {
      reasonEl.textContent = reasonDisplay.text;
      reasonEl.title = reasonDisplay.raw;
      reasonEl.classList.remove('hidden');
    } else {
      reasonEl.textContent = '';
      reasonEl.removeAttribute('title');
      reasonEl.classList.add('hidden');
    }
  }
  const selected = state.selected.has(item.id);
  card.classList.toggle('selected', selected);
  const box = card.querySelector('[data-select-asset]');
  if (box) box.checked = selected;
}

function cardHTML(a) {
  const selected = state.selected.has(a.id);
  const thumb = withToken(`/api/v1/assets/${a.id}/thumb${a.preview_key ? `?v=${encodeURIComponent(a.preview_key)}` : ''}`);
  const score = a.match_score === null || a.match_score === undefined ? '—' : String(a.match_score);
  const reasonDisplay = formatReasonDisplay(a);
  const reasonHtml = reasonDisplay.text ? escapeHtml(reasonDisplay.text) : '';
  const reasonTitle = reasonDisplay.raw ? ` title="${escapeHtml(reasonDisplay.raw)}"` : '';
  const typeLabel = a.media_type === 'video' ? '▶ 视频' : '▧ 图片';
  const duration = a.media_type === 'video' && a.duration > 0 ? ` · ${Number(a.duration).toFixed(1)}s` : '';
  const semRaw = a.semantic_score;
  const semNum = semRaw === null || semRaw === undefined ? NaN : Number(semRaw);
  const semanticBadge = Number.isFinite(semNum)
    ? `<span class="semantic-badge">语义 ${Math.max(0, Math.min(100, Math.round(semNum)))}%</span>`
    : '';
  const cardClasses = ['asset-card', cardStatusClass(a.status)];
  if (selected) cardClasses.push('selected');
  if (evaluatingIds.has(Number(a.id))) cardClasses.push('is-evaluating');
  return `<article class="${cardClasses.join(' ')}" data-asset-id="${a.id}">
    <div class="asset-thumb">
      <label class="asset-check" title="选择">
        <input type="checkbox" data-select-asset="${a.id}" ${selected ? 'checked' : ''}>
      </label>
      <span class="asset-score">${escapeHtml(score)}</span>
      ${semanticBadge}
      <span class="asset-type">${typeLabel}</span>
      <img src="${thumb}" loading="lazy" alt="${escapeHtml(a.filename)}" onerror="this.style.display='none';this.parentElement.insertAdjacentHTML('beforeend','<span class=&quot;thumb-placeholder&quot;>▧</span>')">
    </div>
    <div class="asset-meta">
      <div class="asset-name" title="${escapeHtml(a.rel_path || a.filename)}">${escapeHtml(a.filename)}</div>
      <div class="asset-sub"><span class="asset-status">${badgeForStatus(a.status)}</span><span>${formatBytes(a.size)}${duration}</span></div>
      <div class="asset-reason${reasonHtml ? '' : ' hidden'}"${reasonTitle}>${reasonHtml}</div>
    </div>
  </article>`;
}

function renderAllCards() {
  const grid = document.getElementById('galleryGrid');
  const empty = document.getElementById('galleryEmpty');
  if (!grid) return;
  const g = state.gallery;
  const items = g.items || [];
  grid.classList.toggle('compact', g.density === 'compact');
  grid.classList.toggle('batch-mode', state.batchMode);
  const densityBtn = document.getElementById('densityBtn');
  if (densityBtn) densityBtn.textContent = g.density === 'compact' ? '密度：紧凑' : '密度：标准';
  if (items.length) {
    grid.innerHTML = items.map(cardHTML).join('');
    if (empty) empty.classList.add('hidden');
  } else {
    grid.innerHTML = '';
    if (empty) {
      if (g.semanticMode) {
        empty.textContent = g.semanticLoading
          ? '正在语义搜索…'
          : (g.semanticQuery ? '没有找到语义相关的素材' : '输入任意中文 / 英文画面描述后回车开始语义秒搜');
      } else {
        empty.textContent = '当前筛选条件下没有素材';
      }
      empty.classList.toggle('hidden', Boolean(g.loading || g.error) && !g.semanticMode);
      if (g.semanticMode && !g.semanticLoading && !g.semanticActive && !g.error) empty.classList.remove('hidden');
    }
  }
  renderSelectionState();
  renderStreamStatus();
}

function appendCards(newItems) {
  const grid = document.getElementById('galleryGrid');
  if (!grid || !newItems.length) return;
  grid.insertAdjacentHTML('beforeend', newItems.map(cardHTML).join(''));
  const empty = document.getElementById('galleryEmpty');
  if (empty) empty.classList.add('hidden');
}

function galleryQueryParams(page, pageSize) {
  const g = state.gallery;
  const rs = currentRuleSet();
  const params = {
    source_id: state.currentSourceId,
    rule_set_id: rs?.id || undefined,
    status: g.statusTab,
    page,
    page_size: pageSize,
    folder: state.scope.folder || undefined,
    media_type: state.scope.mediaType || undefined,
    vision_filter: state.scope.visionFilter || undefined,
    since_days: scopeDays() || undefined,
    q: g.q || undefined,
    sort: g.sort || undefined,
  };
  if (g.checkName) {
    params.check_name = g.checkName;
    if (g.checkMin !== '' && g.checkMin !== null && g.checkMin !== undefined) params.check_min = g.checkMin;
  }
  return params;
}

function maybeAutoLoadMore() {
  const g = state.gallery;
  if (g.semanticActive) return;
  if (!g.hasMore || g.loading || g.loadingMore || g.error) return;
  const area = document.getElementById('galleryArea');
  const sentinel = document.getElementById('gallerySentinel');
  if (!area || !sentinel) return;
  const a = area.getBoundingClientRect();
  const s = sentinel.getBoundingClientRect();
  if (s.top <= a.bottom + 260) loadMoreAssets();
}

export async function runSemanticSearch({ keepSelection = false } = {}) {
  const g = state.gallery;
  const input = document.getElementById('gallerySearch');
  const rawQuery = String(input?.value ?? g.semanticQuery ?? '').trim();
  if (!rawQuery) {
    g.semanticActive = false;
    g.semanticQuery = '';
    g.semanticLoading = false;
    g.semanticError = '';
    g.q = '';
    renderSemanticControls();
    return loadAssets();
  }
  if (!state.currentSourceId) {
    toast('请先选择媒体源', 'warn');
    return;
  }
  if (!state.embedStatus?.available) {
    toast('本地 SigLIP 2 图文向量尚不可用', 'warn');
    return;
  }
  clearTimeout(searchTimer);
  const seq = ++loadSeq;
  g.semanticMode = true;
  g.semanticActive = true;
  g.semanticQuery = rawQuery;
  g.q = rawQuery;
  g.semanticLoading = true;
  g.semanticError = '';
  g.loading = true;
  g.loadingMore = false;
  g.hasMore = false;
  g.error = '';
  g.page = 1;
  if (!keepSelection) {
    state.selected.clear();
    state.lastSelectedAssetId = null;
  }
  const area = document.getElementById('galleryArea');
  if (area) area.scrollTop = 0;
  renderSemanticControls();
  renderAllCards();
  renderSelectionState();
  try {
    const res = await api('/api/v1/assets/semantic-search', {
      method: 'POST',
      body: {
        source_id: state.currentSourceId,
        query: rawQuery,
        limit: 120,
        status: ['kept', 'review', 'filtered', 'pending'].includes(g.statusTab) ? g.statusTab : 'all',
      },
    });
    if (seq !== loadSeq) return;
    const items = Array.isArray(res?.items) ? res.items : [];
    g.items = items;
    g.total = Number(res?.total ?? items.length);
    g.semanticTotal = Number(res?.total ?? items.length);
    g.semanticIndexed = Number(res?.indexed_count ?? 0);
    g.semanticModelId = res?.model_id || '';
    g.semanticLoading = false;
    g.loading = false;
    g.semanticError = '';
    g.error = '';
    const loadedIds = new Set(g.items.map((a) => a.id));
    for (const id of [...state.selected]) {
      if (!loadedIds.has(id)) state.selected.delete(id);
    }
    renderAllCards();
    renderSelectionState();
  } catch (err) {
    if (seq !== loadSeq) return;
    g.semanticLoading = false;
    g.loading = false;
    g.semanticError = err?.message || String(err);
    g.items = [];
    g.total = 0;
    g.semanticTotal = 0;
    renderSemanticControls();
    renderAllCards();
    renderSelectionState();
    toast(`语义搜索失败: ${g.semanticError}`, 'error');
  }
}

export async function loadAssets({ reset = true } = {}) {
  if (!reset) return loadMoreAssets();
  const gBefore = state.gallery;
  const inputBefore = document.getElementById('gallerySearch');
  const semanticVal = String(inputBefore?.value ?? '').trim();
  if (gBefore.semanticMode && gBefore.semanticActive && semanticVal) {
    return runSemanticSearch({ keepSelection: false });
  }
  const seq = ++loadSeq;
  const g = state.gallery;
  g.items = [];
  g.total = 0;
  g.page = 0;
  g.hasMore = true;
  g.loading = true;
  g.loadingMore = false;
  g.error = '';
  state.selected.clear();
  state.lastSelectedAssetId = null;
  const area = document.getElementById('galleryArea');
  if (area) area.scrollTop = 0;
  renderAllCards();
  renderStatusTabs();
  renderSelectionState();
  if (!state.currentSourceId) {
    g.loading = false;
    g.hasMore = false;
    g.items = [];
    g.total = 0;
    g.counts = normalizeCounts({});
    renderStatusTabs();
    renderAllCards();
    renderSelectionState();
    return;
  }
  try {
    const page = await api(`/api/v1/assets${qs(galleryQueryParams(1, g.pageSize))}`);
    if (seq !== loadSeq) return;
    const fetched = Array.isArray(page?.items) ? page.items : [];
    g.items = fetched;
    g.total = Number(page?.total || 0);
    g.page = Number(page?.page || 1);
    g.pageSize = Number(page?.page_size || g.pageSize || 48);
    g.hasMore = g.items.length < g.total && fetched.length > 0;
    g.error = '';
    if (page?.counts) g.counts = normalizeCounts(page.counts);
    g.loading = false;
    renderStatusTabs();
    renderAllCards();
    renderSelectionState();
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(() => maybeAutoLoadMore());
    else maybeAutoLoadMore();
  } catch (err) {
    if (seq !== loadSeq) return;
    g.loading = false;
    g.hasMore = false;
    g.error = err?.message || String(err);
    renderStatusTabs();
    renderAllCards();
    renderSelectionState();
    toast(`加载素材失败: ${g.error}`, 'error');
  }
}

export async function loadMoreAssets() {
  const g = state.gallery;
  if (g.semanticActive) return;
  if (!state.currentSourceId || g.loading || g.loadingMore || !g.hasMore || g.error) return;
  const seq = ++loadSeq;
  g.loadingMore = true;
  renderStreamStatus();
  const nextPage = (g.page || 0) + 1;
  try {
    const page = await api(`/api/v1/assets${qs(galleryQueryParams(nextPage, g.pageSize))}`);
    if (seq !== loadSeq) return;
    const fetched = Array.isArray(page?.items) ? page.items : [];
    const existing = new Set(g.items.map((a) => a.id));
    const newItems = fetched.filter((a) => !existing.has(a.id)).map(maskPendingIfForceRescreen);
    if (newItems.length) {
      g.items.push(...newItems);
      appendCards(newItems);
    }
    g.total = Number(page?.total ?? g.total);
    g.page = Number(page?.page || nextPage);
    if (page?.counts && !forceRescreenState) g.counts = normalizeCounts(page.counts);
    g.hasMore = g.items.length < g.total && fetched.length > 0;
    g.loadingMore = false;
    renderStatusTabs();
    renderSelectionState();
    renderStreamStatus();
    if (latestEvaluatingAssetId && followScreening && !followPausedByUser && isTaskRunning()) {
      followActiveCard(latestEvaluatingAssetId);
    }
    if (typeof requestAnimationFrame === 'function') requestAnimationFrame(() => maybeAutoLoadMore());
    else maybeAutoLoadMore();
  } catch (err) {
    if (seq !== loadSeq) return;
    g.loadingMore = false;
    g.error = err?.message || String(err);
    renderStreamStatus();
    toast(`加载更多失败: ${g.error}`, 'error');
  }
}

export async function refreshInPlace() {
  if (!state.currentSourceId) {
    await loadAssets({ reset: true });
    return;
  }
  if (state.gallery.semanticActive && state.gallery.semanticQuery) {
    await runSemanticSearch({ keepSelection: true });
    return;
  }
  const seq = ++loadSeq;
  const g = state.gallery;
  g.loading = false;
  g.loadingMore = false;
  g.error = '';
  const area = document.getElementById('galleryArea');
  const scrollTop = area ? area.scrollTop : 0;
  const pageSize = g.pageSize || 48;
  const maxPages = Math.max(1, Math.floor(500 / pageSize));
  const targetPages = Math.min(maxPages, Math.max(1, Math.ceil(Math.max(pageSize, g.items.length) / pageSize)));
  const size = targetPages * pageSize;
  try {
    const page = await api(`/api/v1/assets${qs(galleryQueryParams(1, size))}`);
    if (seq !== loadSeq) return;
    const fetched = Array.isArray(page?.items) ? page.items : [];
    g.items = fetched;
    g.total = Number(page?.total || 0);
    g.pageSize = pageSize;
    g.page = Math.max(1, Math.ceil(fetched.length / pageSize));
    g.hasMore = g.items.length < g.total && fetched.length > 0;
    g.error = '';
    if (page?.counts) g.counts = normalizeCounts(page.counts);
    const loadedIds = new Set(g.items.map((a) => a.id));
    for (const id of [...state.selected]) {
      if (!loadedIds.has(id)) state.selected.delete(id);
    }
    renderStatusTabs();
    renderAllCards();
    renderSelectionState();
    const areaAfter = document.getElementById('galleryArea');
    if (areaAfter) areaAfter.scrollTop = scrollTop;
  } catch (err) {
    if (seq !== loadSeq) return;
    toast(`刷新素材失败: ${err?.message || err}`, 'error');
  }
}

function countKey(status) {
  return ['kept', 'review', 'filtered', 'error'].includes(status) ? status : 'pending';
}

function adjustCounts(oldStatus, newStatus) {
  const c = state.gallery.counts || (state.gallery.counts = normalizeCounts({}));
  const from = countKey(oldStatus);
  const to = countKey(newStatus);
  if (from === to) return;
  if (Number.isFinite(Number(c[from])) && c[from] > 0) c[from] = Number(c[from]) - 1;
  if (Number.isFinite(Number(c[to]))) c[to] = Number(c[to]) + 1;
}

function applyDecisionToGallery(assetId, decision) {
  const id = Number(assetId);
  if (!id || !decision) return;
  if (forceRescreenState) forceRescreenState.decidedIds.add(id);
  evaluatingIds.delete(id);
  if (latestEvaluatingAssetId === id) {
    const remaining = Array.from(evaluatingIds);
    latestEvaluatingAssetId = remaining.length ? remaining[remaining.length - 1] : null;
  }
  const existingCard = document.querySelector(`#galleryGrid .asset-card[data-asset-id="${id}"]`);
  if (existingCard) existingCard.classList.remove('is-evaluating');
  const item = state.gallery.items.find((a) => a.id === id);
  if (!item) return;
  const oldStatus = item.status || 'pending';
  if (Object.prototype.hasOwnProperty.call(decision, 'status') && decision.status) item.status = decision.status;
  if (Object.prototype.hasOwnProperty.call(decision, 'match_score')) item.match_score = decision.match_score;
  if (Object.prototype.hasOwnProperty.call(decision, 'reason_tag')) item.reason_tag = decision.reason_tag || '';
  if (Object.prototype.hasOwnProperty.call(decision, 'scores')) item.scores = decision.scores || {};
  if (Object.prototype.hasOwnProperty.call(decision, 'manual_override')) item.manual_override = Boolean(decision.manual_override);
  if (Object.prototype.hasOwnProperty.call(decision, 'error_msg')) item.error_msg = decision.error_msg || '';
  if (Object.prototype.hasOwnProperty.call(decision, 'latency_ms')) item.latency_ms = decision.latency_ms;
  adjustCounts(oldStatus, item.status || 'pending');
  renderStatusTabs();
  const running = isTaskRunning();
  const manualOverride = Boolean(decision.manual_override);
  const isSemanticSkip = item.reason_tag === 'SEMANTIC-SKIP';
  updateCardDOM(item, { pulse: running || manualOverride });
  if (running && !isSemanticSkip) followActiveCard(id);
  emit('gallery-item-updated', item);
}

function applyBatchStatusToGallery(ids, status) {
  if (!status) return;
  for (const rawId of ids || []) {
    const id = Number(rawId);
    const item = state.gallery.items.find((a) => a.id === id);
    if (!item) continue;
    const oldStatus = item.status || 'pending';
    item.status = status;
    item.reason_tag = 'manual_batch';
    item.manual_override = true;
    adjustCounts(oldStatus, status);
    updateCardDOM(item, { pulse: true });
    emit('gallery-item-updated', item);
  }
  renderStatusTabs();
}

function commitSelection() {
  emit('selection-changed');
}

function setSelected(id, selected) {
  if (!id) return;
  if (selected) state.selected.add(id); else state.selected.delete(id);
}

function handleSelectionClick(id, shouldSelect, shiftKey) {
  const targetId = Number(id);
  if (!targetId) return;
  if (shiftKey && state.lastSelectedAssetId != null) {
    const order = state.gallery.items.map((a) => a.id);
    const start = order.indexOf(Number(state.lastSelectedAssetId));
    const end = order.indexOf(targetId);
    if (start >= 0 && end >= 0) {
      const lo = Math.min(start, end);
      const hi = Math.max(start, end);
      for (let i = lo; i <= hi; i++) setSelected(order[i], shouldSelect);
      state.lastSelectedAssetId = targetId;
      commitSelection();
      return;
    }
  }
  setSelected(targetId, shouldSelect);
  state.lastSelectedAssetId = targetId;
  commitSelection();
}

function selectAllLoaded() {
  state.selected.clear();
  for (const a of state.gallery.items) state.selected.add(a.id);
  state.lastSelectedAssetId = state.gallery.items.length ? state.gallery.items[state.gallery.items.length - 1].id : null;
  commitSelection();
}

function invertLoadedSelection() {
  const next = new Set();
  for (const a of state.gallery.items) {
    if (!state.selected.has(a.id)) next.add(a.id);
  }
  state.selected.clear();
  for (const id of next) state.selected.add(id);
  state.lastSelectedAssetId = null;
  commitSelection();
}

function clearSelection() {
  state.selected.clear();
  state.lastSelectedAssetId = null;
  commitSelection();
}

function toggleBatchMode() {
  state.batchMode = !state.batchMode;
  renderSelectionState();
}

async function batchOverride(status) {
  const src = currentSource();
  const ids = [...state.selected];
  if (!src || !ids.length) return toast('请先勾选素材', 'warn');
  const rs = currentRuleSet();
  if (!rs?.id) return toast('当前筛选规则尚未生效', 'warn');
  try {
    const res = await api('/api/v1/assets/batch-override', {
      method: 'POST',
      body: { asset_ids: ids, status, reason: 'manual_batch', rule_set_id: rs.id },
    });
    if (res?.counts) state.gallery.counts = normalizeCounts(res.counts);
    await refreshInPlace();
    state.selected.clear();
    state.lastSelectedAssetId = null;
    commitSelection();
    toast(`已批量标记 ${res?.updated ?? ids.length} 项为「${statusText(status)}」`, 'success');
    scheduleCalibrationPreview();
  } catch (err) {
    toast(`批量标记失败: ${err.message}`, 'error');
  }
}

async function batchRescreen() {
  const ids = [...state.selected];
  if (!ids.length) return toast('请先勾选要重筛的素材', 'warn');
  const started = await startTaskForAssets(ids);
  if (started) clearSelection();
}

function batchRescueSimilar() {
  const ids = [...state.selected];
  if (!ids.length) return toast('请先勾选作为种子要捞漏的素材', 'warn');
  openSimilarRescue(ids, `已选 ${ids.length} 项`);
}

async function batchUpgradeRescreen() {
  const ids = [...state.selected];
  if (!ids.length) return toast('请先勾选要高清复审的素材', 'warn');
  const started = await startTaskForAssets(ids, { max_width: 768, frame_count: 6 });
  if (started) {
    clearSelection();
    toast('已启动高清复审（768px · 6 帧）', 'success');
  }
}

function rescueApplyAllState() {
  const btn = document.getElementById('similarRescueApplyAllBtn');
  const info = document.getElementById('similarRescueInfo');
  if (btn) btn.disabled = rescueBusy || rescueMatches.length === 0;
  if (info) {
    const parts = [];
    if (rescueMeta.seedsCount) parts.push(`种子 ${rescueMeta.seedsCount} 个`);
    if (rescueMeta.label) parts.push(rescueMeta.label);
    if (rescueMeta.engine === 'siglip2') parts.push('SigLIP 2');
    else if (rescueMeta.engine === 'vision') parts.push('Apple Vision');
    parts.push(`待处理 ${rescueMatches.length} 项`);
    info.textContent = parts.join(' · ');
  }
}

export function openSimilarRescue(seedIds, label = '') {
  const modal = document.getElementById('similarRescueModal');
  if (!modal) return;
  const ids = (Array.isArray(seedIds) ? seedIds : [seedIds]).map((x) => Number(x)).filter((x) => Number.isInteger(x) && x > 0);
  modal.classList.remove('hidden');
  loadSimilarRescue(ids, label);
}

async function loadSimilarRescue(seedIds, label) {
  const seq = ++rescueSeq;
  const body = document.getElementById('similarRescueBody');
  rescueMatches = [];
  rescueMeta = { seedsCount: 0, label, seedIds, engine: '' };
  rescueApplyAllState();
  if (!body) return;
  if (!state.currentSourceId) {
    body.innerHTML = '<div class="empty-state">请先选择媒体源</div>';
    return;
  }
  if (!seedIds.length) {
    body.innerHTML = '<div class="empty-state">未提供用于「以图捞漏」的种子素材</div>';
    return;
  }
  body.innerHTML = '<div class="empty-state">正在按本机 Apple Vision 特征搜索相似素材…</div>';
  try {
    const res = await api('/api/v1/assets/similar-rescue', {
      method: 'POST',
      body: {
        source_id: state.currentSourceId,
        seed_asset_ids: seedIds,
        limit: 80,
        min_similarity: 0.78,
        include_statuses: ['review', 'filtered', 'pending'],
      },
    });
    if (seq !== rescueSeq) return;
    rescueMeta.seedsCount = Number(res?.seeds_count || 0);
    rescueMeta.engine = res?.engine || '';
    rescueMatches = Array.isArray(res?.matches) ? res.matches : [];
    renderSimilarRescue();
  } catch (err) {
    if (seq !== rescueSeq) return;
    if (body) body.innerHTML = `<div class="empty-state">搜索相似素材失败：${escapeHtml(err.message || String(err))}</div>`;
    rescueApplyAllState();
  }
}

function renderSimilarRescue() {
  const body = document.getElementById('similarRescueBody');
  if (!body) return;
  rescueApplyAllState();
  if (!rescueMatches.length) {
    const hint = rescueMeta.seedsCount === 0
      ? '这些种子素材尚未生成 Apple Vision 特征向量。请等待后台索引完成（或点击左侧「重建索引」）后再试。'
      : '没有找到相似度达到阈值的待复核 / 已过滤 / 待处理素材，说明当前筛选覆盖较完整。';
    body.innerHTML = `<div class="empty-state">${escapeHtml(hint)}</div>`;
    return;
  }
  const engineLabel = rescueMeta.engine === 'siglip2' ? 'SigLIP 2 图文向量' : (rescueMeta.engine === 'vision' ? 'Apple Vision 特征' : '');
  const engineHint = engineLabel ? `匹配引擎：${engineLabel}。` : '';
  body.innerHTML = `
    <div class="rescue-summary muted">${engineHint}按视觉相似度从高到低排列；确认漏筛的素材可标记为保留，也可点击缩略图进入预览。</div>
    <div class="rescue-list">
      ${rescueMatches.map((m) => {
        const id = Number(m.asset_id);
        const sim = Number(m.similarity || 0);
        const simPct = Math.max(0, Math.min(100, sim * 100)).toFixed(1);
        const score = m.match_score === null || m.match_score === undefined ? '—' : String(m.match_score);
        const ocr = String(m.ocr_text || '').trim();
        const people = Number(m.person_count || 0);
        return `<div class="rescue-card" data-rescue-card="${id}">
          <button class="rescue-thumb" data-rescue-preview="${id}" type="button" title="打开预览">
            <img src="${escapeHtml(withToken(`/api/v1/assets/${id}/thumb`))}" alt="${escapeHtml(m.filename || '缩略图')}" loading="lazy">
            <span class="rescue-sim-badge">${simPct}%</span>
          </button>
          <div class="rescue-info">
            <strong title="${escapeHtml(m.filename || '')}">${escapeHtml(m.filename || `#${id}`)}</strong>
            <div class="rescue-meta">
              ${badgeForStatus(m.status || 'pending')}
              <span>相似度 ${simPct}%</span>
              <span>匹配分 ${escapeHtml(score)}</span>
              ${people > 0 ? `<span>人物 ${people}</span>` : ''}
            </div>
            ${ocr ? `<div class="rescue-ocr" title="${escapeHtml(ocr)}">OCR：${escapeHtml(ocr.slice(0, 120))}</div>` : ''}
          </div>
          <div class="rescue-actions">
            <button class="btn btn-mini" data-rescue-preview="${id}" type="button">预览</button>
            <button class="btn btn-mini btn-primary" data-rescue-keep="${id}" type="button">标为保留</button>
          </div>
        </div>`;
      }).join('')}
    </div>`;
}

async function keepRescueAsset(assetId, btn) {
  const rs = currentRuleSet();
  if (!rs?.id) return toast('当前筛选规则尚未生效', 'warn');
  const id = Number(assetId);
  if (!id) return;
  if (btn) btn.disabled = true;
  try {
    const res = await api(`/api/v1/assets/${id}/override`, {
      method: 'POST',
      body: { status: 'kept', reason: 'similar_rescue', rule_set_id: rs.id },
    });
    const decision = res?.decision || null;
    if (decision) {
      applyDecisionToGallery(id, decision);
      emit('gallery-decision-updated', { assetId: id, decision });
    }
    rescueMatches = rescueMatches.filter((m) => Number(m.asset_id) !== id);
    const card = document.querySelector(`#similarRescueBody [data-rescue-card="${id}"]`);
    if (card) card.remove();
    rescueApplyAllState();
    if (!rescueMatches.length) renderSimilarRescue();
    refreshInPlace();
    scheduleCalibrationPreview();
    toast('已标记为保留', 'success');
  } catch (err) {
    if (btn) btn.disabled = false;
    toast(`标记保留失败: ${err.message}`, 'error');
  }
}

async function applyAllRescueKept() {
  if (rescueBusy) return;
  const rs = currentRuleSet();
  if (!rs?.id) return toast('当前筛选规则尚未生效', 'warn');
  const ids = rescueMatches.map((m) => Number(m.asset_id)).filter((id) => Number.isInteger(id) && id > 0);
  if (!ids.length) return;
  rescueBusy = true;
  rescueApplyAllState();
  try {
    const res = await api('/api/v1/assets/batch-override', {
      method: 'POST',
      body: { asset_ids: ids, status: 'kept', reason: 'similar_rescue', rule_set_id: rs.id },
    });
    if (res?.counts) state.gallery.counts = normalizeCounts(res.counts);
    const updated = Array.isArray(res?.asset_ids) ? res.asset_ids : ids;
    for (const id of updated) applyDecisionToGallery(Number(id), { status: 'kept', manual_override: true });
    const count = Number(res?.updated ?? ids.length);
    rescueMatches = [];
    const body = document.getElementById('similarRescueBody');
    if (body) body.innerHTML = `<div class="empty-state">已将 ${count} 个相似素材标记为「已保留」。</div>`;
    await refreshInPlace();
    scheduleCalibrationPreview();
    toast(`已批量保留 ${count} 个相似素材`, 'success');
  } catch (err) {
    toast(`批量保留失败: ${err.message}`, 'error');
  } finally {
    rescueBusy = false;
    rescueApplyAllState();
  }
}

async function batchTrash() {
  const src = currentSource();
  if (!src || !state.selected.size) return toast('请先选择素材', 'warn');
  const ids = [...state.selected];
  const ok = await confirmAction('批量移入隔离区', `确定将 ${ids.length} 个素材移入隔离区吗？可在清理中心恢复。`, '移入隔离区');
  if (!ok) return;
  try {
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/trash`, {
      method: 'POST',
      body: { asset_ids: ids, reason: 'batch_cleanup' },
    });
    const okCount = (res?.results || []).filter((r) => r.ok).length;
    toast(`已移入隔离区 ${okCount}/${ids.length} 项`, 'success');
    state.selected.clear();
    state.lastSelectedAssetId = null;
    commitSelection();
    await refreshInPlace();
  } catch (err) {
    toast(`移入隔离区失败: ${err.message}`, 'error');
  }
}

async function batchIntents() {
  const src = currentSource();
  if (!src || !state.selected.size) return toast('请先选择素材', 'warn');
  const ids = [...state.selected];
  const items = ids.map((id) => {
    const asset = state.gallery.items.find((a) => a.id === id);
    return { asset_id: id, reason: 'batch_cleanup', match_score: asset?.match_score ?? undefined };
  });
  try {
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/delete-intents`, {
      method: 'POST',
      body: { items },
    });
    toast(`已加入手机待删队列 ${res?.created ?? ids.length} 项，请在手机端确认删除`, 'success');
    state.selected.clear();
    state.lastSelectedAssetId = null;
    commitSelection();
    emit('cleanup-refresh');
    await refreshInPlace();
  } catch (err) {
    toast(`加入待删队列失败: ${err.message}`, 'error');
  }
}

function applyCheckFilter() {
  const nameEl = document.getElementById('checkFilterName');
  const minEl = document.getElementById('checkFilterMin');
  const name = nameEl?.value || '';
  const min = minEl?.value?.trim() || '';
  if (name && min !== '' && !Number.isFinite(Number(min))) {
    return toast('最低分需为数字', 'warn');
  }
  state.gallery.checkName = name;
  state.gallery.checkMin = min;
  renderCheckFilterState();
  loadAssets();
}

function initSentinelObserver() {
  const area = document.getElementById('galleryArea');
  const sentinel = document.getElementById('gallerySentinel');
  if (!area || !sentinel || typeof IntersectionObserver === 'undefined') return;
  if (sentinelObserver) sentinelObserver.disconnect();
  sentinelObserver = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      if (entry.isIntersecting && !state.gallery.error) {
        loadMoreAssets();
      }
    }
  }, { root: area, rootMargin: '260px 0px' });
  sentinelObserver.observe(sentinel);
}

function calibrationStatusLabel(status) {
  return ({ kept: '已保留', review: '待复核', filtered: '已过滤', pending: '待处理', error: '错误' })[status] || status || '待处理';
}

function calibrationPreviewKey() {
  const src = currentSource();
  const rs = currentRuleSet();
  if (!src || !rs) return '';
  const p = calibrationPreview;
  return `${src.id}|${rs.signature}|${Number(p?.manual_kept_count || 0) + Number(p?.manual_filtered_count || 0)}`;
}

function calibrationIsCurrent() {
  if (!calibrationPreview || !calibrationContext) return false;
  const src = currentSource();
  const rs = currentRuleSet();
  return Boolean(src && rs && calibrationContext.sourceId === src.id && calibrationContext.signature === rs.signature);
}

export function scheduleCalibrationPreview(delay = 250) {
  if (calibrationTimer) {
    clearTimeout(calibrationTimer);
    calibrationTimer = null;
  }
  if (delay <= 0) {
    fetchCalibrationPreview().catch(() => {});
    return;
  }
  calibrationTimer = setTimeout(() => {
    calibrationTimer = null;
    fetchCalibrationPreview().catch(() => {});
  }, delay);
}

async function fetchCalibrationPreview() {
  const src = currentSource();
  const rs = currentRuleSet();
  if (!src || !rs?.id || !rs?.signature) {
    calibrationPreview = null;
    calibrationContext = null;
    renderCalibrationBanner();
    return;
  }
  const seq = ++calibrationSeq;
  const sourceId = src.id;
  const sig = rs.signature;
  try {
    const preview = await api('/api/v1/active-rule/calibration/preview', {
      method: 'POST',
      body: { source_id: sourceId },
    });
    if (seq !== calibrationSeq) return;
    calibrationPreview = preview;
    calibrationContext = { sourceId, signature: sig };
    renderCalibrationBanner();
  } catch {
    if (seq !== calibrationSeq) return;
    calibrationPreview = null;
    calibrationContext = null;
    renderCalibrationBanner();
  }
}

function renderCalibrationBanner() {
  const banner = document.getElementById('calibrationBanner');
  if (!banner) return;
  const p = calibrationPreview;
  if (!calibrationIsCurrent() || !p?.ready || !(Number(p.changed_total) > 0)) {
    banner.classList.add('hidden');
    return;
  }
  const key = calibrationPreviewKey();
  if (state.calibrationDismissedKey && state.calibrationDismissedKey === key) {
    banner.classList.add('hidden');
    return;
  }
  const summary = document.getElementById('calibrationBannerSummary');
  if (summary) summary.textContent = p.summary || '根据人工校正自动优化检测项权重';
  const meta = document.getElementById('calibrationBannerMeta');
  if (meta) meta.textContent = `预计可自动重新归类其余 ${Number(p.changed_total || 0)} 张素材`;
  banner.classList.remove('hidden');
}

function renderCalibrationPreviewModal() {
  const body = document.getElementById('calibrationPreviewBody');
  if (!body) return;
  const p = calibrationPreview;
  if (!calibrationIsCurrent() || !p?.ready) {
    body.innerHTML = '<p class="muted">暂无可用校准建议。</p>';
    return;
  }
  const pills = Object.entries(p.transitions || {}).length
    ? Object.entries(p.transitions || {}).map(([key, n]) => {
      const label = String(key).split('->').map((part) => calibrationStatusLabel(part.trim())).join(' → ');
      return `<span class="transition-pill" title="${escapeHtml(key)}">${escapeHtml(label)} ×${Number(n) || 0}</span>`;
    }).join('')
    : '<span class="muted">预计状态无变化</span>';
  const samples = (Array.isArray(p.sample_changes) ? p.sample_changes : []).map((sc) => {
    const name = sc.filename || `#${sc.asset_id}`;
    const thumb = withToken(`/api/v1/assets/${sc.asset_id}/thumb`);
    return `<div class="calibration-sample-card">
      <img src="${escapeHtml(thumb)}" alt="${escapeHtml(name)}" loading="lazy">
      <div class="calibration-sample-info">
        <strong title="${escapeHtml(name)}">${escapeHtml(name)}</strong>
        <div class="calibration-sample-status">
          <span class="badge badge-${escapeHtml(sc.old_status || 'pending')}">${escapeHtml(calibrationStatusLabel(sc.old_status))}</span>
          <span>→</span>
          <span class="badge badge-${escapeHtml(sc.new_status || 'pending')}">${escapeHtml(calibrationStatusLabel(sc.new_status))}</span>
        </div>
        <span>分数 ${Number(sc.old_score) || 0} → ${Number(sc.new_score) || 0}${sc.new_reason_tag ? ` · ${escapeHtml(sc.new_reason_tag)}` : ''}</span>
        <span>${sc.media_type === 'video' ? '视频' : '图片'}</span>
      </div>
    </div>`;
  }).join('');
  body.innerHTML = `
    <p class="calibration-summary">${escapeHtml(p.summary || '')}</p>
    <div class="calibration-metrics">
      <span>人工保留 ${Number(p.manual_kept_count || 0)} 项</span>
      <span>人工过滤 ${Number(p.manual_filtered_count || 0)} 项</span>
      <span>预计重新归类 ${Number(p.changed_total || 0)} 项</span>
    </div>
    <div class="transition-pills">${pills}</div>
    ${samples ? `<div class="calibration-samples">${samples}</div>` : '<div class="muted">暂无示例素材</div>'}`;
}

function openCalibrationPreviewModal() {
  if (!calibrationIsCurrent() || !calibrationPreview?.ready) return;
  renderCalibrationPreviewModal();
  document.getElementById('calibrationPreviewModal')?.classList.remove('hidden');
}

function emitRuleReplaced(rule) {
  if (!rule) return;
  state.activeRule = rule;
  emit('active-rule-replaced', rule);
  emit('ruleset-rerouted', rule);
}

async function applyCalibrationFromBanner() {
  const src = currentSource();
  if (!src || calibrationApplyBusy || !calibrationIsCurrent() || !calibrationPreview?.ready) return;
  calibrationApplyBusy = true;
  const btns = [...document.querySelectorAll('#calibrationApplyBtn, #calibrationPreviewConfirmBtn')];
  btns.forEach((b) => { b.disabled = true; });
  try {
    const res = await api('/api/v1/active-rule/calibration/apply', {
      method: 'POST',
      body: { source_id: src.id },
    });
    if (res?.rule_set) emitRuleReplaced(res.rule_set);
    document.getElementById('calibrationPreviewModal')?.classList.add('hidden');
    calibrationPreview = null;
    calibrationContext = null;
    calibrationSeq++;
    state.calibrationDismissedKey = '';
    renderCalibrationBanner();
    const changed = res?.changed_total != null ? `，自动重新归类 ${Number(res.changed_total)} 张素材` : '';
    toast(`已应用自动校准${changed}`, 'success');
  } catch (err) {
    toast(`应用自动校准失败: ${err.message}`, 'error');
  } finally {
    calibrationApplyBusy = false;
    btns.forEach((b) => { b.disabled = false; });
  }
}

async function resetActiveCalibration() {
  const src = currentSource();
  if (!src || calibrationApplyBusy) return;
  calibrationApplyBusy = true;
  const btn = document.getElementById('resetCalibrationRuleBtn');
  if (btn) btn.disabled = true;
  try {
    const res = await api('/api/v1/active-rule/calibration/reset', {
      method: 'POST',
      body: { source_id: src.id },
    });
    if (res?.rule_set) emitRuleReplaced(res.rule_set);
    calibrationPreview = null;
    calibrationContext = null;
    calibrationSeq++;
    state.calibrationDismissedKey = '';
    renderCalibrationBanner();
    toast('已重置自动校准，恢复基础分流规则', 'success');
  } catch (err) {
    toast(`重置自动校准失败: ${err.message}`, 'error');
  } finally {
    calibrationApplyBusy = false;
    if (btn) btn.disabled = false;
  }
}

export function initGallery() {
  document.getElementById('calibrationPreviewBtn')?.addEventListener('click', openCalibrationPreviewModal);
  document.getElementById('calibrationApplyBtn')?.addEventListener('click', () => { applyCalibrationFromBanner(); });
  document.getElementById('calibrationPreviewConfirmBtn')?.addEventListener('click', () => { applyCalibrationFromBanner(); });
  document.getElementById('calibrationDismissBtn')?.addEventListener('click', () => {
    const key = calibrationPreviewKey();
    if (key) state.calibrationDismissedKey = key;
    renderCalibrationBanner();
  });
  document.getElementById('resetCalibrationRuleBtn')?.addEventListener('click', () => { resetActiveCalibration(); });
  document.getElementById('statusTabs')?.addEventListener('click', (e) => {
    if (isScreeningLocked()) return;
    const btn = e.target.closest('[data-status]');
    if (!btn) return;
    state.gallery.statusTab = btn.dataset.status;
    state.selected.clear();
    state.lastSelectedAssetId = null;
    renderStatusTabs();
    loadAssets();
  });
  document.getElementById('gallerySearch')?.addEventListener('input', (e) => {
    if (isScreeningLocked()) return;
    clearTimeout(searchTimer);
    const val = e.target.value.trim();
    const g = state.gallery;
    if (g.semanticMode) {
      if (!val) {
        if (g.semanticActive) {
          g.semanticActive = false;
          g.semanticQuery = '';
          g.semanticLoading = false;
          g.semanticError = '';
          g.q = '';
          renderSemanticControls();
          loadAssets();
        } else {
          g.q = '';
          renderStreamStatus();
        }
        return;
      }
      searchTimer = setTimeout(() => {
        if (state.gallery.semanticMode) runSemanticSearch();
      }, 650);
      return;
    }
    searchTimer = setTimeout(() => {
      state.gallery.q = val;
      loadAssets();
    }, 300);
  });
  document.getElementById('gallerySearch')?.addEventListener('keydown', (e) => {
    if (isScreeningLocked()) return;
    if (e.key !== 'Enter' || !state.gallery.semanticMode) return;
    e.preventDefault();
    clearTimeout(searchTimer);
    runSemanticSearch();
  });
  document.getElementById('semanticSearchToggle')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    if (!state.embedStatus?.available) return toast('本地 SigLIP 2 图文向量尚不可用', 'warn');
    const g = state.gallery;
    const input = document.getElementById('gallerySearch');
    g.semanticMode = !g.semanticMode;
    if (!g.semanticMode) {
      g.semanticActive = false;
      g.semanticQuery = '';
      g.semanticLoading = false;
      g.semanticError = '';
      g.q = '';
      if (input) input.value = '';
      renderSemanticControls();
      loadAssets();
      return;
    }
    renderSemanticControls();
    if (input && input.value.trim()) {
      runSemanticSearch();
    } else {
      renderStreamStatus();
      renderAllCards();
    }
  });
  document.getElementById('gallerySort')?.addEventListener('change', (e) => {
    if (isScreeningLocked()) return;
    state.gallery.sort = e.target.value;
    loadAssets();
  });
  document.getElementById('viewFilterMenuBtn')?.addEventListener('click', (e) => {
    if (isScreeningLocked()) return;
    e.stopPropagation();
    const menu = document.getElementById('viewFilterMenu');
    const btn = document.getElementById('viewFilterMenuBtn');
    if (!menu) return;
    const open = menu.classList.contains('hidden');
    closeBatchMoreMenu();
    menu.classList.toggle('hidden', !open);
    if (btn) btn.setAttribute('aria-expanded', String(open));
  });
  document.getElementById('densityBtn')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    state.gallery.density = state.gallery.density === 'compact' ? 'normal' : 'compact';
    renderAllCards();
    closeViewFilterMenu();
  });
  document.getElementById('toggleCheckFilterBtn')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    checkFilterOpen = !checkFilterOpen;
    renderCheckFilterState();
    closeViewFilterMenu();
  });
  document.getElementById('batchMoreBtn')?.addEventListener('click', (e) => {
    e.stopPropagation();
    const menu = document.getElementById('batchMoreMenu');
    const btn = document.getElementById('batchMoreBtn');
    if (!menu) return;
    const open = menu.classList.contains('hidden');
    closeViewFilterMenu();
    menu.classList.toggle('hidden', !open);
    if (btn) btn.setAttribute('aria-expanded', String(open));
  });
  document.getElementById('batchMoreMenu')?.addEventListener('click', (e) => {
    if (e.target.closest('button')) closeBatchMoreMenu();
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest('.toolbar-view-wrap')) closeViewFilterMenu();
    if (!e.target.closest('.batch-more-wrap')) closeBatchMoreMenu();
  });
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Escape') return;
    closeViewFilterMenu();
    closeBatchMoreMenu();
  });
  document.getElementById('applyCheckFilterBtn')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    applyCheckFilter();
  });
  document.getElementById('clearCheckFilterBtn')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    const nameEl = document.getElementById('checkFilterName');
    const minEl = document.getElementById('checkFilterMin');
    if (nameEl) nameEl.value = '';
    if (minEl) minEl.value = '';
    state.gallery.checkName = '';
    state.gallery.checkMin = '';
    renderCheckFilterState();
    loadAssets();
  });
  document.getElementById('checkFilterName')?.addEventListener('change', () => {
    if (state.gallery.checkMin !== '') applyCheckFilter();
  });
  document.getElementById('checkFilterMin')?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') applyCheckFilter();
  });
  document.getElementById('galleryRetryBtn')?.addEventListener('click', () => {
    state.gallery.error = '';
    if (!state.gallery.items.length) loadAssets();
    else loadMoreAssets();
  });

  document.getElementById('batchModeBtn')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    toggleBatchMode();
  });
  document.getElementById('batchSelectLoadedBtn')?.addEventListener('click', selectAllLoaded);
  document.getElementById('batchInvertBtn')?.addEventListener('click', invertLoadedSelection);
  document.getElementById('clearSelectionBtn')?.addEventListener('click', clearSelection);
  document.getElementById('batchKeepBtn')?.addEventListener('click', () => batchOverride('kept'));
  document.getElementById('batchReviewBtn')?.addEventListener('click', () => batchOverride('review'));
  document.getElementById('batchFilterBtn')?.addEventListener('click', () => batchOverride('filtered'));
  document.getElementById('batchRescreenBtn')?.addEventListener('click', batchRescreen);
  document.getElementById('batchRescueSimilarBtn')?.addEventListener('click', batchRescueSimilar);
  document.getElementById('batchUpgradeRescreenBtn')?.addEventListener('click', batchUpgradeRescreen);
  document.getElementById('batchTrashBtn')?.addEventListener('click', batchTrash);
  document.getElementById('batchIntentBtn')?.addEventListener('click', batchIntents);

  document.getElementById('similarRescueBody')?.addEventListener('click', (e) => {
    const keepBtn = e.target.closest('[data-rescue-keep]');
    if (keepBtn) {
      keepRescueAsset(keepBtn.dataset.rescueKeep, keepBtn);
      return;
    }
    const previewBtn = e.target.closest('[data-rescue-preview]');
    if (previewBtn) {
      document.getElementById('similarRescueModal')?.classList.add('hidden');
      emit('open-preview', Number(previewBtn.dataset.rescuePreview));
    }
  });
  document.getElementById('similarRescueApplyAllBtn')?.addEventListener('click', applyAllRescueKept);

  const galleryArea = document.getElementById('galleryArea');
  galleryArea?.addEventListener('wheel', (e) => {
    if (isScreeningLocked()) {
      if (e.cancelable) e.preventDefault();
      return;
    }
    pauseFollowByUser();
  }, { passive: false });
  galleryArea?.addEventListener('touchmove', (e) => {
    if (isScreeningLocked()) {
      if (e.cancelable) e.preventDefault();
      return;
    }
    pauseFollowByUser();
  }, { passive: false });
  galleryArea?.addEventListener('scroll', () => {
    if (isScreeningLocked()) return;
    if (!followScreening || followPausedByUser || !isTaskRunning()) return;
    if (Date.now() < programmaticScrollUntil) return;
    pauseFollowByUser();
  }, { passive: true });
  document.getElementById('screeningFollowPill')?.addEventListener('click', () => {
    if (isScreeningLocked()) return;
    followPausedByUser = false;
    setScreeningFollowPillVisible(false);
    const latest = latestEvaluatingAssetId || Array.from(evaluatingIds).slice(-1)[0] || null;
    if (latest) {
      lastFollowScrollAt = 0;
      followActiveCard(latest, { force: true });
    }
  });

  document.getElementById('galleryGrid')?.addEventListener('click', (e) => {
    if (isScreeningLocked()) {
      e.preventDefault();
      return;
    }
    const checkWrap = e.target.closest('.asset-check');
    if (checkWrap) {
      e.stopPropagation();
      const box = checkWrap.querySelector('[data-select-asset]');
      if (!box) return;
      const id = Number(box.dataset.selectAsset);
      const isDirectInput = e.target === box;
      if (!isDirectInput) e.preventDefault();
      const shouldSelect = isDirectInput ? box.checked : !state.selected.has(id);
      handleSelectionClick(id, shouldSelect, e.shiftKey);
      return;
    }
    const card = e.target.closest('[data-asset-id]');
    if (!card) return;
    const id = Number(card.dataset.assetId);
    if (state.batchMode) {
      e.preventDefault();
      handleSelectionClick(id, !state.selected.has(id), e.shiftKey);
      return;
    }
    emit('open-preview', id);
  });

  on('preview-closed', (payload) => {
    if (payload?.overridden && state.gallery.statusTab !== 'all') {
      refreshInPlace();
    }
  });
  on('refresh-assets', () => refreshInPlace());
  on('scope-changed', () => loadAssets());
  on('source-changed', () => {
    clearAllLiveAnimations();
    syncScreeningLock();
    rescueSeq++;
    rescueMatches = [];
    document.getElementById('similarRescueModal')?.classList.add('hidden');
    renderSemanticControls();
    renderBatchButtons();
    updateCheckFilterOptions();
    calibrationPreview = null;
    calibrationContext = null;
    calibrationSeq++;
    renderCalibrationBanner();
    scheduleCalibrationPreview(0);
    loadAssets();
  });
  on('ruleset-changed', () => {
    updateCheckFilterOptions();
    calibrationPreview = null;
    calibrationContext = null;
    calibrationSeq++;
    renderCalibrationBanner();
    scheduleCalibrationPreview(0);
    loadAssets();
  });
  on('ruleset-rerouted', () => {
    updateCheckFilterOptions();
    refreshInPlace();
  });
  on('selection-changed', renderSelectionState);
  on('render-sources', renderBatchButtons);
  on('embed-status-changed', (st) => {
    renderSemanticControls();
    if (!st?.available && state.gallery.semanticMode) {
      const g = state.gallery;
      const wasSemantic = g.semanticActive || g.items.some((a) => a.semantic_score !== undefined);
      g.semanticMode = false;
      g.semanticActive = false;
      g.semanticQuery = '';
      g.semanticLoading = false;
      g.semanticError = '';
      g.q = '';
      const input = document.getElementById('gallerySearch');
      if (input) input.value = '';
      renderSemanticControls();
      if (wasSemantic) loadAssets();
    }
  });
  on('task-screening-started', applyScreeningStarted);
  on('sse-evaluating', applySseEvaluating);
  on('task-state-changed', () => syncScreeningLock());
  on('task-status-changed', (task) => {
    const status = task?.status || '';
    if (status === 'running' || status === 'queued') {
      syncScreeningLock();
      return;
    }
    clearAllLiveAnimations();
    syncScreeningLock();
  });
  on('sse-decision', (evt) => {
    const data = evt?.data && !evt?.decision ? evt.data : evt;
    const decision = data?.decision || evt?.decision || null;
    const id = Number(data?.asset_id ?? evt?.asset_id ?? decision?.asset_id ?? 0);
    if (!id || !decision) return;
    if (evt?.source_id && evt.source_id !== state.currentSourceId) return;
    applyDecisionToGallery(id, decision);
  });
  on('decisions-batch-updated', (payload) => {
    const p = payload?.data && !payload?.asset_ids ? payload.data : (payload || {});
    if (p.source_id && p.source_id !== state.currentSourceId) return;
    if (!Array.isArray(p.asset_ids)) return;
    applyBatchStatusToGallery(p.asset_ids, p.status);
  });
  on('gallery-decision-updated', (payload) => {
    if (!payload) return;
    applyDecisionToGallery(payload.assetId ?? payload.asset_id, payload.decision);
  });

  initSentinelObserver();
  renderCheckFilterState();
  renderSemanticControls();
  renderBatchButtons();
  renderStreamStatus();
  renderSelectionState();
  syncScreeningLock();
}
