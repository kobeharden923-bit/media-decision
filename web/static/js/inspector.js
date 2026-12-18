import { api, withToken, escapeHtml, formatBytes, formatDuration, formatTime } from './api.js';
import { state, emit, on, currentRuleSet, toast } from './state.js';

let detailSeq = 0;
let slideshowTimer = null;
let slideshowPlaying = false;
let requestTimer = null;
let requestPending = false;
let requestId = null;
let requestAssetId = null;
let requestMessage = '';
let requestMessageIsErr = false;
let lightboxFrames = [];
let lightboxIndex = 0;
let lightboxMetaPrefix = '';

const MEDIA_REQUEST_TIMEOUT_MS = 25000;
const MOBILE_MEDIA_FAIL_MSG = '手机未响应，请打开手机端 Decision Studio 并保持同一局域网，或先使用关键帧连播';

function badgeClass(status) {
  return ['kept', 'review', 'filtered', 'pending', 'error'].includes(status) ? `badge-${status}` : 'badge-muted';
}
function statusLabel(status) {
  return ({ kept: '已保留', review: '待复核', filtered: '已过滤', pending: '待处理', error: '错误' })[status] || status || '未评估';
}

function clearSlideshowTimer() {
  if (slideshowTimer) {
    clearInterval(slideshowTimer);
    slideshowTimer = null;
  }
  slideshowPlaying = false;
}

function clearRequestTimer() {
  if (requestTimer) {
    clearTimeout(requestTimer);
    requestTimer = null;
  }
}

function clearInspectorTimers() {
  clearSlideshowTimer();
  clearRequestTimer();
}

function resetRequestState() {
  clearRequestTimer();
  requestPending = false;
  requestId = null;
  requestAssetId = null;
  requestMessage = '';
  requestMessageIsErr = false;
}

function sourceKindOf(asset) {
  return state.sources.find((s) => s.id === asset?.source_id)?.kind || 'local';
}
function isMobileAsset(asset) {
  return sourceKindOf(asset) === 'mobile';
}
function isLightboxOpen() {
  const modal = document.getElementById('imageLightboxModal');
  return !!modal && !modal.classList.contains('hidden');
}
function closeImageLightbox() {
  document.getElementById('imageLightboxModal')?.classList.add('hidden');
  lightboxFrames = [];
  lightboxIndex = 0;
}

function updateLightboxView() {
  const modal = document.getElementById('imageLightboxModal');
  if (!modal || modal.classList.contains('hidden')) return;
  const img = document.getElementById('imageLightboxImg');
  const prev = document.getElementById('imageLightboxPrev');
  const next = document.getElementById('imageLightboxNext');
  if (!lightboxFrames.length) {
    closeImageLightbox();
    return;
  }
  lightboxIndex = ((lightboxIndex % lightboxFrames.length) + lightboxFrames.length) % lightboxFrames.length;
  if (img) img.src = lightboxFrames[lightboxIndex];
  const multiple = lightboxFrames.length > 1;
  prev?.classList.toggle('hidden', !multiple);
  next?.classList.toggle('hidden', !multiple);
  const title = document.getElementById('imageLightboxTitle');
  const meta = document.getElementById('imageLightboxMeta');
  const asset = state.currentAsset;
  if (title) title.textContent = asset?.filename || '预览';
  if (meta) {
    const frameInfo = multiple ? `关键帧 ${lightboxIndex + 1}/${lightboxFrames.length}` : '';
    meta.textContent = [frameInfo, lightboxMetaPrefix].filter(Boolean).join(' · ');
  }
}

function openImageLightbox(frames, index, metaPrefix = '') {
  const list = (frames || []).filter(Boolean);
  if (!list.length) return;
  lightboxFrames = list;
  lightboxIndex = Math.max(0, Math.min(list.length - 1, Number(index) || 0));
  lightboxMetaPrefix = metaPrefix;
  const modal = document.getElementById('imageLightboxModal');
  if (!modal) return;
  modal.classList.remove('hidden');
  updateLightboxView();
}

