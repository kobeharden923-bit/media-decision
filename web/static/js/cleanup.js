import { api, qs, escapeHtml, formatBytes, formatTime } from './api.js';
import { state, emit, on, currentSource, currentRuleSet, scopeDays, toast, confirmAction } from './state.js';

let activeCleanupTab = 'pending';

function downloadBlob(filename, content, mime) {
  const blob = new Blob([content], { type: mime });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1500);
}

function csvEscape(v) {
  const s = String(v ?? '');
  return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
}

async function fetchAssetsForExport() {
  const src = currentSource();
  if (!src) return [];
  const rs = currentRuleSet();
  const g = state.gallery;
  const all = [];
  let page = 1;
  const pageSize = 500;
  while (all.length < 5000) {
    const params = {
      source_id: src.id,
      rule_set_id: rs?.id || undefined,
      status: g.statusTab,
      page,
      page_size: pageSize,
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
    const res = await api(`/api/v1/assets${qs(params)}`);
    const items = Array.isArray(res?.items) ? res.items : [];
    all.push(...items);
    if (!items.length || all.length >= (res.total || 0) || items.length < pageSize) break;
    page++;
  }
  return all;
}

async function exportAssets(format) {
  try {
    const items = await fetchAssetsForExport();
    const stamp = new Date().toISOString().replace(/[:.]/g, '-');
    if (format === 'json') {
      downloadBlob(`decision-hub-assets-${stamp}.json`, JSON.stringify({
        exported_at: new Date().toISOString(),
        source_id: state.currentSourceId,
        rule_set_id: currentRuleSet()?.id || null,
        total: items.length,
        items,
      }, null, 2), 'application/json;charset=utf-8');
    } else {
      const headers = ['id', 'source_id', 'asset_key', 'filename', 'rel_path', 'folder', 'media_type', 'size', 'duration', 'taken_at', 'state', 'status', 'match_score', 'reason_tag', 'manual_override', 'latency_ms', 'error_msg', 'scores_json'];
      const rows = [headers.join(',')];
      for (const a of items) {
        rows.push([
          a.id, a.source_id, a.asset_key, a.filename, a.rel_path, a.folder, a.media_type,
          a.size, a.duration, a.taken_at, a.state, a.status, a.match_score,
          a.reason_tag, a.manual_override, a.latency_ms, a.error_msg,
          JSON.stringify(a.scores || {}),
        ].map(csvEscape).join(','));
      }
      downloadBlob(`decision-hub-assets-${stamp}.csv`, `\ufeff${rows.join('\r\n')}\r\n`, 'text/csv;charset=utf-8');
    }
    toast(`已导出 ${items.length} 条素材记录（${format.toUpperCase()}）`, 'success');
  } catch (err) {
    toast(`导出失败: ${err.message}`, 'error');
  }
}

function ensureCleanupState() {
  const c = state.cleanup;
  if (!c.pendingStatus) c.pendingStatus = 'filtered';
  return c;
}

function cleanupStatusLabel(status) {
  return ({ kept: '已保留（命中需求）', filtered: '已过滤（未命中/被排除）', review: '待复核' })[status] || status;
}

function cleanupStatusBadge(status) {
  const map = {
    kept: ['badge-kept', '已保留'],
    filtered: ['badge-filtered', '已过滤'],
    review: ['badge-review', '待复核'],
    pending: ['badge-pending', '待处理'],
    error: ['badge-error', '错误'],
  };
  const [cls, label] = map[status] || ['badge-muted', status || '未知'];
  return `<span class="badge ${cls}">${label}</span>`;
}

async function loadPendingList() {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) { c.pending = []; c.pendingLoaded = true; renderCleanupBody(); return; }
  const rs = currentRuleSet();
  try {
    const params = {
      source_id: src.id,
      rule_set_id: rs?.id || undefined,
      status: c.pendingStatus || 'filtered',
      page: 1,
      page_size: 500,
      folder: state.scope.folder || undefined,
      media_type: state.scope.mediaType || undefined,
      since_days: scopeDays() || undefined,
      sort: 'score_desc',
    };
    const res = await api(`/api/v1/assets${qs(params)}`);
    c.pending = Array.isArray(res?.items) ? res.items : [];
    c.pendingLoaded = true;
    const valid = new Set(c.pending.map((a) => a.id));
    for (const id of [...c.selectedCleanup]) {
      if (!valid.has(id)) c.selectedCleanup.delete(id);
    }
  } catch (err) {
    c.pending = [];
    c.pendingLoaded = true;
    toast(`加载待清理清单失败: ${err.message}`, 'error');
  }
  renderCleanupBody();
}

