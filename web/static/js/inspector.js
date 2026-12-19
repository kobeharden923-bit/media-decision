import { api, withToken, escapeHtml, formatBytes, formatDuration, formatTime } from './api.js';
import { state, emit, on, currentRuleSet, toast } from './state.js';

let detailSeq = 0;
let slideshowTimer = null;
let slideshowPlaying = false;
let inspectorStreamImageFailed = false;
let inspectorVideoFailed = false;
let lightboxFrames = [];
let lightboxIndex = 0;
let lightboxMode = 'image';
let lightboxMetaPrefix = '';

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
function clearInspectorTimers() {
  clearSlideshowTimer();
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
function isLightboxOpen() {
  const modal = document.getElementById('imageLightboxModal');
  return !!modal && !modal.classList.contains('hidden');
}
function stopLightboxVideo(writeBack = true) {
  const lv = document.getElementById('imageLightboxVideo');
  const iv = document.getElementById('inspectorVideo');
  if (!lv) return;
  const hadSrc = !!lv.getAttribute('src');
  if (hadSrc) {
    try { lv.pause(); } catch { /* ignore */ }
    if (writeBack) {
      const t = lv.currentTime;
      const aid = Number(lv.dataset.assetId || 0);
      if (iv && aid && Number(state.currentAssetId) === aid) {
        try { if (Number.isFinite(t)) iv.currentTime = t; } catch { /* ignore */ }
      }
    }
    try { lv.removeAttribute('src'); lv.load(); } catch { /* ignore */ }
  }
  lv.classList.add('hidden');
  lv.dataset.assetId = '';
}

export function closeImageLightbox() {
  const modal = document.getElementById('imageLightboxModal');
  // Hide the modal and leave video mode BEFORE clearing the lightbox video
  // src, otherwise removeAttribute('src') + load() may fire an error event
  // while the modal is still considered open.
  modal?.classList.add('hidden');
  lightboxMode = 'image';
  stopLightboxVideo(true);
  const img = document.getElementById('imageLightboxImg');
  if (img) {
    img.removeAttribute('src');
    img.classList.remove('hidden');
    img.dataset.fallbackUsed = '';
  }
  lightboxFrames = [];
  lightboxIndex = 0;
  lightboxMetaPrefix = '';
}

function updateLightboxView() {
  const modal = document.getElementById('imageLightboxModal');
  if (!modal || modal.classList.contains('hidden')) return;
  if (lightboxMode === 'video') return;
  const img = document.getElementById('imageLightboxImg');
  const video = document.getElementById('imageLightboxVideo');
  const prev = document.getElementById('imageLightboxPrev');
  const next = document.getElementById('imageLightboxNext');
  if (!lightboxFrames.length) {
    closeImageLightbox();
    return;
  }
  lightboxIndex = ((lightboxIndex % lightboxFrames.length) + lightboxFrames.length) % lightboxFrames.length;
  video?.classList.add('hidden');
  if (img) {
    img.classList.remove('hidden');
    img.src = lightboxFrames[lightboxIndex];
  }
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
  stopLightboxVideo(true);
  lightboxMode = 'image';
  lightboxFrames = list;
  lightboxIndex = Math.max(0, Math.min(list.length - 1, Number(index) || 0));
  lightboxMetaPrefix = metaPrefix;
  const modal = document.getElementById('imageLightboxModal');
  if (!modal) return;
  const img = document.getElementById('imageLightboxImg');
  if (img) img.dataset.fallbackUsed = '';
  modal.classList.remove('hidden');
  updateLightboxView();
}

function saveInspectorVideoTime() {
  const iv = document.getElementById('inspectorVideo');
  if (!iv) return 0;
  try {
    const t = Number(iv.currentTime);
    return Number.isFinite(t) ? t : 0;
  } catch {
    return 0;
  }
}

function openVideoLightbox(asset) {
  const modal = document.getElementById('imageLightboxModal');
  const img = document.getElementById('imageLightboxImg');
  const video = document.getElementById('imageLightboxVideo');
  if (!modal || !video) return;
  const inspectorVideo = document.getElementById('inspectorVideo');
  const startTime = saveInspectorVideoTime();
  if (inspectorVideo) {
    try { inspectorVideo.pause(); } catch { /* ignore */ }
  }
  lightboxMode = 'video';
  lightboxFrames = [];
  lightboxIndex = 0;
  lightboxMetaPrefix = asset.rel_path || '';
  img?.classList.add('hidden');
  document.getElementById('imageLightboxPrev')?.classList.add('hidden');
  document.getElementById('imageLightboxNext')?.classList.add('hidden');
  video.classList.remove('hidden');
  video.dataset.assetId = String(asset.id);
  const title = document.getElementById('imageLightboxTitle');
  const meta = document.getElementById('imageLightboxMeta');
  if (title) title.textContent = asset.filename || '视频';
  if (meta) meta.textContent = [asset.rel_path || '', '流式播放'].filter(Boolean).join(' · ');
  modal.classList.remove('hidden');
  video.onloadedmetadata = () => {
    video.onloadedmetadata = null;
    if (startTime > 0 && Number.isFinite(video.duration)) {
      try { video.currentTime = Math.min(startTime, Math.max(0, video.duration - 0.05)); } catch { /* ignore */ }
    }
  };
  video.src = videoSrcFor(asset);
  try { video.load(); } catch { /* ignore */ }
  video.play().catch(() => {});
}

function stepLightbox(delta) {
  if (!isLightboxOpen() || lightboxMode !== 'image' || lightboxFrames.length <= 1) return;
  lightboxIndex += delta;
  updateLightboxView();
}

function framePreviewSrc(asset, frames) {
  return frames[0] || withToken(`/api/v1/assets/${asset.id}/thumb`);
}

function openCurrentPreviewLightbox() {
  const asset = state.currentAsset;
  if (!asset) return;
  const frames = state.inspectorFrames || [];
  const idx = Math.min(Math.max(0, state.inspectorPreviewIndex), Math.max(0, frames.length - 1));
  if (asset.media_type !== 'video') {
    let src;
    if (!isMobileAsset(asset)) {
      src = withToken(`/api/v1/assets/${asset.id}/media`);
    } else if (isStreamable(asset) && !inspectorStreamImageFailed) {
      const v = encodeURIComponent(asset.fingerprint || asset.preview_key || '1');
      src = withToken(`/api/v1/assets/${asset.id}/media?v=${v}`);
    } else {
      src = framePreviewSrc(asset, frames);
    }
    openImageLightbox([src], 0, asset.rel_path || '');
    return;
  }
  const streamable = isStreamable(asset) && !inspectorVideoFailed;
  const showingFrame = !streamable || state.inspectorPreviewOverride;
  if (!showingFrame || !frames.length) return;
  openImageLightbox(frames, idx, asset.rel_path || '');
}

function videoSrcFor(asset) {
  const v = encodeURIComponent(asset.fingerprint || asset.preview_key || '1');
  if (isMobileAsset(asset)) {
    return withToken(`/api/v1/assets/${asset.id}/media?v=${v}`);
  }
  return withToken(`/api/v1/assets/${asset.id}/media`);
}

function renderSlideshowControls(frames, idx) {
  if (frames.length <= 1) return '';
  return `<div class="slideshow-controls">
    <button class="btn btn-mini" data-slideshow-toggle type="button">${slideshowPlaying ? '⏸ 暂停' : '▶ 关键帧连播'}</button>
    <button class="btn btn-mini" data-frame-step="-1" type="button" title="上一帧">‹</button>
    <span class="frame-counter">${idx + 1} / ${frames.length}</span>
    <button class="btn btn-mini" data-frame-step="1" type="button" title="下一帧">›</button>
  </div>`;
}

function renderPreviewSection(asset, frames, idx) {
  const isVideo = asset.media_type === 'video';
  const mobile = isMobileAsset(asset);
  const streamable = isStreamable(asset);

  if (!isVideo) {
    if (!mobile) {
      return {
        preview: `<img src="${withToken(`/api/v1/assets/${asset.id}/media`)}" alt="${escapeHtml(asset.filename)}" onerror="this.style.display='none';this.parentElement.innerHTML='<div class=&quot;placeholder&quot;>无法加载预览</div>'">`,
        after: '',
      };
    }
    if (streamable && !inspectorStreamImageFailed) {
      const v = encodeURIComponent(asset.fingerprint || asset.preview_key || '1');
      return {
        preview: `<img src="${withToken(`/api/v1/assets/${asset.id}/media?v=${v}`)}" alt="${escapeHtml(asset.filename)}" onerror="window.__inspectorImgFallback && window.__inspectorImgFallback(${asset.id})">`,
        after: '',
      };
    }
    const fallback = framePreviewSrc(asset, frames);
    const hint = !streamable
      ? '当前显示预览图 · 打开手机 App（同一局域网）可查看高清原图'
      : '手机原图流不可用，已回退显示预览图 · 请确认手机端在线';
    return {
      preview: `<img src="${escapeHtml(fallback)}" alt="手机预览图">`,
      after: `<div class="stream-status-hint">${escapeHtml(hint)}</div>`,
    };
  }

  // Video
  const canPlayVideo = streamable && !inspectorVideoFailed;
  const showingFrame = !canPlayVideo || state.inspectorPreviewOverride;
  if (canPlayVideo && !state.inspectorPreviewOverride) {
    return {
      preview: `<video id="inspectorVideo" controls preload="metadata" playsinline src="${videoSrcFor(asset)}" onerror="window.__inspectorVideoFallback && window.__inspectorVideoFallback(${asset.id})"></video>`,
      after: `<div class="preview-actions-row"><button class="btn btn-mini video-zoom-btn" data-video-zoom type="button">⤢ 全屏放大播放</button></div>`,
    };
  }
  if (showingFrame && frames.length) {
    let hint = '';
    if (!streamable && mobile) {
      hint = '手机端未在线 · 打开手机 App（同一局域网）即可直接流式播放原视频';
    } else if (inspectorVideoFailed || !streamable) {
      hint = '原视频流不可用 · 已切换为关键帧预览';
    }
    const backButton = canPlayVideo
      ? `<div class="preview-actions-row"><button class="btn btn-mini" data-video-back type="button">返回视频播放</button></div>`
      : '';
    return {
      preview: `<img src="${escapeHtml(frames[idx] || frames[0])}" alt="视频关键帧">`,
      after: `<div class="stream-status-hint${hint ? '' : ' hidden'}">${escapeHtml(hint)}</div>${backButton}${renderSlideshowControls(frames, idx)}`,
    };
  }
  const emptyHint = mobile && !streamable
    ? '手机端未在线 · 打开手机 App（同一局域网）即可直接流式播放原视频'
    : (inspectorVideoFailed ? '原视频流不可用 · 暂无可预览关键帧' : '暂无可用预览');
  return {
    preview: `<div class="placeholder">${escapeHtml(emptyHint)}</div>`,
    after: renderSlideshowControls(frames, idx),
  };
}

function renderInspector(opts = {}) {
  const preserveTimers = !!opts.preserveTimers;
  if (!preserveTimers) clearInspectorTimers();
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
    const hasScore = Object.prototype.hasOwnProperty.call(scores, c.name) && scores[c.name] !== null && scores[c.name] !== undefined;
    if (c.enabled === false && !hasScore) continue;
    seen.add(c.name);
    const raw = hasScore ? Number(scores[c.name]) : NaN;
    const valid = hasScore && Number.isFinite(raw);
    const pct = valid ? Math.max(0, Math.min(100, c.type === 'score' ? raw * 25 : raw)) : 0;
    const cls = c.name === 'matches_brief' ? ' primary' : c.type === 'exclude' ? ' exclude' : '';
    scoreRows.push(`<div class="score-row${cls}">
      <span>${escapeHtml(c.label || c.name)} <small class="muted">${escapeHtml(c.name)}</small></span>
      <b>${valid ? raw.toFixed(c.type === 'score' ? 1 : 0) : '—'}${c.type === 'score' ? ' / 4' : ''}</b>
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
  const section = renderPreviewSection(asset, frames, idx);
  const framesStrip = isVideo && frames.length > 0
    ? `<div class="frames-strip" id="inspectorFramesStrip">${frames.map((f, i) =>
      `<img src="${f}" data-frame-idx="${i}" class="${i === idx && (override || !isStreamable(asset) || inspectorVideoFailed) ? 'active' : ''}" alt="帧 ${i + 1}">`).join('')}</div>`
    : '';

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
    <div class="preview-box" id="inspectorPreviewBox">${section.preview}</div>
    ${section.after}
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
  closeImageLightbox();
  inspectorStreamImageFailed = false;
  inspectorVideoFailed = false;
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
  window.__inspectorImgFallback = (id) => {
    if (Number(state.currentAssetId) !== Number(id)) return;
    inspectorStreamImageFailed = true;
    renderInspector({ preserveTimers: true });
  };
  window.__inspectorVideoFallback = (id) => {
    if (Number(state.currentAssetId) !== Number(id)) return;
    inspectorVideoFailed = true;
    state.inspectorPreviewOverride = false;
    renderInspector({ preserveTimers: true });
  };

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
  on('mobile-presence-changed', (evt) => {
    const asset = state.currentAsset;
    if (!asset || !isMobileAsset(asset)) return;
    if (evt?.source_id && evt.source_id !== asset.source_id) return;
    if (state.inspectorPreviewOverride) return; // user intentionally chose a frame
    inspectorStreamImageFailed = false;
    inspectorVideoFailed = false;
    if (isLightboxOpen() && lightboxMode === 'video' && evt?.online === false) {
      closeImageLightbox();
    }
    renderInspector();
  });

  document.getElementById('inspectorBody')?.addEventListener('click', (e) => {
    const override = e.target.closest('[data-override]');
    if (override) {
      overrideCurrent(override.dataset.override);
      return;
    }
    if (e.target.closest('[data-video-zoom]')) {
      if (state.currentAsset) openVideoLightbox(state.currentAsset);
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
      return;
    }
    const previewVideo = e.target.closest('#inspectorVideo');
    if (previewVideo) {
      const rect = previewVideo.getBoundingClientRect();
      const localY = e.clientY - rect.top;
      if (localY < rect.height - 52) {
        e.preventDefault();
        if (state.currentAsset) openVideoLightbox(state.currentAsset);
      }
    }
  });
  document.getElementById('inspectorBody')?.addEventListener('dblclick', (e) => {
    const previewVideo = e.target.closest('#inspectorVideo');
    if (previewVideo) {
      e.preventDefault();
      if (state.currentAsset) openVideoLightbox(state.currentAsset);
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
  document.getElementById('imageLightboxVideo')?.addEventListener('error', (e) => {
    const el = e.currentTarget;
    if (!el || !el.getAttribute('src')) return;
    if (!isLightboxOpen() || lightboxMode !== 'video') return;
    closeImageLightbox();
    inspectorVideoFailed = true;
    state.inspectorPreviewOverride = false;
    renderInspector({ preserveTimers: true });
  });
  document.getElementById('imageLightboxImg')?.addEventListener('error', (e) => {
    const img = e.currentTarget;
    if (!img || !isLightboxOpen() || lightboxMode !== 'image') return;
    const asset = state.currentAsset;
    if (!asset || asset.media_type === 'video') return;
    if (!isMobileAsset(asset) || !isStreamable(asset)) return;
    if (img.dataset.fallbackUsed === '1') return;
    const currentSrc = img.getAttribute('src') || '';
    if (!currentSrc.includes(`/api/v1/assets/${asset.id}/media`)) return;
    const fallback = framePreviewSrc(asset, state.inspectorFrames || []);
    if (!fallback) return;
    img.dataset.fallbackUsed = '1';
    img.src = fallback;
    inspectorStreamImageFailed = true;
    renderInspector({ preserveTimers: true });
  });

  document.addEventListener('keydown', (e) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (isLightboxOpen()) {
      if (e.key === 'Escape') { e.preventDefault(); closeImageLightbox(); return; }
      if (lightboxMode === 'image' && e.key === 'ArrowLeft') { e.preventDefault(); stepLightbox(-1); return; }
      if (lightboxMode === 'image' && e.key === 'ArrowRight') { e.preventDefault(); stepLightbox(1); return; }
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
