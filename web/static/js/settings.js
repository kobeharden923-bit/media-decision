import { api, escapeHtml, setToken, getToken, withToken } from './api.js';
import { state, on, emit, toast } from './state.js';

function buildPairingURI(hubUrl, token) {
  const cleanUrl = (hubUrl || '').trim().replace(/\/+$/, '');
  const p = new URLSearchParams();
  p.set('url', cleanUrl);
  if (token) p.set('token', token);
  return `decisionhub://pair?${p.toString()}`;
}

function qrUrlFor(hubUrl) {
  const target = (hubUrl || '').trim();
  const q = target ? `?url=${encodeURIComponent(target)}` : '';
  return withToken(`/api/v1/settings/pairing-qr${q}`);
}

function renderSettingsBody() {
  const body = document.getElementById('settingsBody');
  if (!body) return;
  const s = state.settings || {};
  body.innerHTML = `
    <div class="settings-grid">
      <div class="settings-section-title span-2">决策模型（筛选）</div>
      <label>决策协议
        <select id="cfgProtocol">
          <option value="native_decision"${s.protocol !== 'openai_vision' ? ' selected' : ''}>Native Decision (mlx-serve)</option>
          <option value="openai_vision"${s.protocol === 'openai_vision' ? ' selected' : ''}>OpenAI Vision 兼容</option>
        </select>
      </label>
      <label>Model
        <input id="cfgModel" type="text" value="${escapeHtml(s.model || '')}" autocomplete="off">
      </label>
      <label class="span-2">Endpoint
        <input id="cfgEndpoint" type="text" value="${escapeHtml(s.endpoint || '')}" autocomplete="off">
      </label>
      <label class="span-2">API Key
        <input id="cfgApiKey" type="password" value="${escapeHtml(s.api_key || '')}" autocomplete="off">
      </label>

      <div class="settings-section-title span-2">检测项生成模型（Brief 自动生成）</div>
      <label>Generator Model
        <input id="cfgGenModel" type="text" value="${escapeHtml(s.generator_model || '')}" autocomplete="off">
      </label>
      <label>Generator API Key
        <input id="cfgGenApiKey" type="password" value="${escapeHtml(s.generator_api_key || '')}" autocomplete="off">
      </label>
      <label class="span-2">Generator Endpoint
        <input id="cfgGenEndpoint" type="text" value="${escapeHtml(s.generator_endpoint || '')}" autocomplete="off">
      </label>

      <div class="settings-section-title span-2">并行与预览</div>
      <label>并发数
        <input id="cfgConcurrency" type="number" min="1" max="16" value="${escapeHtml(s.concurrency ?? 2)}">
      </label>
      <label>抽帧数
        <input id="cfgFrameCount" type="number" min="1" max="6" value="${escapeHtml(s.frame_count ?? 2)}">
      </label>
      <label>推理最大边长 (px)
        <input id="cfgMaxWidth" type="number" min="128" max="1280" value="${escapeHtml(s.max_width ?? 256)}">
      </label>
      <label>预览缓存上限 (MB)
        <input id="cfgCacheMB" type="number" min="64" value="${escapeHtml(s.preview_cache_max_mb ?? 2048)}">
      </label>
      <label class="check-row span-2">
        <input id="cfgBurstSkip" type="checkbox"${s.burst_skip_enabled !== false ? ' checked' : ''}>
        <span>启用连拍聚类加速（同一连拍组仅推理代表图，高置信度过滤时其余相似帧直接标记为 BURST-SKIP；需本机 Apple Vision 特征）</span>
      </label>
      <label class="check-row span-2">
        <input id="cfgSemanticRecall" type="checkbox"${s.semantic_recall_enabled !== false ? ' checked' : ''}>
        <span>启用 SigLIP 2 语义粗召回加速（≥300 张时先按 Brief 筛选高相关候选）</span>
      </label>
      <label>粗召回保留比例 (%)
        <input id="cfgSemanticRecallPercent" type="number" min="15" max="100" value="${escapeHtml(s.semantic_recall_percent ?? 40)}">
      </label>
    </div>
    <div class="muted" style="font-size:11px;line-height:1.5;margin-top:2px">提示：单卡本地 mlx-serve（d1-decisions）串行推理，推荐默认并发 2、抽帧 2、最大边长 256px（高并发只会拉高排队等待耗时，不会提速）。磁盘预览与手机上传底图至少保留 512px 以保障画廊清晰度，筛选推理时会在内存中按最长边自动降采样到设定值（不覆盖原缓存，可随时调高重筛）。调低抽帧数立即对本地/已缓存帧生效，调高会在手机下次同步时补传；分辨率调高超过 512px 时，手机端仅对新上传素材生效，不会自动重传旧缓存。</div>
    <div class="modal-actions" style="justify-content:flex-start">
      <button id="testDecisionBtn" class="btn btn-soft" type="button">测试连接</button>
      <button id="saveSettingsBtn" class="btn btn-primary" type="button">保存配置</button>
    </div>
    <div id="testConnResult" class="test-result hidden"></div>`;
}

