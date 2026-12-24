import { api, escapeHtml, withToken } from './api.js';
import { formatReasonDisplay } from './provenance.js';
import { state, emit, on, persistenceSet, toast, confirmAction } from './state.js';

let rerouteTimer = null;
let rerouting = false;

function clone(obj) {
  return obj === null || obj === undefined ? obj : JSON.parse(JSON.stringify(obj));
}

function numOr(v, fallback) {
  const n = Number(v);
  return Number.isFinite(n) ? n : fallback;
}

const ROUTING_MODES = ['weighted', 'or', 'and', 'primary'];

function normalizeRoutingMode(mode) {
  const m = String(mode || '').trim().toLowerCase();
  if (m === 'auto' || m === '') return 'weighted';
  return ROUTING_MODES.includes(m) ? m : 'weighted';
}

function normalizeRouting(routing) {
  const out = { mode: normalizeRoutingMode(routing?.mode) };
  if (routing?.calibration) out.calibration = clone(routing.calibration);
  return out;
}

function routingModeLabel(mode) {
  return ({
    weighted: '综合加权',
    or: '宽松召回 OR',
    and: '严格匹配 AND',
    primary: '仅核心匹配',
  })[normalizeRoutingMode(mode)] || '综合加权';
}

const STRICTNESS_PRESETS = {
  loose: { keep_threshold: 65, reject_threshold: 25, exclude_threshold: 75, mode: 'or', label: '宽松（少漏）' },
  balanced: { keep_threshold: 75, reject_threshold: 35, exclude_threshold: 65, mode: 'weighted', label: '均衡（推荐）' },
  strict: { keep_threshold: 85, reject_threshold: 45, exclude_threshold: 55, mode: 'and', label: '严格（精选）' },
};

function detectStrictness(rs) {
  if (!rs) return null;
  const keep = numOr(rs.keep_threshold, 75);
  const reject = numOr(rs.reject_threshold, 35);
  const exclude = numOr(rs.exclude_threshold, 65);
  const mode = normalizeRoutingMode(rs.routing?.mode);
  for (const [key, preset] of Object.entries(STRICTNESS_PRESETS)) {
    if (keep === preset.keep_threshold && reject === preset.reject_threshold && exclude === preset.exclude_threshold && mode === preset.mode) {
      return key;
    }
  }
  return null;
}

function renderStrictness() {
  const wrap = document.getElementById('strictnessControl');
  if (!wrap) return;
  const rs = ensureWorkingRule();
  const activeKey = detectStrictness(rs);
  wrap.querySelectorAll('[data-strictness]').forEach((btn) => {
    const active = btn.dataset.strictness === activeKey;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', String(active));
  });
}

function renderAdvancedSummary() {
  const rs = ensureWorkingRule();
  const text = document.getElementById('advancedRuleSummaryText');
  const dirtyDot = document.getElementById('advancedRuleCalibrationDot');
  const details = document.getElementById('advancedRuleDetails');
  const enabledCount = (Array.isArray(rs.checks) ? rs.checks : []).filter((c) => c && c.enabled !== false).length;
  const mode = normalizeRoutingMode(rs.routing?.mode);
  const calibrated = Boolean(state.activeRule?.routing?.calibration);
  const custom = detectStrictness(rs) === null;
  const parts = ['高级规则', `${enabledCount} 项检测`, routingModeLabel(mode)];
  if (calibrated) parts.push('已校准');
  if (custom) parts.push('已自定义');
  if (text) text.textContent = parts.join(' · ');
  const dirty = Boolean(state.workingDirty || state.thresholdDirty);
  if (dirtyDot) dirtyDot.classList.toggle('hidden', !calibrated);
  if (details) {
    details.classList.toggle('has-dirty', dirty);
    details.classList.toggle('has-calibration', calibrated);
  }
}

function blankWorkingRule() {
  return {
    id: state.activeRule?.id || '',
    name: state.activeRule?.name || '当前筛选规则',
    brief: '',
    checks: [{ name: 'matches_brief', label: '核心匹配', type: 'yesno', tag: '', enabled: true }],
    keep_threshold: 75,
    reject_threshold: 35,
    exclude_threshold: 65,
    routing: { mode: 'weighted' },
    signature: '',
  };
}

function ensureWorkingRule() {
  if (!state.workingRule) {
    state.workingRule = state.activeRule ? clone(state.activeRule) : blankWorkingRule();
  }
  if (!Array.isArray(state.workingRule.checks)) state.workingRule.checks = [];
  state.workingRule.brief = state.workingRule.brief || '';
  state.workingRule.keep_threshold = numOr(state.workingRule.keep_threshold, 75);
  state.workingRule.reject_threshold = numOr(state.workingRule.reject_threshold, 35);
  state.workingRule.exclude_threshold = numOr(state.workingRule.exclude_threshold, 65);
  state.workingRule.routing = normalizeRouting(state.workingRule.routing);
  return state.workingRule;
}

function selectedTemplate() {
  return state.ruleSets.find((r) => r.id === state.selectedTemplateId) || null;
}

function ruleContentSnapshot(rs) {
  return JSON.stringify({
    brief: String(rs?.brief || '').trim(),
    keep_threshold: numOr(rs?.keep_threshold, 75),
    reject_threshold: numOr(rs?.reject_threshold, 35),
    exclude_threshold: numOr(rs?.exclude_threshold, 65),
    routing: normalizeRouting(rs?.routing),
    checks: (Array.isArray(rs?.checks) ? rs.checks : []).map((c) => ({
      name: String(c.name || '').trim(),
      label: String(c.label || '').trim(),
      type: c.type || 'yesno',
      tag: c.type === 'exclude' ? String(c.tag || '').trim().toUpperCase() : '',
      enabled: c.enabled !== false,
    })),
  });
}

function markWorkingDirty(v = true) {
  state.workingDirty = v;
  renderWorkingState();
}

function markThresholdDirty(v = true) {
  state.thresholdDirty = v;
  renderWorkingState();
}

function renderWorkingState() {
  const badge = document.getElementById('workingRuleDirtyBadge');
  const dirty = Boolean(state.workingDirty || state.thresholdDirty);
  if (badge) {
    badge.classList.toggle('hidden', !dirty);
    if (dirty) badge.textContent = '未应用';
  }
  const applyBtn = document.getElementById('applyWorkingRuleBtn');
  if (applyBtn) {
    applyBtn.disabled = !dirty;
    applyBtn.textContent = dirty ? '仅保存规则（不立即筛选）' : '当前规则已生效';
  }
  renderTemplateHint();
  renderTemplateActions();
  renderAdvancedSummary();
}

function renderTemplateHint() {
  const hint = document.getElementById('templateSourceHint');
  if (!hint) return;
  const tpl = selectedTemplate();
  if (!tpl) {
    hint.textContent = '自定义筛选规则';
    return;
  }
  const working = ensureWorkingRule();
  if (ruleContentSnapshot(tpl) === ruleContentSnapshot(working)) {
    hint.textContent = `与模板「${tpl.name}」一致`;
  } else {
    hint.textContent = `基于「${tpl.name}」· 已调整，不影响原模板`;
  }
}

