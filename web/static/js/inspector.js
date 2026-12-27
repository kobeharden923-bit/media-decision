import { api, withToken, escapeHtml, formatBytes, formatDuration, formatTime } from './api.js';
import { state, emit, on, currentRuleSet, toast } from './state.js';
import { loadMoreAssets, refreshInPlace, scheduleCalibrationPreview, openSimilarRescue } from './gallery.js';
import { deriveProvenance } from './provenance.js';

let detailSeq = 0;
let slideshowTimer = null;
let slideshowPlaying = false;
let streamImageFailed = false;
let videoFailed = false;
let overrideBusy = false;
let overriddenInPreview = false;
let mediaRetryToken = '';
let previewZoomScale = 1;
let previewZoomTx = 0;
let previewZoomTy = 0;
let previewZoomDrag = null;
let previewZoomAnimTimer = 0;

function $id(id) {
  return document.getElementById(id);
}

function badgeClass(status) {
  return ['kept', 'review', 'filtered', 'pending', 'error'].includes(status) ? `badge-${status}` : 'badge-muted';
}
function statusLabel(status) {
  return ({ kept: '已保留', review: '待复核', filtered: '已过滤', pending: '待处理', error: '错误' })[status] || status || '未评估';
}

function isPreviewOpen() {
  const modal = $id('previewModal');
  return !!modal && !modal.classList.contains('hidden');
}

function sourceFor(asset) {
  return state.sources.find((s) => s.id === asset?.source_id) || null;
}
function sourceKindOf(asset) {
  return sourceFor(asset)?.kind || 'local';
}
function isMobileAsset(asset) {
  return sourceKindOf(asset) === 'mobile';
}
function isStreamable(asset) {
  const src = sourceFor(asset);
  if (src?.kind === 'mobile') {
    if (typeof src.online === 'boolean') return src.online;
    return !!asset.stream_available;
  }
  if (src?.kind === 'local' || !src) {
    return asset.stream_available !== false;
  }
  return asset.stream_available !== false;
}

function clearSlideshowTimer() {
  if (slideshowTimer) {
    clearInterval(slideshowTimer);
    slideshowTimer = null;
  }
  slideshowPlaying = false;
}

function imageMediaSrc(asset) {
  const bust = mediaRetryToken ? `&_r=${encodeURIComponent(mediaRetryToken)}` : '';
  if (isMobileAsset(asset)) {
    const v = encodeURIComponent(asset.fingerprint || asset.preview_key || '1');
    return withToken(`/api/v1/assets/${asset.id}/media?v=${v}${bust}`);
  }
  const localBust = mediaRetryToken ? `?_r=${encodeURIComponent(mediaRetryToken)}` : '';
  return withToken(`/api/v1/assets/${asset.id}/media${localBust}`);
}

function videoSrcFor(asset) {
  const bust = mediaRetryToken ? `&_r=${encodeURIComponent(mediaRetryToken)}` : '';
  if (isMobileAsset(asset)) {
    const v = encodeURIComponent(asset.fingerprint || asset.preview_key || '1');
    return withToken(`/api/v1/assets/${asset.id}/media?v=${v}${bust}`);
  }
  const localBust = mediaRetryToken ? `?_r=${encodeURIComponent(mediaRetryToken)}` : '';
  return withToken(`/api/v1/assets/${asset.id}/media${localBust}`);
}

function framePreviewSrc(asset, frames) {
  return (frames && frames[0]) || withToken(`/api/v1/assets/${asset.id}/thumb`);
}

function stopPreviewVideo() {
  const v = $id('previewVideo');
  if (!v) return;
  try { v.pause(); } catch { /* ignore */ }
  try { v.removeAttribute('src'); v.load(); } catch { /* ignore */ }
  v.dataset.assetId = '';
}

function previewZoomTarget() {
  const viewport = $id('previewMediaViewport');
  if (!viewport) return null;
  const img = viewport.querySelector('#previewImage, .preview-fallback-image');
  if (!img || !img.isConnected) return null;
  return { viewport, img };
}

function ensurePreviewZoomBar(viewport, visible) {
  let bar = $id('previewZoomBar');
  if (!bar) {
    bar = document.createElement('div');
    bar.id = 'previewZoomBar';
    bar.className = 'preview-zoom-bar hidden';
    bar.innerHTML = `<button type="button" data-preview-zoom="out" title="缩小 (-)">−</button>
      <button type="button" data-preview-zoom="reset" id="previewZoomPercent" class="preview-zoom-percent" title="点击复位 100%">100%</button>
      <button type="button" data-preview-zoom="in" title="放大 (+)">+</button>
      <span class="preview-zoom-sep" aria-hidden="true"></span>
      <button type="button" data-preview-zoom="smart" title="长图智能放大">长图</button>
      <button type="button" data-preview-zoom="actual" title="复位 1:1 (0)">1:1</button>`;
  }
  if (bar.parentElement !== viewport) viewport.appendChild(bar);
  bar.classList.toggle('hidden', !visible);
  return bar;
}

function previewZoomMetrics() {
  const target = previewZoomTarget();
  if (!target) return null;
  const { viewport, img } = target;
  const rect = viewport.getBoundingClientRect();
  const baseW = img.clientWidth;
  const baseH = img.clientHeight;
  if (!rect.width || !rect.height || !baseW || !baseH) return null;
  return {
    viewport,
    img,
    rect,
    baseW,
    baseH,
    cx: rect.left + rect.width / 2,
    cy: rect.top + rect.height / 2,
  };
}

function clampPreviewZoom(scale, tx, ty, metrics) {
  const scaledW = metrics.baseW * scale;
  const scaledH = metrics.baseH * scale;
  const maxX = scaledW > metrics.rect.width ? (scaledW - metrics.rect.width) / 2 : 0;
  const maxY = scaledH > metrics.rect.height ? (scaledH - metrics.rect.height) / 2 : 0;
  return {
    tx: Math.max(-maxX, Math.min(maxX, tx)),
    ty: Math.max(-maxY, Math.min(maxY, ty)),
  };
}

