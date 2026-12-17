import { api, escapeHtml } from './api.js';
import { state, emit, on, persistenceSet, currentRuleSet, toast, confirmAction } from './state.js';

let rerouteTimer = null;
let rerouting = false;

function clone(obj) {
  return JSON.parse(JSON.stringify(obj));
}

function ensureDraft() {
  if (!state.currentRuleSet) {
    state.currentRuleSet = {
      id: '', name: '新建模板', brief: '',
      checks: [{ name: 'matches_brief', label: '核心匹配', type: 'yesno', tag: '', enabled: true }],
      keep_threshold: 75, reject_threshold: 35, exclude_threshold: 65,
    };
  }
  if (!Array.isArray(state.currentRuleSet.checks)) state.currentRuleSet.checks = [];
  return state.currentRuleSet;
}

function markDirty(v = true) {
  state.ruleSetDirty = v;
  const badge = document.getElementById('ruleSetDirtyBadge');
  if (badge) badge.classList.toggle('hidden', !v);
}

function pushUndo() {
  const rs = ensureDraft();
  state.checksUndoStack.push(JSON.stringify(rs.checks || []));
  if (state.checksUndoStack.length > 30) state.checksUndoStack.shift();
  const btn = document.getElementById('undoChecksBtn');
  if (btn) btn.disabled = state.checksUndoStack.length === 0;
}

function renderRatio() {
  const rs = ensureDraft();
  let reject = Math.max(0, Math.min(100, Number(rs.reject_threshold) || 0));
  let keep = Math.max(0, Math.min(100, Number(rs.keep_threshold) || 0));
  if (keep < reject) keep = reject;
  const f = document.getElementById('ratioFiltered');
  const r = document.getElementById('ratioReview');
  const k = document.getElementById('ratioKept');
  if (f) f.style.width = `${reject}%`;
  if (r) r.style.width = `${Math.max(0, keep - reject)}%`;
  if (k) k.style.width = `${Math.max(0, 100 - keep)}%`;
  const rangeText = document.getElementById('reviewRangeText');
  if (rangeText) rangeText.textContent = `${reject} – ${keep}`;
  const ke = document.getElementById('keepThresholdVal');
  const re = document.getElementById('rejectThresholdVal');
  const ee = document.getElementById('excludeThresholdVal');
  if (ke) ke.textContent = String(rs.keep_threshold);
  if (re) re.textContent = String(rs.reject_threshold);
  if (ee) ee.textContent = String(rs.exclude_threshold);
}

function renderRuleSetSelect() {
  const sel = document.getElementById('ruleSetSelect');
  if (!sel) return;
  const rs = ensureDraft();
  const curId = state.currentRuleSetId || '';
  const opts = [];
  if (!curId || !state.ruleSets.some((x) => x.id === curId)) {
    opts.push(`<option value="" selected>${escapeHtml(rs.name || '新建模板')}（未保存）</option>`);
  }
  for (const r of state.ruleSets) {
    const suffix = r.is_builtin ? ' · 内置' : '';
    opts.push(`<option value="${escapeHtml(r.id)}"${r.id === curId ? ' selected' : ''}>${escapeHtml(r.name)}${suffix}</option>`);
  }
  sel.innerHTML = opts.join('');
}

