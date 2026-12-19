import { api, qs, withToken, escapeHtml, formatBytes } from './api.js';
import { state, emit, on, currentSource, currentRuleSet, scopeDays, toast, confirmAction } from './state.js';

let loading = false;
let pendingReload = false;
let searchTimer = null;
let checkFilterOpen = false;

function renderCheckFilterState() {
  const row = document.getElementById('checkFilterRow');
  const btn = document.getElementById('toggleCheckFilterBtn');
  const active = Boolean(state.gallery.checkName || state.gallery.checkMin !== '');
  if (row) row.classList.toggle('hidden', !checkFilterOpen);
  if (btn) {
    btn.classList.toggle('active', checkFilterOpen || active);
    btn.setAttribute('aria-expanded', String(checkFilterOpen));
    const arrow = checkFilterOpen ? '▴' : '▾';
    btn.textContent = active ? `检测项筛查 · 已启用 ${arrow}` : `检测项筛查 ${arrow}`;
  }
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
}

function renderBatchButtons() {
  const src = currentSource();
  const isLocal = !src || src.kind === 'local';
  const trashBtn = document.getElementById('batchTrashBtn');
  const intentBtn = document.getElementById('batchIntentBtn');
  if (trashBtn) trashBtn.classList.toggle('hidden', !isLocal);
  if (intentBtn) intentBtn.classList.toggle('hidden', isLocal);
}

function renderSelectionState() {
  const count = state.selected.size;
  const summary = document.getElementById('selectionSummary');
  if (summary) summary.textContent = `已选 ${count} 项`;
  const batchRow = document.getElementById('batchRow');
  if (batchRow) batchRow.classList.toggle('hidden', count === 0);
  const selectPageBtn = document.getElementById('selectPageBtn');
  if (selectPageBtn) selectPageBtn.classList.toggle('hidden', count > 0);
  renderBatchButtons();
  document.querySelectorAll('#galleryGrid .asset-card').forEach((card) => {
    const id = Number(card.dataset.assetId);
    const checked = state.selected.has(id);
    card.classList.toggle('selected', checked || state.currentAssetId === id);
    const box = card.querySelector('.asset-check input');
    if (box) box.checked = checked;
  });
}

function renderGalleryGrid() {
  const grid = document.getElementById('galleryGrid');
  const empty = document.getElementById('galleryEmpty');
  if (!grid) return;
  const items = state.gallery.items || [];
  grid.classList.toggle('compact', state.gallery.density === 'compact');
  const densityBtn = document.getElementById('densityBtn');
  if (densityBtn) densityBtn.textContent = state.gallery.density === 'compact' ? '密度：紧凑' : '密度：标准';
  if (!items.length) {
    grid.innerHTML = '';
    if (empty) empty.classList.remove('hidden');
  } else {
    if (empty) empty.classList.add('hidden');
    grid.innerHTML = items.map((a) => {
      const selected = state.selected.has(a.id);
      const active = state.currentAssetId === a.id;
      const thumb = withToken(`/api/v1/assets/${a.id}/thumb${a.preview_key ? `?v=${encodeURIComponent(a.preview_key)}` : ''}`);
      const score = a.match_score === null || a.match_score === undefined ? '—' : String(a.match_score);
      const reason = a.reason_tag || a.error_msg || (a.status === 'pending' ? '尚未评估' : '');
      const typeLabel = a.media_type === 'video' ? '▶ 视频' : '▧ 图片';
      const duration = a.media_type === 'video' && a.duration > 0 ? ` · ${Number(a.duration).toFixed(1)}s` : '';
      return `<article class="asset-card${selected || active ? ' selected' : ''}" data-asset-id="${a.id}">
        <div class="asset-thumb">
          <label class="asset-check" title="选择">
            <input type="checkbox" data-select-asset="${a.id}" ${selected ? 'checked' : ''}>
          </label>
          <span class="asset-score">${escapeHtml(score)}</span>
          <span class="asset-type">${typeLabel}</span>
          <img src="${thumb}" loading="lazy" alt="${escapeHtml(a.filename)}" onerror="this.style.display='none';this.parentElement.insertAdjacentHTML('beforeend','<span class=&quot;thumb-placeholder&quot;>▧</span>')">
        </div>
        <div class="asset-meta">
          <div class="asset-name" title="${escapeHtml(a.rel_path || a.filename)}">${escapeHtml(a.filename)}</div>
          <div class="asset-sub">${badgeForStatus(a.status)}<span>${formatBytes(a.size)}${duration}</span></div>
          ${reason ? `<div class="asset-reason">${escapeHtml(reason)}${a.manual_override ? ' · 人工' : ''}</div>` : ''}
        </div>
      </article>`;
    }).join('');
  }
  renderPagination();
  renderSelectionState();
}