function renderPairBody() {
  const body = document.getElementById('pairBody');
  if (!body) return;
  const lan = state.lanUrls || [];
  const token = state.pairingToken || '';
  const mobiles = (state.sources || []).filter((s) => s.kind === 'mobile');
  const mobileRows = mobiles.length
    ? mobiles.map((m) => `<div class="pairing-row">
        <span style="flex:1;font-size:12px;font-weight:600;color:var(--text)">${escapeHtml(m.name)}</span>
        <span class="badge ${m.online ? 'badge-kept' : 'badge-muted'}">${m.online ? '在线' : '离线'}</span>
      </div>`).join('')
    : '<div class="muted" style="font-size:11px">尚未连接手机源，请在手机 App 或 sim-mobile 中完成首次同步。</div>';
  body.innerHTML = `
    <div class="pairing-box">
      <div style="font-size:11px;font-weight:600;color:var(--text-secondary)">手机端实时在线状态</div>
      ${mobileRows}
    </div>
    <div class="settings-section-title">手机 App 配对（扫码自动连接）</div>
    <div class="pairing-box">
      ${lan.length ? `
        <div class="pairing-qr-wrap">
          <img id="pairingQrImg" src="${escapeHtml(qrUrlFor(lan[0]))}" alt="手机配对二维码" width="180" height="180">
          <div class="pairing-qr-meta">
            <div style="font-size:12px;font-weight:700;color:var(--text)">打开手机 App →「连接」→ 扫码配对</div>
            <div class="muted" style="font-size:11px;line-height:1.5">将自动填入下方局域网地址与 auth_token，无需手动输入。</div>
            ${lan.length > 1 ? `
              <label style="font-size:11px;margin-top:2px">选择局域网地址
                <select id="pairingLanSelect">
                  ${lan.map((u) => `<option value="${escapeHtml(u)}">${escapeHtml(u)}</option>`).join('')}
                </select>
              </label>
            ` : `<code id="pairingSelectedUrl" style="font-size:11px">${escapeHtml(lan[0])}</code>`}
            <div style="display:flex;gap:6px;flex-wrap:wrap;margin-top:2px">
              <button id="copyPairingUriBtn" class="btn btn-soft btn-mini" data-copy-value="${escapeHtml(buildPairingURI(lan[0], token))}" type="button">复制配对口令</button>
            </div>
          </div>
        </div>
      ` : '<div class="muted" style="font-size:11px">本机未检测到非回环 IPv4 地址；请使用 <code>--host 0.0.0.0</code> 启动 Hub 后刷新本页生成二维码。</div>'}
      <div style="font-size:11px;font-weight:600;color:var(--text-secondary);margin-top:4px">手动配对信息</div>
      ${lan.map((u) => `<div class="pairing-row">
        <code>${escapeHtml(u)}</code>
        <button class="btn btn-mini" data-copy-value="${escapeHtml(u)}" type="button">复制地址</button>
      </div>`).join('')}
      <div class="pairing-row">
        <code id="pairingTokenCode">${escapeHtml(token || '（未获取）')}</code>
        <button class="btn btn-mini" data-copy-value="${escapeHtml(token)}" ${token ? '' : 'disabled'} type="button">复制 Token</button>
      </div>
    </div>`;
}

function collectForm() {
  const val = (id) => document.getElementById(id)?.value ?? '';
  const num = (id, def) => {
    const n = Number(val(id));
    return Number.isFinite(n) && n > 0 ? n : def;
  };
  return {
    protocol: val('cfgProtocol') || 'native_decision',
    endpoint: val('cfgEndpoint').trim(),
    model: val('cfgModel').trim(),
    api_key: val('cfgApiKey').trim(),
    generator_endpoint: val('cfgGenEndpoint').trim(),
    generator_model: val('cfgGenModel').trim(),
    generator_api_key: val('cfgGenApiKey').trim(),
    concurrency: Math.min(16, Math.max(1, num('cfgConcurrency', 2))),
    frame_count: Math.min(6, Math.max(1, num('cfgFrameCount', 2))),
    max_width: Math.min(1280, Math.max(128, num('cfgMaxWidth', 256))),
    preview_cache_max_mb: num('cfgCacheMB', 2048),
    burst_skip_enabled: Boolean(document.getElementById('cfgBurstSkip')?.checked),
    semantic_recall_enabled: Boolean(document.getElementById('cfgSemanticRecall')?.checked),
    semantic_recall_percent: Math.min(100, Math.max(15, num('cfgSemanticRecallPercent', 40))),
  };
}

export async function loadSettings() {
  try {
    const cfg = await api('/api/v1/settings');
    state.settings = cfg;
    state.lanUrls = Array.isArray(cfg?.lan_urls) ? cfg.lan_urls : [];
    state.pairingToken = cfg?.auth_token || '';
    emit('settings-loaded', cfg);
    return cfg;
  } catch (err) {
    console.error('loadSettings failed', err);
    return state.settings;
  }
}