function applyPreviewZoom(animate = false) {
  const target = previewZoomTarget();
  if (!target) return;
  const { viewport, img } = target;
  img.style.transformOrigin = 'center center';
  img.style.transition = animate ? 'transform 0.16s ease' : 'none';
  img.style.transform = `translate(${previewZoomTx}px, ${previewZoomTy}px) scale(${previewZoomScale})`;
  img.draggable = false;
  viewport.classList.add('is-image-zoomable');
  viewport.classList.toggle('is-zoomed', previewZoomScale > 1.01);
  viewport.classList.toggle('is-animating', Boolean(animate));
  if (previewZoomAnimTimer) {
    clearTimeout(previewZoomAnimTimer);
    previewZoomAnimTimer = 0;
  }
  if (animate) {
    previewZoomAnimTimer = setTimeout(() => {
      previewZoomAnimTimer = 0;
      const vp = $id('previewMediaViewport');
      if (vp) vp.classList.remove('is-animating');
    }, 180);
  }
  const bar = ensurePreviewZoomBar(viewport, true);
  const pct = $id('previewZoomPercent');
  if (pct) pct.textContent = `${Math.round(previewZoomScale * 100)}%`;
  bar.classList.remove('hidden');
}

function syncPreviewZoomSupport() {
  const viewport = $id('previewMediaViewport');
  if (!viewport) return;
  const target = previewZoomTarget();
  if (!target) {
    viewport.classList.remove('is-image-zoomable', 'is-zoomed', 'is-dragging', 'is-animating');
    const bar = $id('previewZoomBar');
    if (bar) bar.classList.add('hidden');
    return;
  }
  target.img.draggable = false;
  applyPreviewZoom(false);
}

function resetPreviewZoom(animate = false) {
  previewZoomScale = 1;
  previewZoomTx = 0;
  previewZoomTy = 0;
  previewZoomDrag = null;
  const target = previewZoomTarget();
  if (!target) {
    const viewport = $id('previewMediaViewport');
    if (viewport) viewport.classList.remove('is-image-zoomable', 'is-zoomed', 'is-dragging', 'is-animating');
    const bar = $id('previewZoomBar');
    if (bar) bar.classList.add('hidden');
    return;
  }
  const { viewport, img } = target;
  img.style.transformOrigin = 'center center';
  img.style.transform = 'translate(0px, 0px) scale(1)';
  img.style.transition = animate ? 'transform 0.16s ease' : 'none';
  viewport.classList.remove('is-zoomed', 'is-dragging');
  viewport.classList.add('is-image-zoomable');
  viewport.classList.toggle('is-animating', Boolean(animate));
  if (previewZoomAnimTimer) {
    clearTimeout(previewZoomAnimTimer);
    previewZoomAnimTimer = 0;
  }
  if (animate) {
    previewZoomAnimTimer = setTimeout(() => {
      previewZoomAnimTimer = 0;
      const vp = $id('previewMediaViewport');
      if (vp) vp.classList.remove('is-animating');
    }, 180);
  }
  const bar = ensurePreviewZoomBar(viewport, true);
  const pct = $id('previewZoomPercent');
  if (pct) pct.textContent = '100%';
  bar.classList.remove('hidden');
}

function previewSmartZoomScale(metrics) {
  if (!metrics) return 2.2;
  const nw = Number(metrics.img.naturalWidth || 0) || metrics.baseW;
  const nh = Number(metrics.img.naturalHeight || 0) || metrics.baseH;
  if (!nw || !nh || !metrics.baseW || !metrics.baseH) return 2.2;
  const ratio = nw / nh;
  let scale = 2.2;
  if (ratio <= 1 / 1.6) {
    scale = metrics.rect.width / metrics.baseW;
  } else if (ratio >= 1.8) {
    scale = metrics.rect.height / metrics.baseH;
  }
  return Math.max(2.2, Math.min(5, scale));
}

function zoomPreviewTo(scale, focalClientX, focalClientY, animate = true) {
  const metrics = previewZoomMetrics();
  if (!metrics) return;
  const targetScale = Math.max(1, Math.min(8, Number(scale) || 1));
  if (targetScale <= 1.01) {
    resetPreviewZoom(animate);
    return;
  }
  const fx = focalClientX == null ? metrics.cx : focalClientX;
  const fy = focalClientY == null ? metrics.cy : focalClientY;
  const vx = fx - metrics.cx;
  const vy = fy - metrics.cy;
  const k = targetScale / (previewZoomScale || 1);
  const tx = vx - k * (vx - previewZoomTx);
  const ty = vy - k * (vy - previewZoomTy);
  const clamped = clampPreviewZoom(targetScale, tx, ty, metrics);
  previewZoomScale = targetScale;
  previewZoomTx = clamped.tx;
  previewZoomTy = clamped.ty;
  applyPreviewZoom(animate);
}

function togglePreviewSmartZoom(focalClientX, focalClientY) {
  const metrics = previewZoomMetrics();
  if (!metrics) return;
  if (previewZoomScale > 1.01) {
    resetPreviewZoom(true);
    return;
  }
  zoomPreviewTo(previewSmartZoomScale(metrics), focalClientX, focalClientY, true);
}

function onPreviewViewportWheel(e) {
  if (!isPreviewOpen()) return;
  const target = previewZoomTarget();
  if (!target) return;
  if (e.target.closest && e.target.closest('#previewZoomBar')) {
    e.preventDefault();
    return;
  }
  e.preventDefault();
  const metrics = previewZoomMetrics();
  if (!metrics) return;
  const factor = Math.max(0.8, Math.min(1.25, Math.exp(-e.deltaY * 0.0015)));
  const next = Math.max(1, Math.min(8, previewZoomScale * factor));
  if (next <= 1.01) {
    if (previewZoomScale !== 1 || previewZoomTx !== 0 || previewZoomTy !== 0) {
      resetPreviewZoom(false);
    }
    return;
  }
  zoomPreviewTo(next, e.clientX, e.clientY, false);
}

function onPreviewViewportPointerDown(e) {
  if (!isPreviewOpen() || e.button !== 0 || previewZoomScale <= 1.01) return;
  if (e.target.closest && e.target.closest('#previewZoomBar, .stream-status-hint, .preview-frame-controls')) return;
  if (!previewZoomTarget()) return;
  previewZoomDrag = {
    pointerId: e.pointerId,
    startX: e.clientX,
    startY: e.clientY,
    startTx: previewZoomTx,
    startTy: previewZoomTy,
    moved: false,
  };
}