async function loadQueueData() {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) { c.queueLoaded = true; renderCleanupBody(); return; }
  try {
    if (src.kind === 'local') {
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/trash`);
      c.trashEntries = Array.isArray(res?.entries) ? res.entries : [];
      c.trashTotalSize = Number(res?.total_size || 0);
    } else {
      const [pending, confirmed] = await Promise.all([
        api(`/api/v1/mobile/${encodeURIComponent(src.id)}/delete-intents?state=pending`),
        api(`/api/v1/mobile/${encodeURIComponent(src.id)}/delete-intents?state=confirmed_deleted`),
      ]);
      c.intentsPending = Array.isArray(pending) ? pending : [];
      c.intentsConfirmed = Array.isArray(confirmed) ? confirmed : [];
    }
    c.queueLoaded = true;
  } catch (err) {
    c.queueLoaded = true;
    toast(`加载清理队列失败: ${err.message}`, 'error');
  }
  renderCleanupBody();
}

async function loadDuplicatesScan() {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) return;
  try {
    const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/duplicates`, { method: 'POST' });
    c.duplicates = res;
    c.duplicateSelection = new Set();
    for (const group of (res?.groups || [])) {
      const files = group.files || [];
      for (let i = 1; i < files.length; i++) c.duplicateSelection.add(files[i].asset_id);
    }
    renderCleanupBody();
    toast(`发现 ${res.total_groups || 0} 组重复文件，可回收 ${formatBytes(res.reclaimable_bytes || 0)}`, res.total_groups ? 'success' : 'info');
  } catch (err) {
    toast(`扫描重复文件失败: ${err.message}`, 'error');
  }
}

function filteredPendingItems() {
  const c = ensureCleanupState();
  const f = c.filters;
  return c.pending.filter((a) => {
    if (f.reason && (a.reason_tag || '') !== f.reason) return false;
    if (f.folder && (a.folder || '') !== f.folder) return false;
    if (f.maxScore !== '' && Number.isFinite(Number(f.maxScore))) {
      const score = a.match_score === null || a.match_score === undefined ? -1 : Number(a.match_score);
      if (score > Number(f.maxScore)) return false;
    }
    return true;
  });
}