function renderChecksList() {
  const wrap = document.getElementById('checksList');
  if (!wrap) return;
  const rs = ensureDraft();
  if (!rs.checks.length) {
    wrap.innerHTML = '<div class="empty-state">暂无检测项，请添加或自动生成</div>';
  } else {
    wrap.innerHTML = rs.checks.map((c, idx) => {
      const disabledCls = c.enabled === false ? ' disabled' : '';
      const type = c.type || 'yesno';
      const typeOpts = [
        ['yesno', '是非 yesno'],
        ['score', '评分 score'],
        ['exclude', '排除 exclude'],
      ].map(([v, label]) => `<option value="${v}"${type === v ? ' selected' : ''}>${label}</option>`).join('');
      const tagInput = type === 'exclude'
        ? `<input class="check-tag" data-field="tag" data-idx="${idx}" value="${escapeHtml(c.tag || '')}" placeholder="排除标签，如 BLUR（大写，≤12 字符）" autocomplete="off">`
        : '';
      return `<div class="check-item${disabledCls}" data-idx="${idx}">
        <input type="checkbox" data-field="enabled" data-idx="${idx}" ${c.enabled === false ? '' : 'checked'} title="启用/停用">
        <div class="check-main">
          <div class="check-line">
            <input class="check-label" data-field="label" data-idx="${idx}" value="${escapeHtml(c.label || '')}" placeholder="中文说明 / label" autocomplete="off">
          </div>
          <div class="check-line">
            <input class="check-name" data-field="name" data-idx="${idx}" value="${escapeHtml(c.name || '')}" placeholder="snake_case" autocomplete="off">
            <select data-field="type" data-idx="${idx}" title="检测项类型">${typeOpts}</select>
          </div>
          ${tagInput}
        </div>
        <button class="remove-check" data-remove-check="${idx}" type="button" title="删除检测项">✕</button>
      </div>`;
    }).join('');
  }
  const undoBtn = document.getElementById('undoChecksBtn');
  if (undoBtn) undoBtn.disabled = state.checksUndoStack.length === 0;
}

function renderGeneratedPreview() {
  const box = document.getElementById('generatedPreview');
  if (!box) return;
  const list = state.generatedCandidates;
  if (!list || !list.length) {
    box.classList.add('hidden');
    box.innerHTML = '';
    return;
  }
  box.classList.remove('hidden');
  box.innerHTML = `
    <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:4px;">
      <strong>候选检测项（${list.length}）</strong>
      <button class="btn btn-mini" type="button" data-gen-action="dismiss">关闭</button>
    </div>
    ${list.map((c) => `<div class="cand-item">
      <span class="badge badge-muted">${escapeHtml(c.type)}</span>
      <span>${escapeHtml(c.label || c.name)}</span>
      <small class="muted">${escapeHtml(c.name)}${c.tag ? ` · ${escapeHtml(c.tag)}` : ''}</small>
    </div>`).join('')}
    <div style="display:flex;gap:6px;margin-top:6px;">
      <button class="btn btn-mini btn-soft" type="button" data-gen-action="replace">替换当前检测项</button>
      <button class="btn btn-mini" type="button" data-gen-action="append">追加到列表</button>
    </div>`;
}

export function renderRulesets() {
  const rs = ensureDraft();
  renderRuleSetSelect();
  const nameEl = document.getElementById('ruleSetName');
  const briefEl = document.getElementById('ruleSetBrief');
  if (nameEl) nameEl.value = rs.name || '';
  if (briefEl) briefEl.value = rs.brief || '';
  const badge = document.getElementById('ruleSetDirtyBadge');
  if (badge) badge.classList.toggle('hidden', !state.ruleSetDirty);
  const keep = document.getElementById('keepThreshold');
  const reject = document.getElementById('rejectThreshold');
  const exclude = document.getElementById('excludeThreshold');
  if (keep) keep.value = rs.keep_threshold ?? 75;
  if (reject) reject.value = rs.reject_threshold ?? 35;
  if (exclude) exclude.value = rs.exclude_threshold ?? 65;
  const del = document.getElementById('deleteRuleSetBtn');
  if (del) {
    del.disabled = !rs.id || !!rs.is_builtin;
    del.title = rs.is_builtin ? '内置模板不可删除' : '';
  }
  renderChecksList();
  renderRatio();
  renderGeneratedPreview();
}

export function loadRuleSetsIntoDraft() {
  const found = state.ruleSets.find((r) => r.id === state.currentRuleSetId);
  state.currentRuleSet = found ? clone(found) : (state.ruleSets[0] ? clone(state.ruleSets[0]) : null);
  if (state.currentRuleSet) {
    state.currentRuleSetId = state.currentRuleSet.id;
    persistenceSet('ruleset', state.currentRuleSetId);
  }
  state.ruleSetDirty = false;
  state.checksUndoStack = [];
  state.generatedCandidates = null;
  renderRulesets();
}