function onPreviewViewportPointerMove(e) {
  const drag = previewZoomDrag;
  if (!drag || drag.pointerId !== e.pointerId) return;
  const metrics = previewZoomMetrics();
  if (!metrics) return;
  const dx = e.clientX - drag.startX;
  const dy = e.clientY - drag.startY;
  if (!drag.moved) {
    if (Math.hypot(dx, dy) < 3) return;
    drag.moved = true;
    metrics.viewport.classList.add('is-dragging');
    try { metrics.viewport.setPointerCapture(e.pointerId); } catch { /* ignore */ }
  }
  const clamped = clampPreviewZoom(previewZoomScale, drag.startTx + dx, drag.startTy + dy, metrics);
  previewZoomTx = clamped.tx;
  previewZoomTy = clamped.ty;
  applyPreviewZoom(false);
  e.preventDefault();
}

function onPreviewViewportPointerUp(e) {
  const drag = previewZoomDrag;
  if (!drag || drag.pointerId !== e.pointerId) return;
  previewZoomDrag = null;
  const viewport = $id('previewMediaViewport');
  if (viewport) {
    viewport.classList.remove('is-dragging');
    try { viewport.releasePointerCapture(e.pointerId); } catch { /* ignore */ }
  }
}

function onPreviewViewportDblClick(e) {
  if (!isPreviewOpen()) return;
  if (e.target.closest && e.target.closest('#previewZoomBar, .stream-status-hint, .preview-frame-controls, video')) return;
  if (!previewZoomTarget()) return;
  e.preventDefault();
  togglePreviewSmartZoom(e.clientX, e.clientY);
}

export function closePreview() {
  const modal = $id('previewModal');
  if (!modal) return;
  const overridden = overriddenInPreview;
  // Hide the modal first so clearing the video src cannot trigger an error fallback.
  modal.classList.add('hidden');
  state.previewOpen = false;
  detailSeq++;
  clearSlideshowTimer();
  stopPreviewVideo();
  resetPreviewZoom(false);
  const viewport = $id('previewMediaViewport');
  if (viewport) {
    viewport.innerHTML = '';
    viewport.classList.remove('is-image-zoomable', 'is-zoomed', 'is-dragging', 'is-animating');
  }
  const framesWrap = $id('previewFrames');
  if (framesWrap) {
    framesWrap.innerHTML = '';
    framesWrap.classList.add('hidden');
  }
  state.currentAssetId = null;
  state.currentAsset = null;
  state.inspectorFrames = [];
  state.inspectorPreviewIndex = 0;
  state.inspectorPreviewOverride = false;
  streamImageFailed = false;
  videoFailed = false;
  overrideBusy = false;
  overriddenInPreview = false;
  emit('preview-closed', { overridden });
}

function syncSidebarLayout() {
  const layout = $id('previewLayout');
  if (layout) layout.classList.toggle('sidebar-collapsed', !state.previewSidebarOpen);
  const btn = $id('previewToggleSidebarBtn');
  if (btn) {
    btn.textContent = state.previewSidebarOpen ? '收起详情' : '展开详情';
    btn.setAttribute('aria-pressed', String(!state.previewSidebarOpen));
    btn.title = state.previewSidebarOpen ? '收起右侧详情 (i)' : '展开右侧详情 (i)';
  }
}

function togglePreviewSidebar() {
  state.previewSidebarOpen = !state.previewSidebarOpen;
  syncSidebarLayout();
}

function updatePreviewSelection() {
  const checkbox = $id('previewSelectCheck');
  if (!checkbox) return;
  const asset = state.currentAsset;
  checkbox.checked = Boolean(asset && state.selected.has(asset.id));
  checkbox.disabled = !asset;
}

function updatePreviewHeader(asset) {
  const counter = $id('previewCounter');
  const filename = $id('previewFilename');
  const badge = $id('previewStatusBadge');
  if (!asset) {
    if (counter) counter.textContent = '0 / 0';
    if (filename) filename.textContent = '';
    if (badge) { badge.textContent = '未选择'; badge.className = 'badge badge-muted'; }
    return;
  }
  const items = state.gallery.items || [];
  const idx = items.findIndex((a) => a.id === asset.id);
  const total = Number(state.gallery.total || items.length || 0);
  if (counter) counter.textContent = `${idx >= 0 ? idx + 1 : '—'} / ${total}`;
  if (filename) filename.textContent = asset.filename || '预览';
  const status = asset.status || 'pending';
  if (badge) {
    badge.textContent = statusLabel(status) + (asset.manual_override ? ' · 人工' : '');
    badge.className = `badge ${badgeClass(status)}`;
  }
}

function updatePreviewDock(asset) {
  if (!asset) return;
  const status = asset.status || 'pending';
  document.querySelectorAll('#previewModal [data-override]').forEach((btn) => {
    const active = btn.dataset.override === status;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', String(active));
  });
  const autoNext = $id('previewAutoNext');
  if (autoNext) autoNext.checked = Boolean(state.previewAutoNext);
  const src = sourceFor(asset);
  const isMobile = src?.kind === 'mobile';
  const trashBtn = $id('previewTrashBtn');
  const intentBtn = $id('previewIntentBtn');
  if (trashBtn) trashBtn.classList.toggle('hidden', isMobile);
  if (intentBtn) intentBtn.classList.toggle('hidden', !isMobile);
}