function renderPendingTab(body) {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) { body.innerHTML = '<div class="empty-state">请先选择媒体源</div>'; return; }
  const rs = currentRuleSet();
  const items = filteredPendingItems();
  const reasons = [...new Set(c.pending.map((a) => a.reason_tag || '').filter(Boolean))].sort();
  const folders = [...new Set(c.pending.map((a) => a.folder || ''))].sort();
  const isLocal = src.kind === 'local';
  const status = c.pendingStatus || 'filtered';
  const selectedCount = c.selectedCleanup.size;
  const executeText = isLocal
    ? `移入隔离区 (${selectedCount})`
    : `加入手机待删队列 (${selectedCount})`;
  body.innerHTML = `
    <div class="cleanup-rule-alert" style="font-size:11px;line-height:1.55;padding:7px 9px;border-radius:8px;background:var(--amber-bg);border:1px solid var(--amber-border);color:var(--amber)">
      当前规则：「${escapeHtml(rs?.name || '未选择规则')}」 · 筛选需求：${escapeHtml(rs?.brief || '未设置')} — 请确认要清理的是「已保留（命中需求）」还是「已过滤（未命中/被排除）」
    </div>
    <div class="cleanup-toolbar">
      <select id="cleanupStatusFilter" title="清理清单状态">
        <option value="kept"${status === 'kept' ? ' selected' : ''}>已保留（命中需求）</option>
        <option value="filtered"${status === 'filtered' ? ' selected' : ''}>已过滤（未命中/被排除）</option>
        <option value="review"${status === 'review' ? ' selected' : ''}>待复核</option>
      </select>
      <select id="cleanupReasonFilter">
        <option value="">全部原因标签</option>
        ${reasons.map((r) => `<option value="${escapeHtml(r)}"${c.filters.reason === r ? ' selected' : ''}>${escapeHtml(r)}</option>`).join('')}
      </select>
      <select id="cleanupFolderFilter">
        <option value="">全部目录</option>
        ${folders.map((r) => `<option value="${escapeHtml(r)}"${c.filters.folder === r ? ' selected' : ''}>${escapeHtml(r || '（根目录）')}</option>`).join('')}
      </select>
      <input id="cleanupMaxScore" type="number" placeholder="最高匹配分" value="${escapeHtml(c.filters.maxScore || '')}">
      <button id="cleanupSelectAllBtn" class="btn btn-mini" type="button">全选当前</button>
      <button id="cleanupClearSelectionBtn" class="btn btn-mini" type="button">取消全选</button>
      <button id="cleanupPreviewJsonBtn" class="btn btn-mini" type="button">仅预览导出 JSON 清单</button>
      <button id="cleanupExecuteBtn" class="btn btn-mini ${isLocal ? 'danger-text' : 'btn-soft'}" type="button" ${selectedCount === 0 ? 'disabled' : ''}>${executeText}</button>
    </div>
    <div class="muted" style="font-size:11px">当前列出「${cleanupStatusLabel(status)}」素材 ${items.length} 项（共 ${c.pending.length}） · 已选 ${selectedCount} 项 · ${isLocal ? '移入隔离区可恢复' : '加入后需在手机端确认删除'}</div>
    <div class="cleanup-list">
      ${items.length ? items.map((a) => `<label class="cleanup-item">
        <input type="checkbox" data-cleanup-select="${a.id}" ${c.selectedCleanup.has(a.id) ? 'checked' : ''}>
        <span class="item-main">
          <strong>${escapeHtml(a.filename)}</strong>
          <small>${escapeHtml(a.rel_path || '')} · ${formatBytes(a.size)} · 匹配分 ${a.match_score ?? '—'} · ${escapeHtml(a.reason_tag || '无原因标签')}</small>
        </span>
        ${cleanupStatusBadge(a.status)}
      </label>`).join('') : `<div class="empty-state">当前没有「${cleanupStatusLabel(status)}」状态的素材</div>`}
    </div>`;
}
function renderQueueTab(body) {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) { body.innerHTML = '<div class="empty-state">请先选择媒体源</div>'; return; }
  if (src.kind === 'local') {
    body.innerHTML = `
      <div class="cleanup-toolbar">
        <span class="muted" style="font-size:11px">隔离区 ${c.trashEntries.length} 项 · 占用 ${formatBytes(c.trashTotalSize)}</span>
        <span class="spacer"></span>
        <button id="cleanupRefreshQueueBtn" class="btn btn-mini" type="button">刷新</button>
      </div>
      <div class="cleanup-list">
        ${c.trashEntries.length ? c.trashEntries.map((e) => `<div class="cleanup-item">
          <span class="item-main">
            <strong>${escapeHtml(e.rel_path || e.original_path)}</strong>
            <small>批次 ${escapeHtml(e.batch_id)} · ${formatBytes(e.size)} · ${escapeHtml(formatTime(e.trashed_at))}${e.exists ? '' : ' · 文件缺失'}</small>
          </span>
          <button class="btn btn-mini" data-restore-batch="${escapeHtml(e.batch_id)}" data-restore-path="${escapeHtml(e.trash_path)}" type="button">恢复原位置</button>
          <button class="btn btn-mini danger-text" data-purge-batch="${escapeHtml(e.batch_id)}" data-purge-path="${escapeHtml(e.trash_path)}" data-purge-size="${e.size}" type="button">彻底删除</button>
        </div>`).join('') : '<div class="empty-state">隔离区为空</div>'}
      </div>`;
  } else {
    body.innerHTML = `
      <div class="cleanup-toolbar">
        <span class="muted" style="font-size:11px">手机待删队列：待处理 ${c.intentsPending.length} 项 · 已确认删除 ${c.intentsConfirmed.length} 项</span>
        <span class="spacer"></span>
        <button id="cleanupRefreshQueueBtn" class="btn btn-mini" type="button">刷新</button>
      </div>
      <div class="muted" style="font-size:11px">请在手机 App 中确认删除，或运行 <code>cmd/sim-mobile --execute-delete</code> 执行系统删除后回执。</div>
      <div class="cleanup-list">
        ${c.intentsPending.length ? c.intentsPending.map((it) => `<div class="cleanup-item">
          <span class="item-main">
            <strong>${escapeHtml(it.filename || it.asset_key)}</strong>
            <small>${escapeHtml(it.rel_path || '')} · ${formatBytes(it.size)} · ${escapeHtml(it.reason || '待删除')} · ${escapeHtml(formatTime(it.created_at))}</small>
          </span>
          <span class="badge badge-review">待处理</span>
          <button class="btn btn-mini" data-cancel-intent="${it.id}" type="button">撤销</button>
        </div>`).join('') : '<div class="empty-state">没有待处理的手机删除项</div>'}
      </div>
      ${c.intentsConfirmed.length ? `<div class="section-head" style="margin:8px 0 4px"><h2>已确认删除</h2></div>
        <div class="cleanup-list">${c.intentsConfirmed.map((it) => `<div class="cleanup-item">
          <span class="item-main"><strong>${escapeHtml(it.filename || it.asset_key)}</strong><small>${escapeHtml(it.rel_path || '')} · ${escapeHtml(formatTime(it.resolved_at || it.created_at))}</small></span>
          <span class="badge badge-kept">已删除</span>
        </div>`).join('')}</div>` : ''}`;
  }
}

