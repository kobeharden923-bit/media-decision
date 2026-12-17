import { api, withToken, escapeHtml, formatBytes, formatDuration, formatTime } from './api.js';
import { state, emit, on, currentRuleSet, toast } from './state.js';

let detailSeq = 0;

function badgeClass(status) {
  return ['kept', 'review', 'filtered', 'pending', 'error'].includes(status) ? `badge-${status}` : 'badge-muted';
}
function statusLabel(status) {
  return ({ kept: '已保留', review: '待复核', filtered: '已过滤', pending: '待处理', error: '错误' })[status] || status || '未评估';
}

function renderPreviewMarkup(asset, frames, idx, override) {
  const isVideo = asset.media_type === 'video';
  if (override && frames[idx]) {
    return `<img src="${frames[idx]}" alt="关键帧预览">`;
  }
  if (asset.source_id && state.sources.find((s) => s.id === asset.source_id)?.kind === 'mobile') {
    if (frames.length) return `<img src="${frames[idx] || frames[0]}" alt="手机预览帧">`;
    return `<div class="placeholder">手机源已上传元数据，暂无预览帧</div>`;
  }
  if (isVideo) {
    return `<video controls preload="metadata" src="${withToken(`/api/v1/assets/${asset.id}/media`)}"></video>`;
  }
  return `<img src="${withToken(`/api/v1/assets/${asset.id}/media`)}" alt="${escapeHtml(asset.filename)}" onerror="this.style.display='none';this.parentElement.innerHTML='<div class=&quot;placeholder&quot;>无法加载预览</div>'">`;
}

function renderInspector() {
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
    ${frames.length ? `<div class="frames-strip" id="inspectorFramesStrip">${frames.map((f, i) =>
      `<img src="${f}" data-frame-idx="${i}" class="${i === idx && override ? 'active' : ''}" alt="帧 ${i + 1}">`).join('')}</div>` : ''}
    <div class="override-row">
      <button class="btn btn-mini${status === 'kept' ? ' active' : ''}" data-override="kept" type="button">1 · 保留</button>
      <button class="btn btn-mini${status === 'review' ? ' active' : ''}" data-override="review" type="button">2 · 复核</button>
      <button class="btn btn-mini${status === 'filtered' ? ' active' : ''}" data-override="filtered" type="button">3 · 过滤</button>
    </div>
    <div class="stats-line">
      <span>耗时 ${decision?.latency_ms ?? asset.latency_ms ?? 0} ms</span>
      <span>Tokens ${decision?.output_tokens ?? asset.output_tokens ?? 0}</span>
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
  if (!id) {
    state.currentAsset = null;
    state.currentAssetId = null;
    state.inspectorFrames = [];
    renderInspector();
    return;
  }
  state.currentAssetId = id;
  state.currentAsset = null;
  state.inspectorFrames = [];
  state.inspectorPreviewIndex = 0;
  state.inspectorPreviewOverride = false;
  renderInspector();
  const rs = currentRuleSet();
  try {
    const asset = await api(`/api/v1/assets/${id}${rs?.id ? `?rule_set_id=${encodeURIComponent(rs.id)}` : ''}`);
    if (seq !== detailSeq) return;
    state.currentAsset = asset;
    renderInspector();
  } catch (err) {
    if (seq !== detailSeq) return;
    toast(`加载素材详情失败: ${err.message}`, 'error');
    renderInspector();
  }
  try {
    const framesRes = await api(`/api/v1/assets/${id}/frames`);
    if (seq !== detailSeq) return;
    state.inspectorFrames = Array.isArray(framesRes?.frames) ? framesRes.frames : [];
    if (state.currentAsset && framesRes?.duration > 0 && !state.currentAsset.duration) {
      state.currentAsset.duration = framesRes.duration;
    }
    renderInspector();
  } catch {
    if (seq !== detailSeq) return;
    state.inspectorFrames = [];
    renderInspector();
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
  on('asset-focus-changed', renderInspector);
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

  document.getElementById('inspectorBody')?.addEventListener('click', (e) => {
    const override = e.target.closest('[data-override]');
    if (override) {
      overrideCurrent(override.dataset.override);
      return;
    }
    const frame = e.target.closest('[data-frame-idx]');
    if (frame) {
      state.inspectorPreviewIndex = Number(frame.dataset.frameIdx) || 0;
      state.inspectorPreviewOverride = true;
      renderInspector();
    }
  });

  document.addEventListener('keydown', (e) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (document.querySelector('.modal:not(.hidden)')) return;
    if (isEditableTarget(e.target)) return;
    if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') { e.preventDefault(); navigate(-1); return; }
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') { e.preventDefault(); navigate(1); return; }
    if (e.key === '1') { e.preventDefault(); overrideCurrent('kept'); return; }
    if (e.key === '2') { e.preventDefault(); overrideCurrent('review'); return; }
    if (e.key === '3') { e.preventDefault(); overrideCurrent('filtered'); return; }
  });
}