function scoresRowsHTML(scores, rs) {
  const checks = rs?.checks?.length ? rs.checks : Object.keys(scores).map((name) => ({ name, label: name, type: 'yesno' }));
  const seen = new Set();
  const rows = [];
  for (const c of checks) {
    if (!c.name || seen.has(c.name)) continue;
    const hasScore = Object.prototype.hasOwnProperty.call(scores, c.name) && scores[c.name] !== null && scores[c.name] !== undefined;
    if (c.enabled === false && !hasScore) continue;
    seen.add(c.name);
    const raw = hasScore ? Number(scores[c.name]) : NaN;
    const valid = hasScore && Number.isFinite(raw);
    const pct = valid ? Math.max(0, Math.min(100, c.type === 'score' ? raw * 25 : raw)) : 0;
    const cls = c.name === 'matches_brief' ? ' primary' : c.type === 'exclude' ? ' exclude' : '';
    rows.push(`<div class="score-row${cls}">
      <span>${escapeHtml(c.label || c.name)} <small class="muted">${escapeHtml(c.name)}</small></span>
      <b>${valid ? raw.toFixed(c.type === 'score' ? 1 : 0) : '—'}${c.type === 'score' ? ' / 4' : ''}</b>
      <div class="score-bar"><div class="score-fill" style="width:${pct}%"></div></div>
    </div>`);
  }
  for (const [name, val] of Object.entries(scores)) {
    if (seen.has(name)) continue;
    const raw = Number(val ?? 0);
    rows.push(`<div class="score-row">
      <span>${escapeHtml(name)}</span><b>${raw.toFixed(1)}</b>
      <div class="score-bar"><div class="score-fill" style="width:${Math.max(0, Math.min(100, raw))}%"></div></div>
    </div>`);
  }
  return rows;
}

function visionSectionHTML(asset) {
  const v = asset?.vision;
  if (!v) return '';
  const chips = [];
  const people = Number(v.person_count || 0);
  const faces = Number(v.face_count || 0);
  if (people > 0) chips.push(`<span class="vision-chip people">人物 ${people}</span>`);
  if (faces > 0) chips.push(`<span class="vision-chip people">人脸 ${faces}</span>`);
  if (Number(v.sharpness || 0) > 0) chips.push(`<span class="vision-chip">清晰度 ${Number(v.sharpness).toFixed(2)}</span>`);
  if (Number(v.brightness || 0) > 0) chips.push(`<span class="vision-chip">亮度 ${Number(v.brightness).toFixed(2)}</span>`);
  const ocr = String(v.ocr_text || '').trim().replace(/\s+/g, ' ');
  if (ocr) {
    const short = ocr.length > 18 ? `${ocr.slice(0, 18)}…` : ocr;
    chips.push(`<span class="vision-chip vision-chip-ocr" title="${escapeHtml(ocr)}">文字：${escapeHtml(short)}</span>`);
  }
  if (!chips.length) return '';
  return `<div class="preview-vision-compact">
    <span class="preview-vision-label">Apple Vision</span>
    <div class="vision-chips">${chips.join('')}</div>
  </div>`;
}

const PROVENANCE_METRIC_LABELS = {
  match_score: '匹配分',
  latency_ms: '耗时',
  semantic_prob: '语义',
  sharpness: '清晰度',
  exclude_tag: '排除项',
  exclude_score: '排除分',
  routing_mode: '路由',
};

function provenanceCardHTML(prov) {
  if (!prov) return '';
  const metrics = prov.metrics && typeof prov.metrics === 'object' ? Object.entries(prov.metrics) : [];
  const chips = metrics.map(([key, value]) => {
    const label = PROVENANCE_METRIC_LABELS[key] || key;
    return `<span class="provenance-chip"><em>${escapeHtml(label)}</em>${escapeHtml(String(value))}</span>`;
  }).join('');
  const stage = String(prov.stage || 'pending').replace(/[^a-z0-9_]/gi, '') || 'pending';
  return `<div class="decision-provenance-card" data-stage="${escapeHtml(stage)}">
    <div class="provenance-head">
      <span class="provenance-badge stage-${escapeHtml(stage)}">${escapeHtml(prov.label || '待评估')}</span>
      ${chips ? `<div class="provenance-chips">${chips}</div>` : ''}
    </div>
    <div class="provenance-summary">${escapeHtml(prov.summary || '')}</div>
  </div>`;
}

function updatePreviewSidebar(asset) {
  const body = $id('previewSidebarBody');
  if (!body) return;
  if (!asset) {
    body.innerHTML = '<div class="empty-state">正在加载素材…</div>';
    return;
  }
  const rs = currentRuleSet();
  const decision = asset.decision || null;
  const scores = decision?.scores || asset.scores || {};
  const scoreRows = scoresRowsHTML(scores, rs);
  const rawText = decision?.raw_response
    ? (typeof decision.raw_response === 'string' ? decision.raw_response : JSON.stringify(decision.raw_response, null, 2))
    : (decision ? JSON.stringify(decision, null, 2) : '');
  let rawPretty = rawText;
  try { rawPretty = JSON.stringify(JSON.parse(rawText), null, 2); } catch { /* keep raw */ }
  const status = asset.status || 'pending';
  const provenance = deriveProvenance(asset, rs);
  const visionHtml = visionSectionHTML(asset);
  body.innerHTML = `
    <div class="preview-detail-title">
      <strong>${escapeHtml(asset.filename || '')}</strong>
    </div>
    ${provenanceCardHTML(provenance)}
    <div class="scores-list">${scoreRows.length ? scoreRows.join('') : '<div class="empty-state">暂无检测项评分</div>'}</div>
    ${visionHtml}
    <details class="raw-details">
      <summary>技术详情与原始数据</summary>
      <div class="raw-details-body">
        <div class="inspector-meta-grid">
          <div><span>大小</span>${formatBytes(asset.size)}</div>
          <div><span>类型</span>${asset.media_type === 'video' ? '视频' : '图片'}${asset.duration > 0 ? ` · ${formatDuration(asset.duration)}` : ''}</div>
          <div><span>分辨率</span>${asset.width && asset.height ? `${asset.width}×${asset.height}` : '—'}</div>
          <div><span>拍摄时间</span>${asset.taken_at ? formatTime(asset.taken_at) : '—'}</div>
          <div><span>匹配分</span>${asset.match_score ?? decision?.match_score ?? '—'}</div>
          <div><span>原因标签</span>${escapeHtml(asset.reason_tag || decision?.reason_tag || '—')}</div>
          <div class="meta-span2"><span>路径</span>${escapeHtml(asset.rel_path || asset.asset_key || '—')}</div>
        </div>
        <div class="stats-line">
          <span>状态 ${statusLabel(status)}</span>
          <span>耗时 ${decision?.latency_ms ?? asset.latency_ms ?? 0} ms</span>
          ${asset.manual_override ? '<span>人工覆盖</span>' : ''}
          ${asset.error_msg || decision?.error_msg ? `<span>错误: ${escapeHtml(asset.error_msg || decision.error_msg)}</span>` : ''}
        </div>
        <div class="raw-json-title">Raw Decision JSON</div>
        <pre>${escapeHtml(rawPretty || '暂无决策原始响应')}</pre>
      </div>
    </details>`;
}