function renderDuplicatesTab(body) {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) { body.innerHTML = '<div class="empty-state">请先选择媒体源</div>'; return; }
  const res = c.duplicates;
  const isLocal = src.kind === 'local';
  body.innerHTML = `
    <div class="cleanup-toolbar">
      <button id="cleanupScanDuplicatesBtn" class="btn btn-mini btn-soft" type="button">${res ? '重新扫描重复文件' : '扫描重复文件'}</button>
      <span class="spacer"></span>
      ${res ? `<span class="muted" style="font-size:11px">${res.total_groups} 组 · ${res.duplicate_files} 个文件 · 可回收 ${formatBytes(res.reclaimable_bytes || 0)}</span>` : ''}
      ${res && res.groups?.length ? `<button id="cleanupTrashDuplicatesBtn" class="btn btn-mini danger-text" type="button">${isLocal ? '移入隔离区所选副本' : '加入手机待删队列'}</button>` : ''}
    </div>
    <div class="cleanup-list">
      ${!res ? '<div class="empty-state">点击「扫描重复文件」按 大小 → 快速哈希 → 完整 SHA-1 两阶段查重</div>' : ''}
      ${res && !(res.groups || []).length ? '<div class="empty-state">没有发现重复文件</div>' : ''}
      ${(res?.groups || []).map((g, gi) => `<div class="group-card">
        <div class="group-head">
          <strong>重复组 ${gi + 1}</strong>
          <small class="muted">${formatBytes(g.size)} / 每份 · 共 ${g.files.length} 份</small>
        </div>
        <div class="group-files">
          ${g.files.map((f, fi) => `<label class="group-file${fi === 0 ? ' primary' : ''}">
            ${fi === 0 ? '<span class="badge badge-kept">默认保留</span>' : `<input type="checkbox" data-dup-select="${f.asset_id}" ${c.duplicateSelection.has(f.asset_id) ? 'checked' : ''}>`}
            <span>${escapeHtml(f.rel_path || f.name)}</span>
            <small>${escapeHtml(formatTime(f.taken_at))}</small>
          </label>`).join('')}
        </div>
      </div>`).join('')}
    </div>`;
}