function renderTemplateActions() {
  const tpl = selectedTemplate();
  const isCustom = Boolean(tpl && !tpl.is_builtin);
  const working = ensureWorkingRule();
  const adjusted = Boolean(tpl && ruleContentSnapshot(tpl) !== ruleContentSnapshot(working));
  const reloadBtn = document.getElementById('reloadTemplateBtn');
  if (reloadBtn) {
    reloadBtn.classList.toggle('hidden', !adjusted);
    reloadBtn.disabled = !adjusted;
    reloadBtn.title = adjusted ? `将模板「${tpl.name}」载入当前工作区规则` : '';
  }
  const updateBtn = document.getElementById('updateTemplateBtn');
  const deleteBtn = document.getElementById('deleteTemplateBtn');
  if (updateBtn) {
    updateBtn.classList.toggle('hidden', !isCustom);
    updateBtn.disabled = !isCustom;
    updateBtn.title = isCustom ? '将当前 Brief、检测项与阈值写入所选自定义模板' : '内置模板严格只读，请使用「存为新模板」';
  }
  if (deleteBtn) {
    deleteBtn.classList.toggle('hidden', !isCustom);
    deleteBtn.disabled = !isCustom;
    deleteBtn.title = isCustom ? '删除所选自定义模板（不影响当前筛选规则）' : '内置模板不可删除';
  }
}