function updatePreviewMeta() {
  const asset = state.currentAsset;
  if (!asset) {
    updatePreviewHeader(null);
    updatePreviewSidebar(null);
    updatePreviewSelection();
    return;
  }
  updatePreviewHeader(asset);
  updatePreviewSidebar(asset);
  updatePreviewDock(asset);
  updatePreviewSelection();
}

function renderSlideshowControls(frames, idx) {
  if (frames.length <= 1) return '';
  return `<div class="slideshow-controls">
    <button class="btn btn-mini" data-preview-slideshow type="button">${slideshowPlaying ? '⏸ 暂停' : '▶ 关键帧连播'}</button>
    <button class="btn btn-mini" data-preview-step="-1" type="button" title="上一帧">‹</button>
    <span class="frame-counter">${idx + 1} / ${frames.length}</span>
    <button class="btn btn-mini" data-preview-step="1" type="button" title="下一帧">›</button>
  </div>`;
}

function renderPreviewStage(asset) {
  const viewport = $id('previewMediaViewport');
  if (!viewport || !asset) return;
  stopPreviewVideo();
  resetPreviewZoom(false);
  viewport.classList.toggle('is-video', asset.media_type === 'video');
  const isVideo = asset.media_type === 'video';
  const mobile = isMobileAsset(asset);
  const streamable = isStreamable(asset);
  const frames = (state.inspectorFrames || []).filter(Boolean);
  const idx = Math.min(Math.max(0, state.inspectorPreviewIndex || 0), Math.max(0, frames.length - 1));
  let html = '';

  if (!isVideo) {
    if (!streamable || streamImageFailed) {
      const fallback = framePreviewSrc(asset, frames);
      const hint = mobile && !streamable
        ? '当前显示预览图 · 打开手机 App（同一局域网）可查看高清原图'
        : '原图加载失败 · 已回退显示预览图';
      const retryBtn = streamImageFailed
        ? '<button class="btn btn-mini preview-retry-btn" data-preview-retry-media type="button">重试原图</button>'
        : '';
      html = `<img class="preview-image preview-fallback-image" src="${escapeHtml(fallback)}" alt="${escapeHtml(asset.filename || '预览图')}">
        <div class="stream-status-hint"><span>${escapeHtml(hint)}</span>${retryBtn}</div>`;
    } else {
      html = `<img id="previewImage" class="preview-image" src="${imageMediaSrc(asset)}" alt="${escapeHtml(asset.filename || '预览图')}" data-asset-id="${asset.id}">`;
    }
  } else if (streamable && !videoFailed && !state.inspectorPreviewOverride) {
    html = `<video id="previewVideo" controls preload="metadata" playsinline src="${videoSrcFor(asset)}" data-asset-id="${asset.id}"></video>`;
  } else if (frames.length) {
    const canPlayVideo = streamable && !videoFailed;
    let hint = '';
    if (!streamable && mobile) {
      hint = '手机端未在线 · 打开手机 App（同一局域网）即可直接流式播放原视频';
    } else if (videoFailed || !streamable) {
      hint = '原视频流不可用 · 已切换为关键帧预览';
    }
    const backBtn = canPlayVideo
      ? '<button class="btn btn-mini" data-preview-video-back type="button">返回视频播放</button>'
      : '';
    html = `<img class="preview-image" src="${escapeHtml(frames[idx] || frames[0])}" alt="视频关键帧">
      <div class="preview-frame-controls">${backBtn}${renderSlideshowControls(frames, idx)}</div>
      ${hint ? `<div class="stream-status-hint">${escapeHtml(hint)}</div>` : ''}`;
  } else {
    const emptyHint = mobile && !streamable
      ? '手机端未在线 · 打开手机 App（同一局域网）即可直接流式播放原视频'
      : (videoFailed ? '原视频流不可用 · 暂无可预览关键帧' : '暂无可用预览');
    html = `<div class="placeholder">${escapeHtml(emptyHint)}</div>`;
  }
  viewport.innerHTML = html;
  syncPreviewZoomSupport();

  const img = $id('previewImage');
  if (img) {
    img.addEventListener('error', () => {
      if (!img.isConnected || !isPreviewOpen()) return;
      if (Number(state.currentAssetId) !== Number(asset.id)) return;
      if (streamImageFailed) return;
      streamImageFailed = true;
      renderPreviewStage(asset);
    });
  }
  const video = $id('previewVideo');
  if (video) {
    video.addEventListener('error', () => {
      if (!video.isConnected || !isPreviewOpen()) return;
      if (Number(state.currentAssetId) !== Number(asset.id)) return;
      if (!video.getAttribute('src')) return;
      videoFailed = true;
      state.inspectorPreviewOverride = false;
      renderPreviewStage(asset);
      renderPreviewFrames(asset);
      updatePreviewDock(asset);
    });
  }
}

function renderPreviewFrames(asset) {
  const wrap = $id('previewFrames');
  if (!wrap) return;
  const frames = (state.inspectorFrames || []).filter(Boolean);
  if (!asset || asset.media_type !== 'video' || !frames.length) {
    wrap.innerHTML = '';
    wrap.classList.add('hidden');
    return;
  }
  const canPlay = isStreamable(asset) && !videoFailed;
  const showingFrame = !canPlay || Boolean(state.inspectorPreviewOverride);
  const idx = Math.min(Math.max(0, state.inspectorPreviewIndex || 0), frames.length - 1);
  wrap.classList.remove('hidden');
  wrap.innerHTML = frames.map((f, i) =>
    `<button class="preview-frame-btn${i === idx && showingFrame ? ' active' : ''}" data-preview-frame-idx="${i}" type="button" title="关键帧 ${i + 1}">
      <img src="${escapeHtml(f)}" alt="帧 ${i + 1}">
    </button>`).join('');
}