function renderCleanupBody() {
  const modal = document.getElementById('cleanupModal');
  if (!modal || modal.classList.contains('hidden')) return;
  document.querySelectorAll('#cleanupTabs button').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.tab === activeCleanupTab);
  });
  const body = document.getElementById('cleanupBody');
  if (!body) return;
  if (activeCleanupTab === 'pending') renderPendingTab(body);
  else if (activeCleanupTab === 'queue') renderQueueTab(body);
  else renderDuplicatesTab(body);
}

export async function openCleanupModal(tab) {
  if (tab) activeCleanupTab = tab;
  const c = ensureCleanupState();
  if (activeCleanupTab === 'pending') {
    const st = state.gallery?.statusTab;
    c.pendingStatus = ['kept', 'filtered', 'review'].includes(st) ? st : 'filtered';
  }
  document.getElementById('cleanupModal')?.classList.remove('hidden');
  renderCleanupBody();
  if (activeCleanupTab === 'pending') await loadPendingList();
  else if (activeCleanupTab === 'queue') await loadQueueData();
  else renderDuplicatesTab(document.getElementById('cleanupBody'));
}

async function executePendingSelection() {
  const src = currentSource();
  const c = ensureCleanupState();
  if (!src) return toast('请先选择媒体源', 'warn');
  const ids = [...c.selectedCleanup];
  if (!ids.length) {
    return toast('请先勾选要清理的素材（或点击「全选当前」）', 'warn');
  }
  if (src.kind === 'local') {
    const ok = await confirmAction('移入隔离区', `确定将 ${ids.length} 个「${cleanupStatusLabel(c.pendingStatus)}」素材移入隔离区吗？可在隔离区恢复。`, '移入隔离区');
    if (!ok) return;
    try {
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/trash`, {
        method: 'POST', body: { asset_ids: ids, reason: 'cleanup_center' },
      });
      const n = (res?.results || []).filter((r) => r.ok).length;
      toast(`已移入隔离区 ${n}/${ids.length} 项`, 'success');
      c.selectedCleanup.clear();
      await loadPendingList();
      emit('refresh-assets');
    } catch (err) {
      toast(`移入隔离区失败: ${err.message}`, 'error');
    }
  } else {
    const items = ids.map((id) => {
      const a = c.pending.find((x) => x.id === id);
      return { asset_id: id, reason: a?.reason_tag || 'cleanup_center', match_score: a?.match_score ?? undefined };
    });
    try {
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/delete-intents`, {
        method: 'POST', body: { items },
      });
      toast(`已加入手机待删队列 ${res?.created ?? ids.length} 项`, 'success');
      c.selectedCleanup.clear();
      await loadPendingList();
      emit('cleanup-refresh');
    } catch (err) {
      toast(`加入手机待删队列失败: ${err.message}`, 'error');
    }
  }
}