function stepLightbox(delta) {
  if (!isLightboxOpen() || lightboxFrames.length <= 1) return;
  lightboxIndex += delta;
  updateLightboxView();
}

function openCurrentPreviewLightbox() {
  const asset = state.currentAsset;
  if (!asset) return;
  const frames = state.inspectorFrames || [];
  const idx = Math.min(Math.max(0, state.inspectorPreviewIndex), Math.max(0, frames.length - 1));
  if (asset.media_type !== 'video') {
    if (isMobileAsset(asset)) {
      const src = frames[0] || withToken(`/api/v1/assets/${asset.id}/thumb`);
      openImageLightbox([src], 0, asset.rel_path || '');
    } else {
      openImageLightbox([withToken(`/api/v1/assets/${asset.id}/media`)], 0, asset.rel_path || '');
    }
    return;
  }
  const showingFrame = state.inspectorPreviewOverride || (isMobileAsset(asset) && !asset.media_cached);
  if (!showingFrame || !frames.length) return;
  openImageLightbox(frames, idx, asset.rel_path || '');
}

function videoSrcFor(asset) {
  if (isMobileAsset(asset)) {
    const v = encodeURIComponent(asset.preview_key || asset.fingerprint || '1');
    return withToken(`/api/v1/assets/${asset.id}/media?v=${v}`);
  }
  return withToken(`/api/v1/assets/${asset.id}/media`);
}

function renderPreviewMarkup(asset, frames, idx, override) {
  const isVideo = asset.media_type === 'video';
  const isMobile = isMobileAsset(asset);
  if (!isVideo) {
    if (isMobile) {
      const src = frames[idx] || frames[0] || withToken(`/api/v1/assets/${asset.id}/thumb`);
      return `<img src="${escapeHtml(src)}" alt="手机预览帧">`;
    }
    return `<img src="${withToken(`/api/v1/assets/${asset.id}/media`)}" alt="${escapeHtml(asset.filename)}" onerror="this.style.display='none';this.parentElement.innerHTML='<div class=&quot;placeholder&quot;>无法加载预览</div>'">`;
  }
  if (isMobile && !asset.media_cached) {
    if (frames.length) {
      return `<img src="${escapeHtml(frames[idx] || frames[0])}" alt="手机视频关键帧">`;
    }
    return `<div class="placeholder">手机源尚未缓存原视频，也暂无预览帧</div>`;
  }
  if (override && frames[idx]) {
    return `<img src="${escapeHtml(frames[idx])}" alt="关键帧预览">`;
  }
  return `<video controls preload="metadata" src="${videoSrcFor(asset)}"></video>`;
}

function renderMobileUncachedControls(asset, frames, idx) {
  const isMobile = isMobileAsset(asset);
  if (asset.media_type !== 'video' || !isMobile || asset.media_cached) return '';
  const hint = requestMessage
    ? `<div class="media-hint${requestMessageIsErr ? ' err' : ''}">${escapeHtml(requestMessage)}</div>`
    : '';
  const requestLabel = requestPending ? '正在等待手机传输原视频…' : '▶ 从手机拉取原视频播放';
  let slideshow = '';
  if (frames.length > 1) {
    slideshow = `<div class="slideshow-controls">
      <button class="btn btn-mini" data-slideshow-toggle type="button">${slideshowPlaying ? '⏸ 暂停' : '▶ 关键帧连播'}</button>
      <button class="btn btn-mini" data-frame-step="-1" type="button" title="上一帧">‹</button>
      <span class="frame-counter">${idx + 1} / ${frames.length}</span>
      <button class="btn btn-mini" data-frame-step="1" type="button" title="下一帧">›</button>
    </div>`;
  }
  return `<div class="mobile-video-controls">
    <button id="requestMediaBtn" class="btn btn-primary btn-mini" data-request-media type="button" ${requestPending ? 'disabled' : ''}>${requestLabel}</button>
    ${hint}
    ${slideshow}
  </div>`;
}