function renderPreviewLoading(asset) {
  state.currentAssetId = asset?.id || null;
  state.currentAsset = asset || null;
  updatePreviewMeta();
  resetPreviewZoom(false);
  const viewport = $id('previewMediaViewport');
  if (viewport) {
    viewport.innerHTML = '<div class="preview-loading">正在加载素材…</div>';
    viewport.classList.remove('is-image-zoomable', 'is-zoomed', 'is-dragging', 'is-animating');
  }
  const frames = $id('previewFrames');
  if (frames) { frames.innerHTML = ''; frames.classList.add('hidden'); }
}

export async function loadPreviewAsset(id) {
  const targetId = Number(id);
  if (!targetId) return;
  const seq = ++detailSeq;
  clearSlideshowTimer();
  stopPreviewVideo();
  streamImageFailed = false;
  videoFailed = false;
  state.inspectorPreviewOverride = false;
  state.inspectorPreviewIndex = 0;
  state.inspectorFrames = [];
  mediaRetryToken = '';
  const summary = state.gallery.items.find((a) => a.id === targetId) || null;
  renderPreviewLoading(summary);
  const rs = currentRuleSet();
  const query = rs?.id ? `?rule_set_id=${encodeURIComponent(rs.id)}` : '';
  const framesPromise = api(`/api/v1/assets/${targetId}/frames`).catch(() => null);
  try {
    const asset = await api(`/api/v1/assets/${targetId}${query}`);
    if (seq !== detailSeq || !isPreviewOpen()) return;
    state.currentAsset = asset;
    state.currentAssetId = asset.id;
    updatePreviewHeader(asset);
    updatePreviewSidebar(asset);
    updatePreviewDock(asset);
    updatePreviewSelection();
    renderPreviewStage(asset);
    renderPreviewFrames(asset);
  } catch (err) {
    if (seq !== detailSeq || !isPreviewOpen()) return;
    state.currentAsset = null;
    toast(`加载素材详情失败: ${err.message}`, 'error');
    const viewport = $id('previewMediaViewport');
    if (viewport) viewport.innerHTML = '<div class="placeholder">无法加载素材详情</div>';
    updatePreviewSidebar(null);
    return;
  }
  framesPromise.then((res) => {
    if (seq !== detailSeq || !isPreviewOpen() || !state.currentAsset) return;
    state.inspectorFrames = Array.isArray(res?.frames) ? res.frames : [];
    if (res?.duration > 0 && state.currentAsset && !state.currentAsset.duration) {
      state.currentAsset.duration = res.duration;
    }
    renderPreviewFrames(state.currentAsset);
    if (state.currentAsset.media_type === 'video') {
      if (state.inspectorPreviewOverride || !isStreamable(state.currentAsset) || videoFailed) {
        renderPreviewStage(state.currentAsset);
      }
    } else if (streamImageFailed) {
      renderPreviewStage(state.currentAsset);
    }
  }).catch(() => {});
}

export function openPreview(id) {
  const targetId = Number(id);
  if (!targetId) return;
  const modal = $id('previewModal');
  if (!modal) return;
  overriddenInPreview = false;
  state.previewOpen = true;
  modal.classList.remove('hidden');
  const autoNext = $id('previewAutoNext');
  if (autoNext) autoNext.checked = Boolean(state.previewAutoNext);
  syncSidebarLayout();
  loadPreviewAsset(targetId);
}

async function navigatePreview(delta) {
  if (!isPreviewOpen()) return;
  let items = state.gallery.items || [];
  let idx = items.findIndex((a) => a.id === state.currentAssetId);
  if (delta > 0 && state.gallery.hasMore && idx >= 0 && idx >= items.length - 3) {
    try { await loadMoreAssets(); } catch { /* ignore */ }
    items = state.gallery.items || [];
    idx = items.findIndex((a) => a.id === state.currentAssetId);
  }
  if (!items.length) return;
  if (idx < 0) idx = delta > 0 ? -1 : 0;
  let next = idx + delta;
  if (next < 0) next = items.length - 1;
  if (next >= items.length) next = 0;
  if (items[next].id === state.currentAssetId && items.length === 1) return;
  await loadPreviewAsset(items[next].id);
}

function applyDecisionToCurrentAsset(decision, status, reason) {
  const asset = state.currentAsset;
  if (!asset) return;
  if (decision) {
    asset.status = decision.status || status;
    if (Object.prototype.hasOwnProperty.call(decision, 'match_score')) asset.match_score = decision.match_score;
    if (Object.prototype.hasOwnProperty.call(decision, 'reason_tag')) asset.reason_tag = decision.reason_tag || '';
    if (Object.prototype.hasOwnProperty.call(decision, 'scores')) asset.scores = decision.scores || {};
    if (Object.prototype.hasOwnProperty.call(decision, 'manual_override')) asset.manual_override = Boolean(decision.manual_override);
    if (Object.prototype.hasOwnProperty.call(decision, 'error_msg')) asset.error_msg = decision.error_msg || '';
    asset.decision = decision;
  } else {
    asset.status = status;
    asset.reason_tag = reason || 'manual';
    asset.manual_override = true;
  }
  delete asset.provenance;
}

async function overrideCurrent(status) {
  if (overrideBusy) return;
  const asset = state.currentAsset;
  if (!asset) return;
  const rs = currentRuleSet();
  if (!rs?.id) {
    toast('当前筛选规则尚未生效', 'warn');
    return;
  }
  overrideBusy = true;
  try {
    let items = state.gallery.items || [];
    let idx = items.findIndex((a) => a.id === asset.id);
    if (idx >= 0 && state.gallery.hasMore && idx >= items.length - 3) {
      try { await loadMoreAssets(); } catch { /* ignore */ }
    }
    items = state.gallery.items || [];
    idx = items.findIndex((a) => a.id === asset.id);
    const nextId = idx >= 0 && idx + 1 < items.length ? items[idx + 1].id : null;

    const res = await api(`/api/v1/assets/${asset.id}/override`, {
      method: 'POST',
      body: { status, reason: 'manual', rule_set_id: rs.id },
    });
    const decision = res?.decision || null;
    applyDecisionToCurrentAsset(decision, status, 'manual');
    overriddenInPreview = true;
    if (decision) emit('gallery-decision-updated', { assetId: asset.id, decision });
    updatePreviewMeta();
    scheduleCalibrationPreview();

    if (state.previewAutoNext && nextId) {
      await loadPreviewAsset(nextId);
    } else if (state.previewAutoNext && !nextId) {
      await loadPreviewAsset(asset.id);
      toast('已是最后一项', 'info');
    }
  } catch (err) {
    toast(`人工覆盖失败: ${err.message}`, 'error');
  } finally {
    overrideBusy = false;
  }
}