function renderPagination() {
  const g = state.gallery;
  const totalPages = Math.max(1, Math.ceil((g.total || 0) / (g.pageSize || 48)));
  const info = document.getElementById('pageInfo');
  if (info) info.textContent = `第 ${g.page} / ${totalPages} 页 · 共 ${g.total} 项`;
  const prev = document.getElementById('prevPageBtn');
  const next = document.getElementById('nextPageBtn');
  if (prev) prev.disabled = g.page <= 1;
  if (next) next.disabled = g.page >= totalPages;
}

export async function loadAssets() {
  if (!state.currentSourceId) {
    state.gallery.items = [];
    state.gallery.total = 0;
    state.gallery.counts = { all: 0, kept: 0, review: 0, filtered: 0, pending: 0, error: 0 };
    renderStatusTabs();
    renderGalleryGrid();
    return;
  }
  if (loading) {
    pendingReload = true;
    return;
  }
  loading = true;
  state.gallery.loading = true;
  const g = state.gallery;
  const rs = currentRuleSet();
  const params = {
    source_id: state.currentSourceId,
    rule_set_id: rs?.id || undefined,
    status: g.statusTab,
    page: g.page,
    page_size: g.pageSize,
    folder: state.scope.folder || undefined,
    media_type: state.scope.mediaType || undefined,
    since_days: scopeDays() || undefined,
    q: g.q || undefined,
    sort: g.sort || undefined,
  };
  if (g.checkName) {
    params.check_name = g.checkName;
    if (g.checkMin !== '' && g.checkMin !== null && g.checkMin !== undefined) params.check_min = g.checkMin;
  }
  try {
    const page = await api(`/api/v1/assets${qs(params)}`);
    state.gallery.items = Array.isArray(page?.items) ? page.items : [];
    state.gallery.total = Number(page?.total || 0);
    state.gallery.page = Number(page?.page || g.page);
    state.gallery.pageSize = Number(page?.page_size || g.pageSize);
    if (page?.counts) state.gallery.counts = page.counts;
    const itemIds = new Set(state.gallery.items.map((a) => a.id));
    for (const id of [...state.selected]) {
      if (!itemIds.has(id)) state.selected.delete(id);
    }
    renderStatusTabs();
    renderGalleryGrid();
  } catch (err) {
    toast(`加载素材失败: ${err.message}`, 'error');
    state.gallery.items = [];
    state.gallery.total = 0;
    renderStatusTabs();
    renderGalleryGrid();
  } finally {
    loading = false;
    state.gallery.loading = false;
    if (pendingReload) {
      pendingReload = false;
      setTimeout(loadAssets, 120);
    }
  }
}

function changePage(delta) {
  const totalPages = Math.max(1, Math.ceil(state.gallery.total / state.gallery.pageSize));
  const next = Math.min(totalPages, Math.max(1, state.gallery.page + delta));
  if (next === state.gallery.page) return;
  state.gallery.page = next;
  state.selected.clear();
  loadAssets();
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
    emit('select-asset', null);
    await loadAssets();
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
    emit('cleanup-refresh');
    await loadAssets();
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
  state.gallery.page = 1;
  renderCheckFilterState();
  loadAssets();
}