export async function loadRuleSets(notify = true) {
  const list = await api('/api/v1/rulesets');
  state.ruleSets = Array.isArray(list) ? list : [];
  if (!state.ruleSets.some((r) => r.id === state.currentRuleSetId)) {
    const preferred = state.ruleSets.find((r) => r.id === 'builtin-general-cleanup') || state.ruleSets[0];
    state.currentRuleSetId = preferred?.id || '';
    persistenceSet('ruleset', state.currentRuleSetId);
  }
  loadRuleSetsIntoDraft();
  if (notify) emit('ruleset-changed');
}

function selectRuleSet(id) {
  const found = state.ruleSets.find((r) => r.id === id);
  persistenceSet('ruleset', id);
  if (!found) {
    // "new unsaved" option
    state.currentRuleSetId = '';
    state.currentRuleSet = null;
    state.ruleSetDirty = true;
    state.checksUndoStack = [];
    state.generatedCandidates = null;
    renderRulesets();
    return;
  }
  state.currentRuleSetId = found.id;
  state.currentRuleSet = clone(found);
  state.ruleSetDirty = false;
  state.checksUndoStack = [];
  state.generatedCandidates = null;
  renderRulesets();
  emit('ruleset-changed');
}

function startNewRuleSet() {
  state.currentRuleSetId = '';
  persistenceSet('ruleset', '');
  state.currentRuleSet = {
    id: '', name: '新建模板', brief: '',
    checks: [{ name: 'matches_brief', label: '核心匹配', type: 'yesno', tag: '', enabled: true }],
    keep_threshold: 75, reject_threshold: 35, exclude_threshold: 65,
  };
  state.ruleSetDirty = true;
  state.checksUndoStack = [];
  state.generatedCandidates = null;
  renderRulesets();
  document.getElementById('ruleSetName')?.focus();
}

function nextUniqueCheckName(base) {
  const rs = ensureDraft();
  const names = new Set((rs.checks || []).map((c) => (c.name || '').toLowerCase()));
  let name = base;
  let n = 2;
  while (names.has(name)) {
    name = `${base}_${n++}`;
  }
  return name;
}

function sanitizeIncomingCandidate(c) {
  return {
    name: c.name || 'check',
    label: c.label || c.name || '检测项',
    type: c.type || 'yesno',
    tag: c.tag || '',
    enabled: c.enabled !== false,
  };
}

function applyGenerated(mode) {
  const list = state.generatedCandidates;
  if (!list || !list.length) return;
  const rs = ensureDraft();
  pushUndo();
  const incoming = list.map(sanitizeIncomingCandidate);
  if (mode === 'replace') {
    rs.checks = incoming.slice(0, 8);
  } else {
    const existing = new Set(rs.checks.map((c) => c.name));
    for (const c of incoming) {
      if (rs.checks.length >= 16) break;
      let name = c.name;
      let n = 2;
      while (existing.has(name)) name = `${c.name.slice(0, 28)}_${n++}`;
      c.name = name;
      existing.add(name);
      rs.checks.push(c);
    }
  }
  state.generatedCandidates = null;
  markDirty(true);
  renderRulesets();
}

function scheduleReroute() {
  renderRatio();
  clearTimeout(rerouteTimer);
  const rs = ensureDraft();
  if (!rs.id) return;
  rerouteTimer = setTimeout(async () => {
    if (rerouting) return scheduleReroute();
    rerouting = true;
    try {
      const res = await api(`/api/v1/rulesets/${encodeURIComponent(rs.id)}/reroute`, {
        method: 'POST',
        body: {
          keep_threshold: Number(rs.keep_threshold),
          reject_threshold: Number(rs.reject_threshold),
          exclude_threshold: Number(rs.exclude_threshold),
        },
      });
      const updated = res?.rule_set;
      if (updated) {
        const idx = state.ruleSets.findIndex((r) => r.id === updated.id);
        if (idx >= 0) state.ruleSets[idx] = updated;
        const draft = ensureDraft();
        draft.signature = updated.signature;
        draft.updated_at = updated.updated_at;
        draft.keep_threshold = updated.keep_threshold;
        draft.reject_threshold = updated.reject_threshold;
        draft.exclude_threshold = updated.exclude_threshold;
      }
      emit('ruleset-rerouted', updated);
    } catch (err) {
      toast(`重算分流失败: ${err.message}`, 'error');
    } finally {
      rerouting = false;
    }
  }, 420);
}