function renderStageAndFrames() {
  const asset = state.currentAsset;
  if (!asset) return;
  renderPreviewStage(asset);
  renderPreviewFrames(asset);
  updatePreviewDock(asset);
}

function startSlideshow() {
  const frames = (state.inspectorFrames || []).filter(Boolean);
  if (frames.length <= 1) return;
  clearSlideshowTimer();
  slideshowPlaying = true;
  slideshowTimer = setInterval(() => {
    if (!isPreviewOpen() || !state.currentAsset) {
      clearSlideshowTimer();
      return;
    }
    const len = (state.inspectorFrames || []).filter(Boolean).length;
    if (len <= 1) {
      clearSlideshowTimer();
      renderStageAndFrames();
      return;
    }
    state.inspectorPreviewIndex = (state.inspectorPreviewIndex + 1) % len;
    state.inspectorPreviewOverride = true;
    renderStageAndFrames();
  }, 700);
  renderStageAndFrames();
}

function toggleSlideshow() {
  if (slideshowPlaying) {
    clearSlideshowTimer();
    renderStageAndFrames();
  } else {
    startSlideshow();
  }
}

function stepFrame(delta) {
  const frames = (state.inspectorFrames || []).filter(Boolean);
  if (!frames.length) return;
  const len = frames.length;
  state.inspectorPreviewIndex = ((state.inspectorPreviewIndex + delta) % len + len) % len;
  state.inspectorPreviewOverride = true;
  renderStageAndFrames();
}

function nextAfterRemoval(assetId) {
  const items = state.gallery.items || [];
  const idx = items.findIndex((a) => a.id === Number(assetId));
  if (idx < 0) return items[0]?.id || null;
  return items[idx + 1]?.id || items[idx - 1]?.id || null;
}