function renderInspector(opts = {}) {
  const preserveTimers = !!opts.preserveTimers;
  if (!preserveTimers) {
    clearInspectorTimers();
    if (requestPending) {
      requestPending = false;
      requestId = null;
      requestAssetId = null;
    }
  }
  const body = document.getElementById('inspectorBody');
  const badge = document.getElementById('inspectorStatusBadge');
  if (!body) return;
  const asset = state.currentAsset;
  if (!state.currentAssetId) {
    if (badge) { badge.textContent = '未选择'; badge.className = 'badge badge-muted'; }
    body.innerHTML = `<div class="empty-state">点击中间网格中的素材查看详情<br><small>快捷键：方向键切图 · 1 保留 · 2 复核 · 3 过滤</small></div>`;
    return;
  }
  if (!asset || asset.id !== state.currentAssetId) {
    if (badge) { badge.textContent = '加载中…'; badge.className = 'badge badge-muted'; }
    body.innerHTML = '<div class="empty-state">正在加载素材详情…</div>';
    return;
  }
  const rs = currentRuleSet();
  const status = asset.status || 'pending';
  if (badge) {
    badge.textContent = statusLabel(status) + (asset.manual_override ? ' · 人工' : '');
    badge.className = `badge ${badgeClass(status)}`;
  }
  const frames = state.inspectorFrames || [];
  const idx = Math.min(Math.max(0, state.inspectorPreviewIndex), Math.max(0, frames.length - 1));
  const override = !!state.inspectorPreviewOverride;
  const decision = asset.decision || null;
  const scores = decision?.scores || asset.scores || {};
  const checks = rs?.checks?.length ? rs.checks : Object.keys(scores).map((name) => ({ name, label: name, type: 'yesno' }));
  const seen = new Set();
  const scoreRows = [];
  for (const c of checks) {
    if (!c.name || seen.has(c.name)) continue;
    seen.add(c.name);
    const raw = Number(scores[c.name] ?? 0);
    const pct = Math.max(0, Math.min(100, c.type === 'score' ? raw * 25 : raw));
    const cls = c.name === 'matches_brief' ? ' primary' : c.type === 'exclude' ? ' exclude' : '';
    scoreRows.push(`<div class="score-row${cls}">
      <span>${escapeHtml(c.label || c.name)} <small class="muted">${escapeHtml(c.name)}</small></span>
      <b>${Number.isFinite(raw) ? raw.toFixed(c.type === 'score' ? 1 : 0) : '—'}${c.type === 'score' ? ' / 4' : ''}</b>
      <div class="score-bar"><div class="score-fill" style="width:${pct}%"></div></div>
    </div>`);
  }
  for (const [name, val] of Object.entries(scores)) {
    if (seen.has(name)) continue;
    const raw = Number(val ?? 0);
    scoreRows.push(`<div class="score-row">
      <span>${escapeHtml(name)}</span><b>${raw.toFixed(1)}</b>
      <div class="score-bar"><div class="score-fill" style="width:${Math.max(0, Math.min(100, raw))}%"></div></div>
    </div>`);
  }
  const rawText = decision?.raw_response
    ? (typeof decision.raw_response === 'string' ? decision.raw_response : JSON.stringify(decision.raw_response, null, 2))
    : (decision ? JSON.stringify(decision, null, 2) : '');
  let rawPretty = rawText;
  try { rawPretty = JSON.stringify(JSON.parse(rawText), null, 2); } catch { /* keep raw */ }

  const isVideo = asset.media_type === 'video';
  const showingFrame = override && frames.length > 0;
  const backButton = isVideo && showingFrame && !(isMobileAsset(asset) && !asset.media_cached)
    ? `<div class="preview-back-row"><button class="btn btn-mini" data-video-back type="button">返回视频播放</button></div>`
    : '';
  const framesStrip = isVideo && frames.length > 0
    ? `<div class="frames-strip" id="inspectorFramesStrip">${frames.map((f, i) =>
      `<img src="${f}" data-frame-idx="${i}" class="${i === idx && (override || (isMobileAsset(asset) && !asset.media_cached)) ? 'active' : ''}" alt="帧 ${i + 1}">`).join('')}</div>`
    : '';
  const mobileControls = renderMobileUncachedControls(asset, frames, idx);

  body.innerHTML = `
    <div class="inspector-title">
      <strong>${escapeHtml(asset.filename)}</strong>
      <small>${escapeHtml(asset.rel_path || asset.asset_key || '')}</small>
    </div>
    <div class="inspector-meta-grid">
      <div><span>大小</span>${formatBytes(asset.size)}</div>
      <div><span>类型</span>${asset.media_type === 'video' ? '视频' : '图片'}${asset.duration > 0 ? ` · ${formatDuration(asset.duration)}` : ''}</div>
      <div><span>分辨率</span>${asset.width && asset.height ? `${asset.width}×${asset.height}` : '—'}</div>
      <div><span>拍摄时间</span>${asset.taken_at ? formatTime(asset.taken_at) : '—'}</div>
      <div><span>匹配分</span>${asset.match_score ?? decision?.match_score ?? '—'}</div>
      <div><span>原因标签</span>${escapeHtml(asset.reason_tag || decision?.reason_tag || '—')}</div>
    </div>
    <div class="preview-box" id="inspectorPreviewBox">${renderPreviewMarkup(asset, frames, idx, override)}</div>
    ${backButton}
    ${mobileControls}
    ${framesStrip}
    <div class="override-row">
      <button class="btn btn-mini${status === 'kept' ? ' active' : ''}" data-override="kept" type="button">1 · 保留</button>
      <button class="btn btn-mini${status === 'review' ? ' active' : ''}" data-override="review" type="button">2 · 复核</button>
      <button class="btn btn-mini${status === 'filtered' ? ' active' : ''}" data-override="filtered" type="button">3 · 过滤</button>
    </div>
    <div class="stats-line">
      <span>耗时 ${decision?.latency_ms ?? asset.latency_ms ?? 0} ms</span>
      ${asset.manual_override ? '<span>人工覆盖</span>' : ''}
      ${asset.error_msg || decision?.error_msg ? `<span>错误: ${escapeHtml(asset.error_msg || decision.error_msg)}</span>` : ''}
    </div>
    <div class="scores-list">${scoreRows.length ? scoreRows.join('') : '<div class="empty-state">暂无检测项评分</div>'}</div>
    <details class="raw-details">
      <summary>Raw Decision JSON</summary>
      <pre>${escapeHtml(rawPretty || '暂无决策原始响应')}</pre>
    </details>`;
}