async function saveRuleSet() {
  const rs = ensureDraft();
  if (!String(rs.name || '').trim()) return toast('请填写规则模板名称', 'warn');
  if (!Array.isArray(rs.checks) || !rs.checks.length) return toast('至少需要 1 个检测项', 'warn');
  const payload = {
    name: rs.name.trim(),
    brief: rs.brief || '',
    checks: rs.checks.map((c) => ({
      id: c.id || undefined,
      name: c.name,
      label: c.label,
      type: c.type,
      tag: c.type === 'exclude' ? (c.tag || '') : '',
      enabled: c.enabled !== false,
    })),
    keep_threshold: Number(rs.keep_threshold) || 75,
    reject_threshold: Number(rs.reject_threshold) || 35,
    exclude_threshold: Number(rs.exclude_threshold) || 65,
  };
  try {
    let saved;
    if (rs.id) {
      saved = await api(`/api/v1/rulesets/${encodeURIComponent(rs.id)}`, { method: 'PUT', body: payload });
    } else {
      saved = await api('/api/v1/rulesets', { method: 'POST', body: payload });
    }
    const idx = state.ruleSets.findIndex((r) => r.id === saved.id);
    if (idx >= 0) state.ruleSets[idx] = saved; else state.ruleSets.push(saved);
    state.currentRuleSetId = saved.id;
    persistenceSet('ruleset', saved.id);
    state.currentRuleSet = clone(saved);
    state.ruleSetDirty = false;
    state.checksUndoStack = [];
    renderRulesets();
    emit('ruleset-changed');
    toast('规则模板已保存', 'success');
  } catch (err) {
    toast(`保存失败: ${err.message}`, 'error');
  }
}

async function deleteRuleSet() {
  const rs = ensureDraft();
  if (!rs.id) {
    state.currentRuleSet = null;
    state.currentRuleSetId = state.ruleSets[0]?.id || '';
    loadRuleSetsIntoDraft();
    return;
  }
  if (rs.is_builtin) return toast('内置模板不可删除', 'warn');
  const ok = await confirmAction('删除规则模板', `确定删除规则模板「${rs.name}」吗？`, '删除模板');
  if (!ok) return;
  try {
    await api(`/api/v1/rulesets/${encodeURIComponent(rs.id)}`, { method: 'DELETE' });
    toast('规则模板已删除', 'success');
    state.ruleSets = state.ruleSets.filter((r) => r.id !== rs.id);
    state.currentRuleSetId = state.ruleSets[0]?.id || '';
    persistenceSet('ruleset', state.currentRuleSetId);
    loadRuleSetsIntoDraft();
    emit('ruleset-changed');
  } catch (err) {
    toast(`删除失败: ${err.message}`, 'error');
  }
}

async function generateChecks() {
  const rs = ensureDraft();
  const brief = (rs.brief || '').trim();
  if (!brief) return toast('请先在 Brief 中填写筛选需求', 'warn');
  const btn = document.getElementById('generateChecksBtn');
  if (btn) { btn.disabled = true; btn.textContent = '正在根据 Brief 生成检测项…'; }
  try {
    const res = await api('/api/v1/rulesets/generate', { method: 'POST', body: { brief } });
    const checks = Array.isArray(res?.checks) ? res.checks : [];
    if (!checks.length) throw new Error('模型没有返回可用检测项');
    state.generatedCandidates = checks;
    renderGeneratedPreview();
    toast(`已生成 ${checks.length} 个候选检测项，请选择替换或追加`, 'success');
  } catch (err) {
    toast(`生成检测项失败: ${err.message}`, 'error');
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = '根据 Brief 自动生成检测项'; }
  }
}

function preserveName(base) {
  const cleaned = String(base || '').toLowerCase().trim().replace(/[^a-z0-9_]+/g, '_').replace(/^_+|_+$/g, '');
  if (!/^[a-z][a-z0-9_]*$/.test(cleaned)) return nextUniqueCheckName(`check_${ensureDraft().checks.length + 1}`);
  return nextUniqueCheckName(cleaned.slice(0, 32));
}