async function trashCurrentPreview() {
  const asset = state.currentAsset;
  const src = sourceFor(asset);
  if (!asset || !src || src.kind !== 'local') return;
  const nextId = nextAfterRemoval(asset.id);
  try {
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/trash`, {
      method: 'POST',
      body: { asset_ids: [asset.id], reason: 'preview_cleanup' },
    });
    const okCount = (res?.results || []).filter((r) => r.ok).length;
    if (!okCount) throw new Error(res?.results?.[0]?.error || '移入隔离区失败');
    toast('已移入隔离区', 'success');
    state.selected.delete(asset.id);
    emit('selection-changed');
    await refreshInPlace();
    const total = state.gallery.items.length;
    if (total > 0) {
      const stillThere = nextId && state.gallery.items.some((a) => a.id === nextId);
      await loadPreviewAsset(stillThere ? nextId : state.gallery.items[0].id);
    } else {
      closePreview();
    }
  } catch (err) {
    toast(`移入隔离区失败: ${err.message}`, 'error');
  }
}

async function intentCurrentPreview() {
  const asset = state.currentAsset;
  const src = sourceFor(asset);
  if (!asset || !src || src.kind !== 'mobile') return;
  try {
    await api(`/api/v1/sources/${encodeURIComponent(src.id)}/delete-intents`, {
      method: 'POST',
      body: { items: [{ asset_id: asset.id, reason: 'preview_cleanup', match_score: asset.match_score ?? undefined }] },
    });
    toast('已加入手机待删队列', 'success');
    emit('cleanup-refresh');
  } catch (err) {
    toast(`加入待删队列失败: ${err.message}`, 'error');
  }
}

function isEditableTarget(el) {
  if (!el) return false;
  const tag = el.tagName;
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
}

function anotherModalOpen() {
  return [...document.querySelectorAll('.modal:not(.hidden)')].some((m) => m.id !== 'previewModal');
}

export function initInspector() {
  $id('previewCloseBtn')?.addEventListener('click', closePreview);
  $id('previewToggleSidebarBtn')?.addEventListener('click', togglePreviewSidebar);
  $id('previewPrevBtn')?.addEventListener('click', () => navigatePreview(-1));
  $id('previewNextBtn')?.addEventListener('click', () => navigatePreview(1));

  $id('previewSelectCheck')?.addEventListener('change', (e) => {
    const asset = state.currentAsset;
    if (!asset) return;
    if (e.target.checked) state.selected.add(asset.id); else state.selected.delete(asset.id);
    state.lastSelectedAssetId = asset.id;
    emit('selection-changed');
  });
  $id('previewAutoNext')?.addEventListener('change', (e) => {
    state.previewAutoNext = Boolean(e.target.checked);
    localStorage.setItem('decision_hub_auto_next', state.previewAutoNext ? '1' : '0');
  });
  $id('previewTrashBtn')?.addEventListener('click', trashCurrentPreview);
  $id('previewIntentBtn')?.addEventListener('click', intentCurrentPreview);
  $id('previewFindSimilarBtn')?.addEventListener('click', () => {
    const asset = state.currentAsset;
    if (!asset) return toast('请先打开一个素材', 'warn');
    openSimilarRescue([asset.id], asset.filename || '');
  });

  $id('previewModal')?.addEventListener('click', (e) => {
    const zoomBtn = e.target.closest('[data-preview-zoom]');
    if (zoomBtn) {
      const action = zoomBtn.dataset.previewZoom;
      if (action === 'in') {
        zoomPreviewTo(previewZoomScale * 1.25, null, null, true);
      } else if (action === 'out') {
        zoomPreviewTo(previewZoomScale / 1.25, null, null, true);
      } else if (action === 'smart') {
        const metrics = previewZoomMetrics();
        if (metrics) {
          const smart = previewSmartZoomScale(metrics);
          if (previewZoomScale > 1.01 && Math.abs(previewZoomScale - smart) < 0.05) {
            resetPreviewZoom(true);
          } else {
            zoomPreviewTo(smart, null, null, true);
          }
        }
      } else {
        resetPreviewZoom(true);
      }
      return;
    }
    const overrideBtn = e.target.closest('[data-override]');
    if (overrideBtn) {
      overrideCurrent(overrideBtn.dataset.override);
      return;
    }
    if (e.target.closest('[data-preview-slideshow]')) {
      toggleSlideshow();
      return;
    }
    const stepBtn = e.target.closest('[data-preview-step]');
    if (stepBtn) {
      stepFrame(Number(stepBtn.dataset.previewStep) || 0);
      return;
    }
    if (e.target.closest('[data-preview-video-back]')) {
      state.inspectorPreviewOverride = false;
      renderStageAndFrames();
      return;
    }
    if (e.target.closest('[data-preview-retry-media]')) {
      const asset = state.currentAsset;
      if (!asset) return;
      streamImageFailed = false;
      mediaRetryToken = String(Date.now());
      renderPreviewStage(asset);
      renderPreviewFrames(asset);
      return;
    }
    const frameBtn = e.target.closest('[data-preview-frame-idx]');
    if (frameBtn) {
      state.inspectorPreviewIndex = Number(frameBtn.dataset.previewFrameIdx) || 0;
      state.inspectorPreviewOverride = true;
      renderStageAndFrames();
    }
  });

  const viewport = $id('previewMediaViewport');
  if (viewport) {
    viewport.addEventListener('wheel', onPreviewViewportWheel, { passive: false });
    viewport.addEventListener('pointerdown', onPreviewViewportPointerDown);
    viewport.addEventListener('pointermove', onPreviewViewportPointerMove, { passive: false });
    viewport.addEventListener('pointerup', onPreviewViewportPointerUp);
    viewport.addEventListener('pointercancel', onPreviewViewportPointerUp);
    viewport.addEventListener('dblclick', onPreviewViewportDblClick);
  }

  on('open-preview', (id) => openPreview(id));
  on('preview-close', closePreview);
  on('selection-changed', updatePreviewSelection);
  on('source-changed', () => { if (isPreviewOpen()) closePreview(); });
  on('ruleset-changed', () => {
    if (isPreviewOpen() && state.currentAssetId) loadPreviewAsset(state.currentAssetId);
  });
  on('ruleset-rerouted', () => {
    if (isPreviewOpen() && state.currentAssetId) loadPreviewAsset(state.currentAssetId);
  });
  on('gallery-item-updated', (item) => {
    if (!isPreviewOpen() || !item || Number(item.id) !== Number(state.currentAssetId)) return;
    const asset = state.currentAsset;
    if (!asset) return;
    if (Object.prototype.hasOwnProperty.call(item, 'status')) asset.status = item.status;
    if (Object.prototype.hasOwnProperty.call(item, 'match_score')) asset.match_score = item.match_score;
    if (Object.prototype.hasOwnProperty.call(item, 'reason_tag')) asset.reason_tag = item.reason_tag;
    if (Object.prototype.hasOwnProperty.call(item, 'scores') && item.scores !== undefined) asset.scores = item.scores;
    if (Object.prototype.hasOwnProperty.call(item, 'manual_override')) asset.manual_override = item.manual_override;
    if (Object.prototype.hasOwnProperty.call(item, 'error_msg')) asset.error_msg = item.error_msg;
    delete asset.provenance;
    if (asset.decision) {
      if (Object.prototype.hasOwnProperty.call(item, 'status')) asset.decision.status = item.status;
      if (Object.prototype.hasOwnProperty.call(item, 'match_score')) asset.decision.match_score = item.match_score;
      if (Object.prototype.hasOwnProperty.call(item, 'reason_tag')) asset.decision.reason_tag = item.reason_tag;
      if (Object.prototype.hasOwnProperty.call(item, 'scores') && item.scores !== undefined) asset.decision.scores = item.scores;
      if (Object.prototype.hasOwnProperty.call(item, 'manual_override')) asset.decision.manual_override = item.manual_override;
      if (Object.prototype.hasOwnProperty.call(item, 'error_msg')) asset.decision.error_msg = item.error_msg;
    }
    updatePreviewMeta();
  });
  on('mobile-presence-changed', (evt) => {
    if (!isPreviewOpen()) return;
    const asset = state.currentAsset;
    if (!asset || !isMobileAsset(asset)) return;
    if (evt?.source_id && evt.source_id !== asset.source_id) return;
    const viewport = $id('previewMediaViewport');
    const hadRetryableFallback = streamImageFailed || videoFailed ||
      !(viewport && (viewport.querySelector('#previewImage') || viewport.querySelector('#previewVideo')));
    if (evt?.online === true) {
      streamImageFailed = false;
      videoFailed = false;
      state.inspectorPreviewOverride = false;
      if (hadRetryableFallback) mediaRetryToken = String(Date.now());
    }
    renderPreviewStage(asset);
    renderPreviewFrames(asset);
    updatePreviewDock(asset);
  });

  document.addEventListener('keydown', (e) => {
    if (!isPreviewOpen()) return;
    if (anotherModalOpen()) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (isEditableTarget(e.target)) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      closePreview();
      return;
    }
    if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') {
      e.preventDefault();
      navigatePreview(-1);
      return;
    }
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') {
      e.preventDefault();
      navigatePreview(1);
      return;
    }
    if (e.key === '+' || e.key === '=') {
      if (previewZoomTarget()) {
        e.preventDefault();
        zoomPreviewTo(previewZoomScale * 1.25, null, null, true);
      }
      return;
    }
    if (e.key === '-' || e.key === '_') {
      if (previewZoomTarget()) {
        e.preventDefault();
        zoomPreviewTo(previewZoomScale / 1.25, null, null, true);
      }
      return;
    }
    if (e.key === '0') {
      if (previewZoomTarget()) {
        e.preventDefault();
        resetPreviewZoom(true);
      }
      return;
    }
    if (e.key === '1') { e.preventDefault(); overrideCurrent('kept'); return; }
    if (e.key === '2') { e.preventDefault(); overrideCurrent('review'); return; }
    if (e.key === '3') { e.preventDefault(); overrideCurrent('filtered'); return; }
    if (e.key === 'i' || e.key === 'I') {
      e.preventDefault();
      togglePreviewSidebar();
    }
  });

  const autoNext = $id('previewAutoNext');
  if (autoNext) autoNext.checked = Boolean(state.previewAutoNext);
  syncSidebarLayout();
}