async function openSettingsModal() {
  document.getElementById('settingsModal')?.classList.remove('hidden');
  await loadSettings();
  renderSettingsBody();
}

async function openPairModal() {
  document.getElementById('pairModal')?.classList.remove('hidden');
  await loadSettings();
  try {
    const list = await api('/api/v1/sources');
    state.sources = Array.isArray(list) ? list : [];
    emit('sources-loaded');
  } catch (err) {
    console.error('loadSources for pairing failed', err);
  }
  renderPairBody();
}

async function saveSettings() {
  const payload = collectForm();
  try {
    const cfg = await api('/api/v1/settings', { method: 'PUT', body: payload });
    state.settings = cfg;
    state.lanUrls = Array.isArray(cfg?.lan_urls) ? cfg.lan_urls : [];
    state.pairingToken = cfg?.auth_token || state.pairingToken;
    renderSettingsBody();
    emit('settings-loaded', cfg);
    toast('模型配置已保存', 'success');
  } catch (err) {
    toast(`保存配置失败: ${err.message}`, 'error');
  }
}

async function testDecision() {
  const payload = collectForm();
  const box = document.getElementById('testConnResult');
  if (box) {
    box.classList.remove('hidden', 'ok', 'err');
    box.textContent = '正在测试连接…';
  }
  try {
    const res = await api('/api/v1/settings/test-decision', {
      method: 'POST',
      body: { protocol: payload.protocol, endpoint: payload.endpoint, model: payload.model, api_key: payload.api_key },
    });
    if (box) {
      box.classList.add('ok');
      box.textContent = `✓ 连接成功 (HTTP ${res?.status ?? 200}) · model=${res?.model || payload.model}`;
    }
    toast('决策接口连接成功', 'success');
  } catch (err) {
    if (box) {
      box.classList.add('err');
      box.textContent = `✗ 连接失败: ${err.message}`;
    }
    toast(`连接测试失败: ${err.message}`, 'error');
  }
}

async function copyText(value) {
  if (!value) return;
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(value);
    } else {
      const ta = document.createElement('textarea');
      ta.value = value;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      ta.remove();
    }
    toast('已复制到剪贴板', 'success');
  } catch {
    toast('复制失败，请手动选择复制', 'warn');
  }
}

function openTokenModal() {
  const modal = document.getElementById('tokenModal');
  if (!modal) return;
  const input = document.getElementById('tokenInput');
  if (input && !input.value) input.value = getToken();
  modal.classList.remove('hidden');
  input?.focus();
}

export function initSettings() {
  document.getElementById('openSettingsBtn')?.addEventListener('click', () => openSettingsModal());
  document.getElementById('openPairBtn')?.addEventListener('click', () => openPairModal());
  document.getElementById('settingsBody')?.addEventListener('click', (e) => {
    if (e.target.id === 'saveSettingsBtn') return saveSettings();
    if (e.target.id === 'testDecisionBtn') return testDecision();
  });
  document.getElementById('pairBody')?.addEventListener('click', (e) => {
    const copyBtn = e.target.closest('[data-copy-value]');
    if (copyBtn) return copyText(copyBtn.dataset.copyValue);
  });
  document.getElementById('pairBody')?.addEventListener('change', (e) => {
    if (e.target.id !== 'pairingLanSelect') return;
    const chosen = e.target.value;
    const img = document.getElementById('pairingQrImg');
    if (img) img.src = qrUrlFor(chosen);
    const uriBtn = document.getElementById('copyPairingUriBtn');
    if (uriBtn) uriBtn.dataset.copyValue = buildPairingURI(chosen, state.pairingToken || '');
  });
  document.getElementById('tokenSaveBtn')?.addEventListener('click', () => {
    const value = document.getElementById('tokenInput')?.value.trim() || '';
    if (!value) return toast('请输入访问令牌', 'warn');
    setToken(value);
    document.getElementById('tokenModal')?.classList.add('hidden');
    toast('访问令牌已保存，正在重新加载…', 'success');
    setTimeout(() => location.reload(), 250);
  });
  document.getElementById('tokenInput')?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') document.getElementById('tokenSaveBtn')?.click();
  });
  window.addEventListener('decision-hub-auth-required', openTokenModal);
  on('settings-loaded', () => {
    const sm = document.getElementById('settingsModal');
    if (sm && !sm.classList.contains('hidden')) renderSettingsBody();
    const pm = document.getElementById('pairModal');
    if (pm && !pm.classList.contains('hidden')) renderPairBody();
  });
  on('mobile-presence-changed', () => {
    const pm = document.getElementById('pairModal');
    if (pm && !pm.classList.contains('hidden')) renderPairBody();
  });
  on('sources-loaded', () => {
    const pm = document.getElementById('pairModal');
    if (pm && !pm.classList.contains('hidden')) renderPairBody();
  });
}