export function initGallery() {
  document.getElementById('statusTabs')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-status]');
    if (!btn) return;
    state.gallery.statusTab = btn.dataset.status;
    state.gallery.page = 1;
    state.selected.clear();
    renderStatusTabs();
    loadAssets();
  });
  document.getElementById('gallerySearch')?.addEventListener('input', (e) => {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      state.gallery.q = e.target.value.trim();
      state.gallery.page = 1;
      loadAssets();
    }, 300);
  });
  document.getElementById('gallerySort')?.addEventListener('change', (e) => {
    state.gallery.sort = e.target.value;
    state.gallery.page = 1;
    loadAssets();
  });
  document.getElementById('densityBtn')?.addEventListener('click', () => {
    state.gallery.density = state.gallery.density === 'compact' ? 'normal' : 'compact';
    renderGalleryGrid();
  });
  document.getElementById('toggleCheckFilterBtn')?.addEventListener('click', () => {
    checkFilterOpen = !checkFilterOpen;
    renderCheckFilterState();
  });
  document.getElementById('applyCheckFilterBtn')?.addEventListener('click', applyCheckFilter);
  document.getElementById('clearCheckFilterBtn')?.addEventListener('click', () => {
    const nameEl = document.getElementById('checkFilterName');
    const minEl = document.getElementById('checkFilterMin');
    if (nameEl) nameEl.value = '';
    if (minEl) minEl.value = '';
    state.gallery.checkName = '';
    state.gallery.checkMin = '';
    state.gallery.page = 1;
    renderCheckFilterState();
    loadAssets();
  });
  document.getElementById('checkFilterName')?.addEventListener('change', () => {
    if (state.gallery.checkMin !== '') applyCheckFilter();
  });
  document.getElementById('checkFilterMin')?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') applyCheckFilter();
  });

  document.getElementById('prevPageBtn')?.addEventListener('click', () => changePage(-1));
  document.getElementById('nextPageBtn')?.addEventListener('click', () => changePage(1));
  document.getElementById('pageSizeSelect')?.addEventListener('change', (e) => {
    state.gallery.pageSize = Number(e.target.value) || 48;
    state.gallery.page = 1;
    state.selected.clear();
    loadAssets();
  });
  const selectCurrentPage = () => {
    for (const item of state.gallery.items) state.selected.add(item.id);
    renderSelectionState();
  };
  document.getElementById('selectPageBtn')?.addEventListener('click', selectCurrentPage);
  document.getElementById('batchSelectPageBtn')?.addEventListener('click', selectCurrentPage);
  document.getElementById('clearSelectionBtn')?.addEventListener('click', () => {
    state.selected.clear();
    renderSelectionState();
  });
  document.getElementById('batchTrashBtn')?.addEventListener('click', batchTrash);
  document.getElementById('batchIntentBtn')?.addEventListener('click', batchIntents);

  document.getElementById('galleryGrid')?.addEventListener('click', (e) => {
    const checkbox = e.target.closest('[data-select-asset]');
    if (checkbox) {
      e.stopPropagation();
      const id = Number(checkbox.dataset.selectAsset);
      if (checkbox.checked) state.selected.add(id); else state.selected.delete(id);
      renderSelectionState();
      return;
    }
    const card = e.target.closest('[data-asset-id]');
    if (!card) return;
    const id = Number(card.dataset.assetId);
    emit('select-asset', id);
    renderSelectionState();
  });

  on('refresh-assets', () => loadAssets());
  on('scope-changed', () => { state.gallery.page = 1; loadAssets(); });
  on('source-changed', () => {
    renderBatchButtons();
    updateCheckFilterOptions();
    state.gallery.page = 1;
    loadAssets();
  });
  on('ruleset-changed', () => {
    updateCheckFilterOptions();
    state.gallery.page = 1;
    loadAssets();
  });
  on('ruleset-rerouted', () => {
    updateCheckFilterOptions();
    loadAssets();
  });
  on('selection-changed', renderSelectionState);
  on('asset-focus-changed', renderSelectionState);
  on('render-sources', renderBatchButtons);
  renderCheckFilterState();
  renderBatchButtons();
}