async function loadAssetDetail(id) {
  const seq = ++detailSeq;
  clearInspectorTimers();
  resetRequestState();
  closeImageLightbox();
  if (!id) {
    state.currentAsset = null;
    state.currentAssetId = null;
    state.inspectorFrames = [];
    renderInspector({ preserveTimers: true });
    return;
  }
  state.currentAssetId = id;
  state.currentAsset = null;
  state.inspectorFrames = [];
  state.inspectorPreviewIndex = 0;
  state.inspectorPreviewOverride = false;
  renderInspector({ preserveTimers: true });
  const rs = currentRuleSet();
  try {
    const asset = await api(`/api/v1/assets/${id}${rs?.id ? `?rule_set_id=${encodeURIComponent(rs.id)}` : ''}`);
    if (seq !== detailSeq) return;
    state.currentAsset = asset;
    renderInspector({ preserveTimers: true });
  } catch (err) {
    if (seq !== detailSeq) return;
    toast(`加载素材详情失败: ${err.message}`, 'error');
    renderInspector({ preserveTimers: true });
  }
  try {
    const framesRes = await api(`/api/v1/assets/${id}/frames`);
    if (seq !== detailSeq) return;
    state.inspectorFrames = Array.isArray(framesRes?.frames) ? framesRes.frames : [];
    if (state.currentAsset && framesRes?.duration > 0 && !state.currentAsset.duration) {
      state.currentAsset.duration = framesRes.duration;
    }
    renderInspector({ preserveTimers: true });
  } catch {
    if (seq !== detailSeq) return;
    state.inspectorFrames = [];
    renderInspector({ preserveTimers: true });
  }
}