export function initRulesets() {
  document.getElementById('newRuleSetBtn')?.addEventListener('click', startNewRuleSet);
  document.getElementById('ruleSetSelect')?.addEventListener('change', (e) => selectRuleSet(e.target.value));
  const nameEl = document.getElementById('ruleSetName');
  nameEl?.addEventListener('input', (e) => { ensureDraft().name = e.target.value; markDirty(true); });
  const briefEl = document.getElementById('ruleSetBrief');
  briefEl?.addEventListener('input', (e) => { ensureDraft().brief = e.target.value; markDirty(true); });

  document.getElementById('checksList')?.addEventListener('click', (e) => {
    const removeBtn = e.target.closest('[data-remove-check]');
    if (!removeBtn) return;
    const rs = ensureDraft();
    const idx = Number(removeBtn.dataset.removeCheck);
    pushUndo();
    rs.checks.splice(idx, 1);
    markDirty(true);
    renderChecksList();
    renderRatio();
  });
  document.getElementById('checksList')?.addEventListener('input', (e) => {
    const el = e.target;
    const idx = Number(el.dataset.idx);
    const field = el.dataset.field;
    if (!Number.isFinite(idx) || !field) return;
    const rs = ensureDraft();
    const c = rs.checks[idx];
    if (!c) return;
    if (field === 'enabled') return;
    c[field] = el.value;
    markDirty(true);
  });
  document.getElementById('checksList')?.addEventListener('change', (e) => {
    const el = e.target;
    const idx = Number(el.dataset.idx);
    const field = el.dataset.field;
    if (!Number.isFinite(idx) || !field) return;
    const rs = ensureDraft();
    const c = rs.checks[idx];
    if (!c) return;
    if (field === 'enabled') {
      pushUndo();
      c.enabled = el.checked;
      el.closest('.check-item')?.classList.toggle('disabled', !c.enabled);
      markDirty(true);
    } else if (field === 'type') {
      pushUndo();
      c.type = el.value;
      if (c.type === 'exclude' && !c.tag) {
        c.tag = String(c.name || '').toUpperCase().replace(/[^A-Z0-9_]+/g, '_').slice(0, 12);
      }
      if (c.type !== 'exclude') c.tag = '';
      markDirty(true);
      renderChecksList();
    }
  });

  document.getElementById('addCheckBtn')?.addEventListener('click', () => {
    const rs = ensureDraft();
    pushUndo();
    rs.checks.push({
      name: preserveName(`check_${rs.checks.length + 1}`),
      label: '新检测项', type: 'yesno', tag: '', enabled: true,
    });
    markDirty(true);
    renderChecksList();
  });
  document.getElementById('undoChecksBtn')?.addEventListener('click', () => {
    const prev = state.checksUndoStack.pop();
    if (!prev) return;
    const rs = ensureDraft();
    try { rs.checks = JSON.parse(prev); } catch { /* ignore */ }
    markDirty(true);
    renderChecksList();
    renderRatio();
  });

  document.getElementById('generateChecksBtn')?.addEventListener('click', generateChecks);
  document.getElementById('generatedPreview')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-gen-action]');
    if (!btn) return;
    const action = btn.dataset.genAction;
    if (action === 'dismiss') {
      state.generatedCandidates = null;
      renderGeneratedPreview();
    } else if (action === 'replace' || action === 'append') {
      applyGenerated(action);
    }
  });

  const bindSlider = (id, field) => {
    document.getElementById(id)?.addEventListener('input', (e) => {
      const rs = ensureDraft();
      rs[field] = Number(e.target.value);
      markDirty(true);
      scheduleReroute();
    });
    document.getElementById(id)?.addEventListener('change', (e) => {
      const rs = ensureDraft();
      rs[field] = Number(e.target.value);
      markDirty(true);
      scheduleReroute();
    });
  };
  bindSlider('keepThreshold', 'keep_threshold');
  bindSlider('rejectThreshold', 'reject_threshold');
  bindSlider('excludeThreshold', 'exclude_threshold');

  document.getElementById('saveRuleSetBtn')?.addEventListener('click', saveRuleSet);
  document.getElementById('deleteRuleSetBtn')?.addEventListener('click', deleteRuleSet);

  on('render-ruleset', renderRulesets);
}