function previewPendingJson() {
  const c = ensureCleanupState();
  const items = filteredPendingItems();
  const payload = {
    source_id: state.currentSourceId,
    rule_set_id: currentRuleSet()?.id || null,
    generated_at: new Date().toISOString(),
    count: items.length,
    items: items.map((a) => ({
      asset_id: a.id, filename: a.filename, rel_path: a.rel_path, abs_path: a.abs_path,
      size: a.size, status: a.status, match_score: a.match_score, reason_tag: a.reason_tag,
    })),
  };
  downloadBlob(`cleanup-preview-${Date.now()}.json`, JSON.stringify(payload, null, 2), 'application/json;charset=utf-8');
  toast(`已导出预览清单（${items.length} 项）`, 'success');
}

async function executeDuplicatesSelection() {
  const src = currentSource();
  const c = ensureCleanupState();
  const ids = [...c.duplicateSelection];
  if (!src || !ids.length) return toast('请先勾选要清理的重复副本', 'warn');
  if (src.kind === 'local') {
    const ok = await confirmAction('清理重复副本', `确定将 ${ids.length} 个重复副本移入隔离区吗？每组第一份默认保留。`, '移入隔离区');
    if (!ok) return;
    try {
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/trash`, {
        method: 'POST', body: { asset_ids: ids, reason: 'duplicate_cleanup' },
      });
      const n = (res?.results || []).filter((r) => r.ok).length;
      toast(`已移入隔离区 ${n}/${ids.length} 个重复副本`, 'success');
      await loadDuplicatesScan();
      emit('refresh-assets');
    } catch (err) {
      toast(`清理重复副本失败: ${err.message}`, 'error');
    }
  } else {
    try {
      const items = ids.map((id) => ({ asset_id: id, reason: 'duplicate_cleanup' }));
      const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/delete-intents`, {
        method: 'POST', body: { items },
      });
      toast(`已加入手机待删队列 ${res?.created ?? ids.length} 项`, 'success');
      emit('cleanup-refresh');
    } catch (err) {
      toast(`加入待删队列失败: ${err.message}`, 'error');
    }
  }
}