async function overrideCurrent(status) {
  const asset = state.currentAsset;
  if (!asset) return;
  const rs = currentRuleSet();
  if (!rs?.id) return toast('请先保存规则模板', 'warn');
  try {
    await api(`/api/v1/assets/${asset.id}/override`, {
      method: 'POST',
      body: { status, reason: 'manual', rule_set_id: rs.id },
    });
    toast(`已标记为「${statusLabel(status)}」`, 'success');
    await loadAssetDetail(asset.id);
    emit('refresh-assets');
  } catch (err) {
    toast(`人工覆盖失败: ${err.message}`, 'error');
  }
}

function startSlideshow() {
  const frames = state.inspectorFrames || [];
  if (frames.length <= 1) return;
  clearSlideshowTimer();
  slideshowPlaying = true;
  slideshowTimer = setInterval(() => {
    if (!state.currentAssetId) {
      clearSlideshowTimer();
      return;
    }
    const len = (state.inspectorFrames || []).length;
    if (len <= 1) {
      clearSlideshowTimer();
      return;
    }
    state.inspectorPreviewIndex = (state.inspectorPreviewIndex + 1) % len;
    state.inspectorPreviewOverride = true;
    renderInspector({ preserveTimers: true });
  }, 700);
  renderInspector({ preserveTimers: true });
}

function toggleSlideshow() {
  if (slideshowPlaying) {
    clearSlideshowTimer();
    renderInspector({ preserveTimers: true });
  } else {
    startSlideshow();
  }
}

function stepFrame(delta) {
  const frames = state.inspectorFrames || [];
  if (frames.length <= 0) return;
  const len = frames.length;
  state.inspectorPreviewIndex = ((state.inspectorPreviewIndex + delta) % len + len) % len;
  state.inspectorPreviewOverride = true;
  renderInspector({ preserveTimers: true });
}

async function requestMediaForCurrent() {
  const asset = state.currentAsset;
  if (!asset || asset.media_type !== 'video') return;
  const id = asset.id;
  requestPending = true;
  requestAssetId = id;
  requestId = null;
  requestMessage = '';
  requestMessageIsErr = false;
  clearRequestTimer();
  requestTimer = setTimeout(() => {
    requestTimer = null;
    if (requestAssetId !== id || state.currentAssetId !== id) return;
    requestPending = false;
    requestMessage = MOBILE_MEDIA_FAIL_MSG;
    requestMessageIsErr = true;
    renderInspector({ preserveTimers: true });
  }, MEDIA_REQUEST_TIMEOUT_MS);
  renderInspector({ preserveTimers: true });
  try {
    const res = await api(`/api/v1/assets/${id}/request-media`, { method: 'POST', body: {} });
    if (state.currentAssetId !== id) return;
    if (res?.status === 'ready' || res?.cached) {
      resetRequestState();
      state.inspectorPreviewOverride = false;
      if (state.currentAsset) state.currentAsset.media_cached = true;
      renderInspector();
      return;
    }
    if (res?.status === 'requested') {
      requestId = res.request_id || null;
      renderInspector({ preserveTimers: true });
      return;
    }
    resetRequestState();
    renderInspector({ preserveTimers: true });
  } catch (err) {
    if (state.currentAssetId !== id) return;
    resetRequestState();
    requestMessage = `拉取原视频失败: ${err.message}`;
    requestMessageIsErr = true;
    renderInspector({ preserveTimers: true });
  }
}

function navigate(delta) {
  const items = state.gallery.items || [];
  if (!items.length) return;
  let idx = items.findIndex((a) => a.id === state.currentAssetId);
  if (idx < 0) idx = delta > 0 ? -1 : 0;
  let next = idx + delta;
  if (next < 0) next = items.length - 1;
  if (next >= items.length) next = 0;
  emit('select-asset', items[next].id);
}

function isEditableTarget(el) {
  if (!el) return false;
  const tag = el.tagName;
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
}