function renderRatio() {
  const rs = ensureWorkingRule();
  let reject = Math.max(0, Math.min(100, numOr(rs.reject_threshold, 35)));
  let keep = Math.max(0, Math.min(100, numOr(rs.keep_threshold, 75)));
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

function renderTemplateSelect() {
  const sel = document.getElementById('ruleTemplateSelect');
  if (!sel) return;
  const validSelected = state.ruleSets.some((r) => r.id === state.selectedTemplateId) ? state.selectedTemplateId : '';
  const opts = [];
  if (!state.ruleSets.length) {
    opts.push('<option value="">自定义筛选规则</option>');
  } else {
    for (const r of state.ruleSets) {
      const suffix = r.is_builtin ? ' · 内置' : '';
      opts.push(`<option value="${escapeHtml(r.id)}"${r.id === validSelected ? ' selected' : ''}>${escapeHtml(r.name)}${suffix}</option>`);
    }
  }
  sel.innerHTML = opts.join('');
  if (validSelected) sel.value = validSelected;
}

function renderChecksList() {
  const wrap = document.getElementById('checksList');
  if (!wrap) return;
  const rs = ensureWorkingRule();
  if (!rs.checks.length) {
    wrap.innerHTML = '<div class="empty-state">暂无检测项，请添加或自动生成</div>';
  } else {
    wrap.innerHTML = rs.checks.map((c, idx) => {
      const disabledCls = c.enabled === false ? ' disabled' : '';
      const type = c.type || 'yesno';
      const typeOpts = [
        ['yesno', '匹配'],
        ['score', '评分'],
        ['exclude', '排除'],
      ].map(([v, label]) => `<option value="${v}"${type === v ? ' selected' : ''}>${label}</option>`).join('');
      const tagInput = type === 'exclude'
        ? `<input class="check-tag" data-field="tag" data-idx="${idx}" value="${escapeHtml(c.tag || '')}" placeholder="排除标签，如 MOIRE（大写，≤12 字符）" autocomplete="off">`
        : '';
      return `<div class="check-item${disabledCls}" data-idx="${idx}">
        <input type="checkbox" data-field="enabled" data-idx="${idx}" ${c.enabled === false ? '' : 'checked'} title="启用/停用">
        <div class="check-main">
          <div class="check-line check-main-line">
            <textarea class="check-label" rows="1" data-field="label" data-idx="${idx}" placeholder="中文描述（这项检测想判断什么）" title="${escapeHtml(c.label || '')}">${escapeHtml(c.label || '')}</textarea>
            <select class="check-type" data-field="type" data-idx="${idx}" title="检测项类型（匹配 / 评分 / 排除）">${typeOpts}</select>
          </div>
          ${tagInput}
          <details class="check-tech-details">
            <summary>高级：检测项标识</summary>
            <input class="check-name" data-field="name" data-idx="${idx}" value="${escapeHtml(c.name || '')}" placeholder="snake_case" title="${escapeHtml(c.name || '')}" autocomplete="off">
          </details>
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
  const recommendedMode = normalizeRoutingMode(state.generatedRoutingMode || 'weighted');
  box.innerHTML = `
    <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:4px;">
      <strong>候选检测项（${list.length}）</strong>
      <button class="btn btn-mini" type="button" data-gen-action="dismiss">关闭</button>
    </div>
    <div class="generated-routing" style="display:flex;align-items:center;gap:5px;margin-bottom:5px;font-size:10px;color:var(--text-secondary);">
      <span class="badge badge-muted">推荐分流</span>
      <span>${escapeHtml(routingModeLabel(recommendedMode))}（${escapeHtml(recommendedMode)}）</span>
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

function renderRoutingControls() {
  const rs = ensureWorkingRule();
  const sel = document.getElementById('routingModeSelect');
  if (sel) sel.value = normalizeRoutingMode(rs.routing?.mode);
  const badge = document.getElementById('calibrationRuleBadge');
  const text = document.getElementById('calibrationRuleBadgeText');
  const cal = state.activeRule?.routing?.calibration;
  if (!badge || !text) return;
  if (cal) {
    const n = Number(cal.manual_kept_count || 0) + Number(cal.manual_filtered_count || 0);
    badge.classList.remove('hidden');
    text.textContent = `已按 ${n} 次校正自动优化`;
    badge.title = cal.summary || '';
  } else {
    badge.classList.add('hidden');
    badge.removeAttribute('title');
  }
}

export function renderRulesets() {
  const rs = ensureWorkingRule();
  renderTemplateSelect();
  const briefEl = document.getElementById('ruleSetBrief');
  if (briefEl) briefEl.value = rs.brief || '';
  const keep = document.getElementById('keepThreshold');
  const reject = document.getElementById('rejectThreshold');
  const exclude = document.getElementById('excludeThreshold');
  if (keep) keep.value = rs.keep_threshold;
  if (reject) reject.value = rs.reject_threshold;
  if (exclude) exclude.value = rs.exclude_threshold;
  renderRoutingControls();
  renderChecksList();
  renderRatio();
  renderStrictness();
  renderGeneratedPreview();
  renderWorkingState();
  renderAdvancedSummary();
}

function pushUndo() {
  const rs = ensureWorkingRule();
  state.checksUndoStack.push(JSON.stringify(rs.checks || []));
  if (state.checksUndoStack.length > 30) state.checksUndoStack.shift();
  const btn = document.getElementById('undoChecksBtn');
  if (btn) btn.disabled = state.checksUndoStack.length === 0;
}

function nextUniqueCheckName(base) {
  const rs = ensureWorkingRule();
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
  const rs = ensureWorkingRule();
  pushUndo();
  const incoming = list.map(sanitizeIncomingCandidate);
  if (mode === 'replace') {
    rs.checks = incoming.slice(0, 8);
    rs.routing = normalizeRouting({
      ...(rs.routing || {}),
      mode: normalizeRoutingMode(state.generatedRoutingMode || 'weighted'),
    });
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
  state.generatedRoutingMode = null;
  state.briefDirtyForAutoGen = false;
  state.lastGeneratedBrief = String(rs.brief || '').trim();
  state.strictnessChoice = null;
  markWorkingDirty(true);
  renderRulesets();
}

export function cancelPendingReroute() {
  if (rerouteTimer) {
    clearTimeout(rerouteTimer);
    rerouteTimer = null;
  }
}

async function runActiveReroute() {
  rerouteTimer = null;
  if (state.workingDirty) return;
  if (rerouting) {
    rerouteTimer = setTimeout(runActiveReroute, 200);
    return;
  }
  const rs = ensureWorkingRule();
  const requested = {
    keep_threshold: numOr(rs.keep_threshold, 75),
    reject_threshold: numOr(rs.reject_threshold, 35),
    exclude_threshold: numOr(rs.exclude_threshold, 65),
  };
  const activeSigBefore = state.activeRule?.signature || '';
  rerouting = true;
  try {
    const res = await api('/api/v1/active-rule/reroute', { method: 'POST', body: requested });
    const updated = res?.rule_set;
    if (!updated || !updated.signature) throw new Error('服务器未返回更新后的当前规则');
    if (state.activeRule?.signature && state.activeRule.signature !== activeSigBefore) {
      return; // a newer active-rule update landed while this request was in flight
    }
    state.activeRule = clone(updated);
    if (!state.workingDirty) {
      const draft = ensureWorkingRule();
      const matchesRequested =
        numOr(draft.keep_threshold, 75) === requested.keep_threshold &&
        numOr(draft.reject_threshold, 35) === requested.reject_threshold &&
        numOr(draft.exclude_threshold, 65) === requested.exclude_threshold;
      if (matchesRequested) {
        draft.signature = updated.signature;
        draft.updated_at = updated.updated_at;
        draft.keep_threshold = updated.keep_threshold;
        draft.reject_threshold = updated.reject_threshold;
        draft.exclude_threshold = updated.exclude_threshold;
        draft.routing = normalizeRouting(updated.routing || draft.routing);
        state.thresholdDirty = false;
      }
    }
    renderRatio();
    renderWorkingState();
    emit('ruleset-rerouted', updated);
  } catch (err) {
    toast(`重算分流失败: ${err.message}`, 'error');
  } finally {
    rerouting = false;
  }
}

function scheduleReroute() {
  renderRatio();
  cancelPendingReroute();
  if (state.workingDirty) return; // never call /reroute with server-side old checks
  if (!state.activeRule?.id) return;
  rerouteTimer = setTimeout(runActiveReroute, 420);
}

async function changeRoutingMode(mode) {
  cancelPendingReroute();
  if (rerouting) return;
  const normalizedMode = normalizeRoutingMode(mode);
  const activeSigBefore = state.activeRule?.signature || '';
  rerouting = true;
  try {
    const res = await api('/api/v1/active-rule/reroute', {
      method: 'POST',
      body: { routing_mode: normalizedMode, clear_calibration: true },
    });
    const updated = res?.rule_set;
    if (!updated || !updated.signature) throw new Error('服务器未返回更新后的当前规则');
    if (state.activeRule?.signature && state.activeRule.signature !== activeSigBefore) return;
    state.activeRule = clone(updated);
    state.workingRule = clone(updated);
    state.workingDirty = false;
    state.thresholdDirty = false;
    renderRulesets();
    emit('ruleset-rerouted', updated);
    toast(`分流策略已切换为「${routingModeLabel(normalizedMode)}」`, 'success');
  } catch (err) {
    toast(`切换分流策略失败: ${err.message}`, 'error');
    renderRulesets();
  } finally {
    rerouting = false;
  }
}

async function selectStrictness(key) {
  const preset = STRICTNESS_PRESETS[key];
  if (!preset) return;
  cancelPendingReroute();
  const rs = ensureWorkingRule();
  rs.keep_threshold = preset.keep_threshold;
  rs.reject_threshold = preset.reject_threshold;
  rs.exclude_threshold = preset.exclude_threshold;
  rs.routing = normalizeRouting({ ...(rs.routing || {}), mode: preset.mode });
  delete rs.routing.calibration;
  state.strictnessChoice = key;
  if (state.workingDirty || rerouting) {
    state.thresholdDirty = true;
    renderRulesets();
    toast(`已选择「${preset.label}」，将在开始筛选时应用`, 'info');
    return;
  }
  state.thresholdDirty = false;
  renderRulesets();
  const activeSigBefore = state.activeRule?.signature || '';
  rerouting = true;
  try {
    const res = await api('/api/v1/active-rule/reroute', {
      method: 'POST',
      body: {
        keep_threshold: preset.keep_threshold,
        reject_threshold: preset.reject_threshold,
        exclude_threshold: preset.exclude_threshold,
        routing_mode: preset.mode,
        clear_calibration: true,
      },
    });
    const updated = res?.rule_set;
    if (!updated || !updated.signature) throw new Error('服务器未返回更新后的当前规则');
    if (state.activeRule?.signature && state.activeRule.signature !== activeSigBefore) return;
    state.activeRule = clone(updated);
    if (!state.workingDirty) {
      state.workingRule = clone(updated);
      state.thresholdDirty = false;
    }
    state.strictnessChoice = detectStrictness(ensureWorkingRule()) || key;
    renderRulesets();
    emit('ruleset-rerouted', updated);
    toast(`已切换为「${preset.label}」并重算分流`, 'success');
  } catch (err) {
    toast(`重算分流失败: ${err.message}`, 'error');
    renderRulesets();
  } finally {
    rerouting = false;
  }
}

function fallbackRuleChecks(brief) {
  const summary = String(brief || '').trim().replace(/\s+/g, ' ').slice(0, 28) || '筛选需求';
  return [{
    id: 'matches_brief',
    name: 'matches_brief',
    label: `核心匹配：${summary}`,
    type: 'yesno',
    tag: '',
    enabled: true,
  }];
}

// Ensure the working rule is ready to run. When the user edited Brief without
// manually customizing checks, auto-generate checks (with a core fallback on
// failure). With applyToServer=true dirty rules are also saved to the server;
// with applyToServer=false (dry-run preview) nothing is persisted.
export async function ensureRuleReadyForRun({ applyToServer = true, onStatus = null } = {}) {
  const rs = ensureWorkingRule();
  const brief = String(rs.brief || '').trim();
  if (state.briefDirtyForAutoGen && brief) {
    if (onStatus) onStatus('正在根据需求理解并生成检测项…');
    let generated = [];
    let recommended = null;
    try {
      const res = await api('/api/v1/rulesets/generate', { method: 'POST', body: { brief } });
      generated = Array.isArray(res?.checks) ? res.checks : [];
      recommended = normalizeRoutingMode(res?.routing_mode || 'weighted');
      if (!generated.length) throw new Error('模型没有返回可用检测项');
    } catch (err) {
      generated = fallbackRuleChecks(brief);
      recommended = null;
      toast('自动拆解检测项失败，已使用核心匹配继续', 'warn');
    }
    let incoming = generated.map(sanitizeIncomingCandidate).slice(0, 8);
    if (!incoming.length) incoming = fallbackRuleChecks(brief);
    pushUndo();
    rs.checks = incoming;
    if (state.strictnessChoice && STRICTNESS_PRESETS[state.strictnessChoice]) {
      const preset = STRICTNESS_PRESETS[state.strictnessChoice];
      rs.keep_threshold = preset.keep_threshold;
      rs.reject_threshold = preset.reject_threshold;
      rs.exclude_threshold = preset.exclude_threshold;
      rs.routing = normalizeRouting({ mode: preset.mode });
      delete rs.routing.calibration;
    } else {
      rs.routing = normalizeRouting({
        ...(rs.routing || {}),
        mode: recommended || normalizeRoutingMode(rs.routing?.mode),
      });
      delete rs.routing.calibration;
    }
    state.briefDirtyForAutoGen = false;
    state.lastGeneratedBrief = brief;
    state.generatedCandidates = null;
    state.generatedRoutingMode = null;
    markWorkingDirty(true);
    renderRulesets();
  }
  if (!Array.isArray(rs.checks) || !rs.checks.some((c) => c.enabled !== false)) {
    rs.checks = fallbackRuleChecks(brief || '筛选需求');
    markWorkingDirty(true);
    renderRulesets();
  }
  if (!applyToServer) return true;
  const needsApply = state.workingDirty || state.thresholdDirty || !state.activeRule?.signature;
  if (needsApply) {
    if (onStatus) onStatus('正在应用筛选规则…');
    const ok = await applyWorkingRule({ silent: true });
    if (!ok) return false;
  }
  return Boolean(state.activeRule?.id && state.activeRule?.signature);
}

function buildWorkingPayload(rs, nameOverride) {
  return {
    name: nameOverride || rs.name || '当前筛选规则',
    brief: rs.brief || '',
    checks: (Array.isArray(rs.checks) ? rs.checks : []).map((c) => ({
      id: c.id || undefined,
      name: c.name,
      label: c.label,
      type: c.type,
      tag: c.type === 'exclude' ? (c.tag || '') : '',
      enabled: c.enabled !== false,
    })),
    keep_threshold: numOr(rs.keep_threshold, 75),
    reject_threshold: numOr(rs.reject_threshold, 35),
    exclude_threshold: numOr(rs.exclude_threshold, 65),
    routing: normalizeRouting(rs.routing),
  };
}

export async function applyWorkingRule({ silent = false } = {}) {
  cancelPendingReroute();
  const rs = ensureWorkingRule();
  if (!Array.isArray(rs.checks) || rs.checks.length === 0) {
    toast('至少需要 1 个检测项', 'warn');
    return false;
  }
  if (!rs.checks.some((c) => c.enabled !== false)) {
    toast('至少需要启用 1 个检测项', 'warn');
    return false;
  }
  try {
    const payload = buildWorkingPayload(rs);
    const saved = await api('/api/v1/active-rule', { method: 'PUT', body: payload });
    if (!saved || !saved.id) throw new Error('服务器未返回已应用的规则');
    state.activeRule = clone(saved);
    state.workingRule = clone(saved);
    state.workingDirty = false;
    state.thresholdDirty = false;
    state.briefDirtyForAutoGen = false;
    state.lastGeneratedBrief = String(saved.brief || '').trim();
    if (state.strictnessChoice && detectStrictness(state.workingRule) !== state.strictnessChoice) {
      state.strictnessChoice = null;
    }
    state.checksUndoStack = [];
    renderRulesets();
    if (!silent) toast('当前检测项已应用（不影响模板）', 'success');
    emit('ruleset-changed');
    return true;
  } catch (err) {
    toast(`应用当前检测项失败: ${err.message}`, 'error');
    return false;
  }
}

export async function loadRuleSets(notify = true) {
  const list = await api('/api/v1/rulesets');
  state.ruleSets = Array.isArray(list) ? list : [];
  if (!state.ruleSets.some((r) => r.id === state.selectedTemplateId)) {
    const reference = state.workingRule || state.activeRule;
    const match = reference ? state.ruleSets.find((r) => ruleContentSnapshot(r) === ruleContentSnapshot(reference)) : null;
    const preferred = match || state.ruleSets.find((r) => r.id === 'builtin-phone-screenshot') || state.ruleSets[0];
    state.selectedTemplateId = preferred?.id || '';
    persistenceSet('template', state.selectedTemplateId);
  }
  renderRulesets();
  if (notify) emit('ruleset-changed');
}

export async function loadActiveRule(notify = true) {
  const rule = await api('/api/v1/active-rule');
  state.activeRule = rule || null;
  state.workingRule = rule ? clone(rule) : null;
  state.workingDirty = false;
  state.thresholdDirty = false;
  state.briefDirtyForAutoGen = false;
  state.lastGeneratedBrief = String(rule?.brief || '').trim();
  state.strictnessChoice = null;
  state.checksUndoStack = [];
  state.generatedCandidates = null;
  state.generatedRoutingMode = null;
  if (state.ruleSets.length && !state.ruleSets.some((r) => r.id === state.selectedTemplateId)) {
    const match = state.ruleSets.find((r) => ruleContentSnapshot(r) === ruleContentSnapshot(state.workingRule));
    const preferred = match || state.ruleSets.find((r) => r.id === 'builtin-phone-screenshot') || state.ruleSets[0];
    state.selectedTemplateId = preferred?.id || '';
    persistenceSet('template', state.selectedTemplateId);
  }
  renderRulesets();
  if (notify) emit('ruleset-changed');
  return state.activeRule;
}

async function selectTemplate(id) {
  const tpl = state.ruleSets.find((r) => r.id === id);
  if (!tpl) {
    renderTemplateSelect();
    return;
  }
  if (state.workingDirty || state.thresholdDirty) {
    const ok = await confirmAction('切换规则模板', '当前有未应用的改动，切换模板会覆盖当前草稿，确定继续吗？', '切换模板', false);
    if (!ok) {
      renderTemplateSelect();
      return;
    }
  }
  cancelPendingReroute();
  state.selectedTemplateId = id;
  persistenceSet('template', id);
  state.workingRule = {
    id: state.activeRule?.id || '',
    name: state.activeRule?.name || '当前筛选规则',
    brief: tpl.brief || '',
    checks: clone(tpl.checks || []),
    keep_threshold: numOr(tpl.keep_threshold, 75),
    reject_threshold: numOr(tpl.reject_threshold, 35),
    exclude_threshold: numOr(tpl.exclude_threshold, 65),
    routing: normalizeRouting(tpl.routing),
    signature: '',
  };
  state.workingDirty = false;
  state.thresholdDirty = false;
  state.briefDirtyForAutoGen = false;
  state.lastGeneratedBrief = String(tpl.brief || '').trim();
  state.strictnessChoice = null;
  state.checksUndoStack = [];
  state.generatedCandidates = null;
  state.generatedRoutingMode = null;
  renderRulesets();
  const applied = await applyWorkingRule({ silent: true });
  if (!applied) {
    state.workingRule = state.activeRule ? clone(state.activeRule) : null;
    state.workingDirty = false;
    state.thresholdDirty = false;
    renderRulesets();
    return;
  }
  toast(`已载入模板「${tpl.name}」`, 'success');
}

function openSaveTemplateModal() {
  const modal = document.getElementById('saveTemplateModal');
  if (!modal) return;
  const input = document.getElementById('newTemplateNameInput');
  if (input) input.value = '';
  modal.classList.remove('hidden');
  input?.focus();
}

async function saveAsTemplate() {
  const input = document.getElementById('newTemplateNameInput');
  const name = String(input?.value || '').trim();
  if (!name) return toast('请填写新模板名称', 'warn');
  const rs = ensureWorkingRule();
  if (!Array.isArray(rs.checks) || rs.checks.length === 0) return toast('至少需要 1 个检测项', 'warn');
  if (!rs.checks.some((c) => c.enabled !== false)) return toast('至少需要启用 1 个检测项', 'warn');
  try {
    const saved = await api('/api/v1/rulesets', { method: 'POST', body: buildWorkingPayload(rs, name) });
    const idx = state.ruleSets.findIndex((r) => r.id === saved.id);
    if (idx >= 0) state.ruleSets[idx] = saved; else state.ruleSets.push(saved);
    state.selectedTemplateId = saved.id;
    persistenceSet('template', saved.id);
    document.getElementById('saveTemplateModal')?.classList.add('hidden');
    renderRulesets();
    toast(`已存为新模板「${saved.name}」`, 'success');
  } catch (err) {
    toast(`保存模板失败: ${err.message}`, 'error');
  }
}

async function updateTemplate() {
  const tpl = selectedTemplate();
  if (!tpl) return toast('请选择要更新的自定义模板', 'warn');
  if (tpl.is_builtin) return toast('内置模板不可修改，请使用「存为新模板」或修改当前筛选规则', 'warn');
  const rs = ensureWorkingRule();
  if (!Array.isArray(rs.checks) || rs.checks.length === 0) return toast('至少需要 1 个检测项', 'warn');
  if (!rs.checks.some((c) => c.enabled !== false)) return toast('至少需要启用 1 个检测项', 'warn');
  try {
    const saved = await api(`/api/v1/rulesets/${encodeURIComponent(tpl.id)}`, {
      method: 'PUT',
      body: buildWorkingPayload(rs, tpl.name),
    });
    const idx = state.ruleSets.findIndex((r) => r.id === saved.id);
    if (idx >= 0) state.ruleSets[idx] = saved; else state.ruleSets.push(saved);
    renderRulesets();
    toast(`模板「${saved.name}」已更新`, 'success');
  } catch (err) {
    toast(`更新模板失败: ${err.message}`, 'error');
  }
}

async function deleteTemplate() {
  const tpl = selectedTemplate();
  if (!tpl) return toast('请选择要删除的自定义模板', 'warn');
  if (tpl.is_builtin) return toast('内置模板不可删除', 'warn');
  const ok = await confirmAction('删除规则模板', `确定删除模板「${tpl.name}」吗？不会影响当前筛选规则。`, '删除模板');
  if (!ok) return;
  try {
    await api(`/api/v1/rulesets/${encodeURIComponent(tpl.id)}`, { method: 'DELETE' });
    state.ruleSets = state.ruleSets.filter((r) => r.id !== tpl.id);
    const reference = state.workingRule || state.activeRule;
    const match = reference ? state.ruleSets.find((r) => ruleContentSnapshot(r) === ruleContentSnapshot(reference)) : null;
    const preferred = match || state.ruleSets.find((r) => r.id === 'builtin-phone-screenshot') || state.ruleSets[0];
    state.selectedTemplateId = preferred?.id || '';
    persistenceSet('template', state.selectedTemplateId);
    renderRulesets();
    toast('模板已删除（当前筛选规则不受影响）', 'success');
  } catch (err) {
    toast(`删除模板失败: ${err.message}`, 'error');
  }
}

async function generateChecks() {
  const rs = ensureWorkingRule();
  const brief = (rs.brief || '').trim();
  if (!brief) return toast('请先在 Brief 中填写筛选需求', 'warn');
  const btn = document.getElementById('generateChecksBtn');
  if (btn) { btn.disabled = true; btn.textContent = '正在根据 Brief 生成检测项…'; }
  try {
    const res = await api('/api/v1/rulesets/generate', { method: 'POST', body: { brief } });
    const checks = Array.isArray(res?.checks) ? res.checks : [];
    if (!checks.length) throw new Error('模型没有返回可用检测项');
    state.generatedCandidates = checks;
    state.generatedRoutingMode = normalizeRoutingMode(res?.routing_mode || 'weighted');
    state.briefDirtyForAutoGen = false;
    renderGeneratedPreview();
    toast(`已生成 ${checks.length} 个候选检测项（推荐分流：${routingModeLabel(state.generatedRoutingMode)}），请选择替换或追加`, 'success');
  } catch (err) {
    toast(`生成检测项失败: ${err.message}`, 'error');
  } finally {
    if (btn) { btn.disabled = false; btn.textContent = '根据 Brief 自动生成检测项'; }
  }
}

function preserveName(base) {
  const cleaned = String(base || '').toLowerCase().trim().replace(/[^a-z0-9_]+/g, '_').replace(/^_+|_+$/g, '');
  if (!/^[a-z][a-z0-9_]*$/.test(cleaned)) return nextUniqueCheckName(`check_${ensureWorkingRule().checks.length + 1}`);
  return nextUniqueCheckName(cleaned.slice(0, 32));
}

let rulePreviewAbort = null;
let rulePreviewSeq = 0;
let rulePreviewBusy = false;
let rulePreviewMode = 'sample';
let rulePreviewChecks = [];

function previewBadgeClass(status) {
  return ['kept', 'review', 'filtered', 'pending', 'error'].includes(status) ? `badge-${status}` : 'badge-muted';
}

function previewStatusText(status) {
  return ({
    kept: '已保留', review: '待复核', filtered: '已过滤', error: '异常', pending: '待处理',
  })[status] || status || '待处理';
}

function cancelRulePreviewRequest() {
  if (rulePreviewAbort) {
    try { rulePreviewAbort.abort(); } catch { /* ignore */ }
    rulePreviewAbort = null;
  }
  rulePreviewSeq++;
  rulePreviewBusy = false;
}

function renderRulePreviewToolbar() {
  const sampleBtn = document.getElementById('rulePreviewModeSample');
  const selectedBtn = document.getElementById('rulePreviewModeSelected');
  const rerunBtn = document.getElementById('rulePreviewRerunBtn');
  const applyBtn = document.getElementById('rulePreviewApplyBtn');
  const note = document.getElementById('rulePreviewFootNote');
  if (!sampleBtn && !selectedBtn) return;
  const selectedCount = state.selected ? state.selected.size : 0;
  if (sampleBtn) {
    sampleBtn.classList.toggle('active', rulePreviewMode === 'sample');
    sampleBtn.disabled = rulePreviewBusy;
  }
  if (selectedBtn) {
    selectedBtn.textContent = `用已选素材 (${selectedCount})`;
    selectedBtn.classList.toggle('active', rulePreviewMode === 'selected');
    selectedBtn.disabled = selectedCount === 0 || rulePreviewBusy;
  }
  if (rerunBtn) rerunBtn.disabled = rulePreviewBusy;
  const dirty = Boolean(state.workingDirty || state.thresholdDirty);
  if (applyBtn) applyBtn.disabled = rulePreviewBusy || !dirty;
  if (note) {
    note.textContent = dirty
      ? '试跑仅使用当前草稿规则，尚未保存到现行规则。'
      : '当前草稿与已生效规则一致；修改后可先试跑再应用。';
  }
}

function dryRunScoreRowsHTML(scores, checks) {
  const list = Array.isArray(checks) && checks.length
    ? checks
    : Object.keys(scores || {}).map((name) => ({ name, label: name, type: 'yesno' }));
  const seen = new Set();
  const rows = [];
  for (const c of list) {
    if (!c || !c.name || seen.has(c.name) || c.enabled === false) continue;
    seen.add(c.name);
    const has = Object.prototype.hasOwnProperty.call(scores || {}, c.name) && scores[c.name] !== null && scores[c.name] !== undefined;
    const raw = has ? Number(scores[c.name]) : NaN;
    const valid = has && Number.isFinite(raw);
    const pct = valid ? Math.max(0, Math.min(100, c.type === 'score' ? raw * 25 : raw)) : 0;
    const cls = `score-row${c.name === 'matches_brief' ? ' primary' : ''}${c.type === 'exclude' ? ' exclude' : ''}`;
    const display = valid ? (c.type === 'score' ? `${raw.toFixed(1)} / 4` : raw.toFixed(0)) : '—';
    rows.push(`<div class="${cls}">
      <span>${escapeHtml(c.label || c.name)} <small class="muted">${escapeHtml(c.name)}</small></span>
      <b>${display}${c.type === 'score' ? '' : ''}</b>
      <div class="score-bar"><div class="score-fill" style="width:${pct}%"></div></div>
    </div>`);
  }
  return rows.join('');
}

function rulePreviewItemHTML(item) {
  const curStatus = item.current_status || 'pending';
  const nextStatus = item.preview_status || 'pending';
  const curScore = item.current_score === null || item.current_score === undefined ? '—' : String(item.current_score);
  const nextScore = item.preview_score === null || item.preview_score === undefined ? '—' : String(item.preview_score);
  const reasonDisplay = formatReasonDisplay({
    reason_tag: item.preview_reason_tag || '',
    scores: item.scores || {},
    status: nextStatus,
    manual_override: false,
  });
  const thumbUrl = withToken(`/api/v1/assets/${item.asset_id}/thumb${item.preview_key ? `?v=${encodeURIComponent(item.preview_key)}` : ''}`);
  const cardsCls = `rule-preview-card${item.changed ? ' changed' : ''}${nextStatus === 'error' ? ' has-error' : ''}`;
  return `<div class="${cardsCls}" data-preview-card="${item.asset_id}">
    <button class="rule-preview-thumb" data-rule-preview-asset="${item.asset_id}" type="button" title="点击打开主预览">
      <img src="${escapeHtml(thumbUrl)}" alt="${escapeHtml(item.filename || '缩略图')}" loading="lazy">
    </button>
    <div class="rule-preview-main">
      <div class="rule-preview-head">
        <strong title="${escapeHtml(item.filename || '')}">${escapeHtml(item.filename || `#${item.asset_id}`)}</strong>
        <span class="badge badge-muted">${item.media_type === 'video' ? '视频' : '图片'}</span>
        ${item.changed ? '<span class="badge badge-amber rule-preview-changed">变化</span>' : ''}
        <span class="rule-preview-latency">${Number(item.latency_ms || 0)} ms</span>
      </div>
      <div class="rule-preview-transition">
        <span class="rule-preview-side"><small>当前</small><span class="badge ${previewBadgeClass(curStatus)}">${escapeHtml(previewStatusText(curStatus))}</span><b>${escapeHtml(curScore)}</b></span>
        <span class="rule-preview-arrow">→</span>
        <span class="rule-preview-side"><small>试跑</small><span class="badge ${previewBadgeClass(nextStatus)}">${escapeHtml(previewStatusText(nextStatus))}</span><b>${escapeHtml(nextScore)}</b></span>
        ${reasonDisplay.text ? `<span class="rule-preview-reason" title="${escapeHtml(reasonDisplay.raw || '')}">${escapeHtml(reasonDisplay.text)}</span>` : ''}
      </div>
      ${item.error_msg ? `<div class="rule-preview-error">异常：${escapeHtml(item.error_msg)}</div>` : ''}
      <div class="rule-preview-scores">${dryRunScoreRowsHTML(item.scores || {}, rulePreviewChecks)}</div>
    </div>
  </div>`;
}

function renderRulePreviewResult(res) {
  const summaryEl = document.getElementById('rulePreviewSummary');
  const listEl = document.getElementById('rulePreviewList');
  const items = Array.isArray(res?.items) ? res.items : [];
  const s = res?.summary || {};
  if (summaryEl) {
    summaryEl.innerHTML = `<div class="rule-preview-stats">
      <span class="rule-preview-stat">样本 <b>${items.length}</b> 张</span>
      <span class="rule-preview-stat${Number(res?.changed_count || 0) > 0 ? ' changed' : ''}">状态变化 <b>${Number(res?.changed_count || 0)}</b> 张</span>
      <span class="rule-preview-stat kept">保留 <b>${Number(s.kept || 0)}</b></span>
      <span class="rule-preview-stat review">复核 <b>${Number(s.review || 0)}</b></span>
      <span class="rule-preview-stat filtered">过滤 <b>${Number(s.filtered || 0)}</b></span>
      <span class="rule-preview-stat error">异常 <b>${Number(s.error || 0)}</b></span>
      <span class="rule-preview-stat">总耗时 <b>${Number(res?.total_latency_ms || 0)}</b> ms</span>
    </div>`;
  }
  if (!listEl) return;
  if (!items.length) {
    listEl.innerHTML = '<div class="empty-state">没有可试跑的素材</div>';
    return;
  }
  listEl.innerHTML = items.map(rulePreviewItemHTML).join('');
}

async function runRulePreview() {
  const summaryEl = document.getElementById('rulePreviewSummary');
  const listEl = document.getElementById('rulePreviewList');
  const sourceId = state.currentSourceId;
  if (!sourceId) {
    if (summaryEl) summaryEl.textContent = '';
    if (listEl) listEl.innerHTML = '<div class="empty-state">请先选择媒体源</div>';
    renderRulePreviewToolbar();
    return;
  }
  let mode = rulePreviewMode;
  if (mode === 'selected' && !(state.selected && state.selected.size)) mode = 'sample';
  rulePreviewMode = mode;
  const rs = ensureWorkingRule();
  if (!Array.isArray(rs.checks) || !rs.checks.some((c) => c.enabled !== false)) {
    if (summaryEl) summaryEl.textContent = '';
    if (listEl) listEl.innerHTML = '<div class="empty-state">至少需要启用 1 个检测项后再试跑</div>';
    renderRulePreviewToolbar();
    return;
  }
  cancelRulePreviewRequest();
  const seq = ++rulePreviewSeq;
  const ctrl = new AbortController();
  rulePreviewAbort = ctrl;
  rulePreviewBusy = true;
  const payloadRule = buildWorkingPayload(rs);
  rulePreviewChecks = (Array.isArray(payloadRule.checks) ? payloadRule.checks : []).filter((c) => c.enabled !== false);
  const body = { source_id: sourceId, rule: payloadRule };
  if (mode === 'selected') {
    const ids = [...state.selected].slice(0, 8);
    body.asset_ids = ids;
    body.sample_count = Math.max(1, Math.min(8, ids.length));
  } else {
    body.sample_count = 6;
  }
  renderRulePreviewToolbar();
  if (summaryEl) summaryEl.textContent = '正在用当前草稿规则试跑示例素材…';
  if (listEl) listEl.innerHTML = '<div class="empty-state">正在加载预览帧并调用 d1 试跑，请稍候…</div>';
  try {
    const res = await api('/api/v1/active-rule/preview', { method: 'POST', body, signal: ctrl.signal });
    if (seq !== rulePreviewSeq) return;
    rulePreviewAbort = null;
    rulePreviewBusy = false;
    renderRulePreviewResult(res || {});
    renderRulePreviewToolbar();
  } catch (err) {
    if (seq !== rulePreviewSeq) return;
    rulePreviewAbort = null;
    rulePreviewBusy = false;
    if (err?.message === '已取消') return;
    if (summaryEl) summaryEl.textContent = '';
    if (listEl) listEl.innerHTML = `<div class="empty-state error-state">试跑失败：${escapeHtml(err?.message || String(err))}</div>`;
    renderRulePreviewToolbar();
  }
}

async function openRulePreview() {
  const modal = document.getElementById('rulePreviewModal');
  if (!modal) return;
  rulePreviewMode = state.selected && state.selected.size > 0 ? 'selected' : 'sample';
  modal.classList.remove('hidden');
  const summaryEl = document.getElementById('rulePreviewSummary');
  const listEl = document.getElementById('rulePreviewList');
  cancelRulePreviewRequest();
  const seq = rulePreviewSeq;
  if (state.briefDirtyForAutoGen && String(ensureWorkingRule().brief || '').trim()) {
    rulePreviewBusy = true;
    renderRulePreviewToolbar();
    if (summaryEl) summaryEl.textContent = '正在根据需求理解并生成检测项…';
    if (listEl) listEl.innerHTML = '<div class="empty-state">正在准备试跑规则，请稍候…</div>';
    try {
      await ensureRuleReadyForRun({
        applyToServer: false,
        onStatus: (msg) => {
          if (seq !== rulePreviewSeq) return;
          if (summaryEl) summaryEl.textContent = msg;
        },
      });
    } catch (err) {
      if (seq !== rulePreviewSeq) return;
      rulePreviewBusy = false;
      if (summaryEl) summaryEl.textContent = '';
      if (listEl) listEl.innerHTML = `<div class="empty-state error-state">准备试跑失败：${escapeHtml(err?.message || String(err))}</div>`;
      renderRulePreviewToolbar();
      return;
    }
    if (seq !== rulePreviewSeq) return;
    rulePreviewBusy = false;
  }
  renderRulePreviewToolbar();
  runRulePreview();
}

function closeRulePreview() {
  const modal = document.getElementById('rulePreviewModal');
  if (modal) modal.classList.add('hidden');
  cancelRulePreviewRequest();
}

async function switchRulePreviewMode(mode) {
  if (rulePreviewBusy) return;
  if (mode === 'selected' && !(state.selected && state.selected.size)) {
    toast('当前画廊未勾选素材', 'warn');
    return;
  }
  rulePreviewMode = mode;
  renderRulePreviewToolbar();
  runRulePreview();
}

export function initRulesets() {
  document.getElementById('ruleTemplateSelect')?.addEventListener('change', (e) => {
    selectTemplate(e.target.value).catch((err) => toast(`切换模板失败: ${err.message}`, 'error'));
  });
  const briefEl = document.getElementById('ruleSetBrief');
  briefEl?.addEventListener('input', (e) => {
    const val = e.target.value;
    ensureWorkingRule().brief = val;
    const norm = String(val || '').trim();
    state.briefDirtyForAutoGen = Boolean(norm && norm !== String(state.lastGeneratedBrief || '').trim());
    markWorkingDirty(true);
  });

  document.getElementById('checksList')?.addEventListener('click', (e) => {
    const removeBtn = e.target.closest('[data-remove-check]');
    if (!removeBtn) return;
    const rs = ensureWorkingRule();
    const idx = Number(removeBtn.dataset.removeCheck);
    pushUndo();
    rs.checks.splice(idx, 1);
    state.briefDirtyForAutoGen = false;
    markWorkingDirty(true);
    renderRulesets();
  });
  document.getElementById('checksList')?.addEventListener('input', (e) => {
    const el = e.target;
    const idx = Number(el.dataset.idx);
    const field = el.dataset.field;
    if (!Number.isFinite(idx) || !field) return;
    const rs = ensureWorkingRule();
    const c = rs.checks[idx];
    if (!c) return;
    if (field === 'enabled') return;
    c[field] = el.value;
    state.briefDirtyForAutoGen = false;
    markWorkingDirty(true);
  });
  document.getElementById('checksList')?.addEventListener('change', (e) => {
    const el = e.target;
    const idx = Number(el.dataset.idx);
    const field = el.dataset.field;
    if (!Number.isFinite(idx) || !field) return;
    const rs = ensureWorkingRule();
    const c = rs.checks[idx];
    if (!c) return;
    if (field === 'enabled') {
      pushUndo();
      c.enabled = el.checked;
      state.briefDirtyForAutoGen = false;
      el.closest('.check-item')?.classList.toggle('disabled', !c.enabled);
      markWorkingDirty(true);
    } else if (field === 'type') {
      pushUndo();
      c.type = el.value;
      state.briefDirtyForAutoGen = false;
      if (c.type === 'exclude' && !c.tag) {
        c.tag = String(c.name || '').toUpperCase().replace(/[^A-Z0-9_]+/g, '_').slice(0, 12);
      }
      if (c.type !== 'exclude') c.tag = '';
      markWorkingDirty(true);
      renderRulesets();
    }
  });

  document.getElementById('addCheckBtn')?.addEventListener('click', () => {
    const rs = ensureWorkingRule();
    pushUndo();
    rs.checks.push({
      name: preserveName(`check_${rs.checks.length + 1}`),
      label: '新检测项', type: 'yesno', tag: '', enabled: true,
    });
    state.briefDirtyForAutoGen = false;
    markWorkingDirty(true);
    renderRulesets();
  });
  document.getElementById('undoChecksBtn')?.addEventListener('click', () => {
    const prev = state.checksUndoStack.pop();
    if (!prev) return;
    const rs = ensureWorkingRule();
    try { rs.checks = JSON.parse(prev); } catch { /* ignore */ }
    state.briefDirtyForAutoGen = false;
    markWorkingDirty(true);
    renderRulesets();
  });

  document.getElementById('generateChecksBtn')?.addEventListener('click', generateChecks);

  document.getElementById('strictnessControl')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-strictness]');
    if (!btn) return;
    selectStrictness(btn.dataset.strictness).catch((err) => toast(`切换松紧度失败: ${err.message}`, 'error'));
  });
  document.getElementById('previewWorkingRuleBtn')?.addEventListener('click', () => {
    openRulePreview().catch((err) => toast(`准备试跑失败: ${err.message}`, 'error'));
  });
  document.getElementById('rulePreviewModeSample')?.addEventListener('click', () => switchRulePreviewMode('sample'));
  document.getElementById('rulePreviewModeSelected')?.addEventListener('click', () => switchRulePreviewMode('selected'));
  document.getElementById('rulePreviewRerunBtn')?.addEventListener('click', () => { if (!rulePreviewBusy) runRulePreview(); });
  document.getElementById('rulePreviewApplyBtn')?.addEventListener('click', async () => {
    const ok = await applyWorkingRule({ silent: false });
    if (ok) closeRulePreview();
  });
  document.getElementById('rulePreviewCloseBtn')?.addEventListener('click', cancelRulePreviewRequest);
  document.getElementById('rulePreviewCancelBtn')?.addEventListener('click', cancelRulePreviewRequest);
  document.getElementById('rulePreviewList')?.addEventListener('click', (e) => {
    const btn = e.target.closest('[data-rule-preview-asset]');
    if (!btn) return;
    const id = Number(btn.dataset.rulePreviewAsset);
    if (!id) return;
    closeRulePreview();
    emit('open-preview', id);
  });
  const rulePreviewModal = document.getElementById('rulePreviewModal');
  if (rulePreviewModal && typeof MutationObserver !== 'undefined') {
    const obs = new MutationObserver(() => {
      if (rulePreviewModal.classList.contains('hidden')) {
        if (rulePreviewAbort || rulePreviewBusy) cancelRulePreviewRequest();
      }
    });
    obs.observe(rulePreviewModal, { attributes: true, attributeFilter: ['class'] });
  }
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
    const handler = (e) => {
      const rs = ensureWorkingRule();
      rs[field] = Number(e.target.value);
      state.thresholdDirty = true;
      state.strictnessChoice = null;
      scheduleReroute();
      renderStrictness();
      renderWorkingState();
    };
    document.getElementById(id)?.addEventListener('input', handler);
    document.getElementById(id)?.addEventListener('change', handler);
  };
  bindSlider('keepThreshold', 'keep_threshold');
  bindSlider('rejectThreshold', 'reject_threshold');
  bindSlider('excludeThreshold', 'exclude_threshold');

  document.getElementById('applyWorkingRuleBtn')?.addEventListener('click', () => {
    applyWorkingRule({ silent: false }).catch((err) => toast(`应用当前检测项失败: ${err.message}`, 'error'));
  });
  document.getElementById('reloadTemplateBtn')?.addEventListener('click', () => {
    const tpl = selectedTemplate();
    if (!tpl) return;
    selectTemplate(tpl.id).catch((err) => toast(`载入模板失败: ${err.message}`, 'error'));
  });
  document.getElementById('saveAsTemplateBtn')?.addEventListener('click', openSaveTemplateModal);
  document.getElementById('saveTemplateConfirmBtn')?.addEventListener('click', () => {
    saveAsTemplate().catch((err) => toast(`保存模板失败: ${err.message}`, 'error'));
  });
  document.getElementById('newTemplateNameInput')?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      saveAsTemplate().catch((err) => toast(`保存模板失败: ${err.message}`, 'error'));
    }
  });
  document.getElementById('updateTemplateBtn')?.addEventListener('click', () => {
    updateTemplate().catch((err) => toast(`更新模板失败: ${err.message}`, 'error'));
  });
  document.getElementById('deleteTemplateBtn')?.addEventListener('click', () => {
    deleteTemplate().catch((err) => toast(`删除模板失败: ${err.message}`, 'error'));
  });

  document.getElementById('routingModeSelect')?.addEventListener('change', (e) => {
    const mode = normalizeRoutingMode(e.target.value);
    const rs = ensureWorkingRule();
    rs.routing = normalizeRouting({ ...(rs.routing || {}), mode });
    delete rs.routing.calibration;
    state.strictnessChoice = null;
    if (state.workingDirty || state.thresholdDirty) {
      markWorkingDirty(true);
      renderRoutingControls();
      renderStrictness();
      return;
    }
    renderRoutingControls();
    renderStrictness();
    changeRoutingMode(mode).catch((err) => toast(`切换分流策略失败: ${err.message}`, 'error'));
  });
  on('active-rule-replaced', (rule) => {
    if (!rule) return;
    cancelPendingReroute();
    state.activeRule = clone(rule);
    if (!state.workingDirty && !state.thresholdDirty) {
      state.workingRule = clone(rule);
      state.checksUndoStack = [];
      state.lastGeneratedBrief = String(rule.brief || '').trim();
      state.briefDirtyForAutoGen = false;
      if (state.strictnessChoice && detectStrictness(state.workingRule) !== state.strictnessChoice) {
        state.strictnessChoice = null;
      }
    }
    renderRulesets();
  });
  on('render-ruleset', renderRulesets);
}