export function initCleanup() {
  document.getElementById('openCleanupBtn')?.addEventListener('click', () => openCleanupModal('pending'));
  document.querySelectorAll('#cleanupTabs button').forEach((btn) => {
    btn.addEventListener('click', async () => {
      activeCleanupTab = btn.dataset.tab;
      renderCleanupBody();
      if (activeCleanupTab === 'pending') await loadPendingList();
      else if (activeCleanupTab === 'queue') await loadQueueData();
    });
  });

  document.getElementById('cleanupBody')?.addEventListener('click', async (e) => {
    const src = currentSource();
    const c = ensureCleanupState();
    if (e.target.id === 'cleanupPreviewJsonBtn') return previewPendingJson();
    if (e.target.id === 'cleanupExecuteBtn') return executePendingSelection();
    if (e.target.id === 'cleanupSelectAllBtn') {
      for (const a of filteredPendingItems()) c.selectedCleanup.add(a.id);
      renderCleanupBody();
      return;
    }
    if (e.target.id === 'cleanupClearSelectionBtn') {
      c.selectedCleanup.clear();
      renderCleanupBody();
      return;
    }
    if (e.target.id === 'cleanupRefreshQueueBtn') return loadQueueData();
    if (e.target.id === 'cleanupScanDuplicatesBtn') return loadDuplicatesScan();
    if (e.target.id === 'cleanupTrashDuplicatesBtn') return executeDuplicatesSelection();

    const restoreBtn = e.target.closest('[data-restore-batch]');
    if (restoreBtn && src) {
      try {
        const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/restore`, {
          method: 'POST',
          body: { batch_id: restoreBtn.dataset.restoreBatch, trash_path: restoreBtn.dataset.restorePath },
        });
        toast(`已恢复至 ${res.restored_to}${res.renamed ? '（重名已自动改名）' : ''}`, 'success');
        await loadQueueData();
        emit('refresh-assets');
      } catch (err) {
        toast(`恢复失败: ${err.message}`, 'error');
      }
      return;
    }
    const purgeBtn = e.target.closest('[data-purge-batch]');
    if (purgeBtn && src) {
      const ok = await confirmAction('彻底删除隔离文件', '此操作不可恢复！确定永久删除该隔离文件吗？', '彻底删除');
      if (!ok) return;
      try {
        const res = await api(`/api/v1/sources/${encodeURIComponent(src.id)}/purge`, {
          method: 'POST',
          body: { batch_id: purgeBtn.dataset.purgeBatch, trash_path: purgeBtn.dataset.purgePath },
        });
        toast(`已彻底删除，释放 ${formatBytes(res.freed_bytes || 0)}`, 'success');
        await loadQueueData();
        emit('refresh-assets');
      } catch (err) {
        toast(`彻底删除失败: ${err.message}`, 'error');
      }
      return;
    }
    const cancelBtn = e.target.closest('[data-cancel-intent]');
    if (cancelBtn && src) {
      try {
        await api(`/api/v1/sources/${encodeURIComponent(src.id)}/delete-intents/${cancelBtn.dataset.cancelIntent}`, { method: 'DELETE' });
        toast('已撤销待删项', 'success');
        await loadQueueData();
        emit('refresh-assets');
      } catch (err) {
        toast(`撤销失败: ${err.message}`, 'error');
      }
    }
  });

  document.getElementById('cleanupBody')?.addEventListener('input', (e) => {
    const c = ensureCleanupState();
    if (e.target.id === 'cleanupReasonFilter') { c.filters.reason = e.target.value; renderCleanupBody(); }
    else if (e.target.id === 'cleanupFolderFilter') { c.filters.folder = e.target.value; renderCleanupBody(); }
    else if (e.target.id === 'cleanupMaxScore') { c.filters.maxScore = e.target.value; renderCleanupBody(); }
  });
  document.getElementById('cleanupBody')?.addEventListener('change', (e) => {
    const c = ensureCleanupState();
    if (e.target.id === 'cleanupStatusFilter') {
      c.pendingStatus = ['kept', 'filtered', 'review'].includes(e.target.value) ? e.target.value : 'filtered';
      c.selectedCleanup.clear();
      loadPendingList();
      return;
    }
    const sel = e.target.closest('[data-cleanup-select]');
    if (sel) {
      const id = Number(sel.dataset.cleanupSelect);
      if (sel.checked) c.selectedCleanup.add(id); else c.selectedCleanup.delete(id);
      renderCleanupBody();
      return;
    }
    const dup = e.target.closest('[data-dup-select]');
    if (dup) {
      const id = Number(dup.dataset.dupSelect);
      if (dup.checked) c.duplicateSelection.add(id); else c.duplicateSelection.delete(id);
    }
  });

  // Export menu
  const exportBtn = document.getElementById('exportMenuBtn');
  const exportMenu = document.getElementById('exportMenu');
  exportBtn?.addEventListener('click', (e) => {
    e.stopPropagation();
    exportMenu?.classList.toggle('hidden');
  });
  document.getElementById('exportJsonBtn')?.addEventListener('click', () => {
    exportMenu?.classList.add('hidden');
    exportAssets('json');
  });
  document.getElementById('exportCsvBtn')?.addEventListener('click', () => {
    exportMenu?.classList.add('hidden');
    exportAssets('csv');
  });
  document.addEventListener('click', () => exportMenu?.classList.add('hidden'));

  on('cleanup-refresh', () => {
    const modal = document.getElementById('cleanupModal');
    if (!modal || modal.classList.contains('hidden')) return;
    if (activeCleanupTab === 'pending') loadPendingList();
    else if (activeCleanupTab === 'queue') loadQueueData();
  });
  on('source-changed', () => {
    state.cleanup.pending = [];
    state.cleanup.pendingLoaded = false;
    state.cleanup.trashEntries = [];
    state.cleanup.queueLoaded = false;
    state.cleanup.duplicates = null;
    state.cleanup.duplicateSelection = new Set();
    state.cleanup.selectedCleanup = new Set();
  });
}