export function initInspector() {
  on('select-asset', (id) => {
    loadAssetDetail(id);
    emit('asset-focus-changed');
  });
  on('asset-focus-changed', () => renderInspector());
  on('sse-decision', (evt) => {
    const id = evt?.asset_id ?? evt?.decision?.asset_id;
    if (id && id === state.currentAssetId) loadAssetDetail(id);
  });
  on('ruleset-rerouted', () => {
    if (state.currentAssetId) loadAssetDetail(state.currentAssetId);
  });
  on('ruleset-changed', () => {
    if (state.currentAssetId) loadAssetDetail(state.currentAssetId);
  });
  on('asset-media-ready', (evt) => {
    const payload = evt && typeof evt.data === 'object' && evt.data ? evt.data : {};
    const id = Number(evt?.asset_id ?? payload.asset_id ?? 0);
    if (!id || id !== state.currentAssetId) return;
    resetRequestState();
    state.inspectorPreviewOverride = false;
    if (state.currentAsset) state.currentAsset.media_cached = true;
    renderInspector();
  });
  on('asset-media-failed', (evt) => {
    const payload = evt && typeof evt.data === 'object' && evt.data ? evt.data : {};
    const id = Number(evt?.asset_id ?? payload.asset_id ?? 0);
    if (!id || id !== state.currentAssetId) return;
    clearRequestTimer();
    requestPending = false;
    requestId = null;
    requestAssetId = id;
    const detail = typeof payload.error === 'string' ? payload.error.trim() : '';
    requestMessage = detail
      ? `原视频拉取失败：${detail}（可先使用关键帧连播）`
      : MOBILE_MEDIA_FAIL_MSG;
    requestMessageIsErr = true;
    renderInspector({ preserveTimers: true });
  });

  document.getElementById('inspectorBody')?.addEventListener('click', (e) => {
    const override = e.target.closest('[data-override]');
    if (override) {
      overrideCurrent(override.dataset.override);
      return;
    }
    if (e.target.closest('[data-request-media]')) {
      requestMediaForCurrent();
      return;
    }
    if (e.target.closest('[data-slideshow-toggle]')) {
      toggleSlideshow();
      return;
    }
    const stepBtn = e.target.closest('[data-frame-step]');
    if (stepBtn) {
      stepFrame(Number(stepBtn.dataset.frameStep) || 0);
      return;
    }
    if (e.target.closest('[data-video-back]')) {
      state.inspectorPreviewOverride = false;
      renderInspector({ preserveTimers: true });
      return;
    }
    const frame = e.target.closest('[data-frame-idx]');
    if (frame) {
      state.inspectorPreviewIndex = Number(frame.dataset.frameIdx) || 0;
      state.inspectorPreviewOverride = true;
      renderInspector({ preserveTimers: true });
      return;
    }
    const previewImg = e.target.closest('#inspectorPreviewBox img');
    if (previewImg) {
      openCurrentPreviewLightbox();
    }
  });

  document.getElementById('imageLightboxPrev')?.addEventListener('click', (e) => {
    e.stopPropagation();
    stepLightbox(-1);
  });
  document.getElementById('imageLightboxNext')?.addEventListener('click', (e) => {
    e.stopPropagation();
    stepLightbox(1);
  });

  document.addEventListener('keydown', (e) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (isLightboxOpen()) {
      if (e.key === 'Escape') { e.preventDefault(); closeImageLightbox(); return; }
      if (e.key === 'ArrowLeft') { e.preventDefault(); stepLightbox(-1); return; }
      if (e.key === 'ArrowRight') { e.preventDefault(); stepLightbox(1); return; }
      return;
    }
    if (document.querySelector('.modal:not(.hidden)')) return;
    if (isEditableTarget(e.target)) return;
    if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') { e.preventDefault(); navigate(-1); return; }
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') { e.preventDefault(); navigate(1); return; }
    if (e.key === '1') { e.preventDefault(); overrideCurrent('kept'); return; }
    if (e.key === '2') { e.preventDefault(); overrideCurrent('review'); return; }
    if (e.key === '3') { e.preventDefault(); overrideCurrent('filtered'); return; }
  });
}
