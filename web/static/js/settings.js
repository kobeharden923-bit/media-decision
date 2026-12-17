import { api, escapeHtml, setToken, getToken } from './api.js';
import { state, on, emit, toast } from './state.js';

function renderSettingsBody() {
  const body = document.getElementById('settingsBody');
  if (!body) return;
  const s = state.settings || {};
  const lan = state.lanUrls || [];
  const token = state.pairingToken || '';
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
        <input id="cfgConcurrency" type="number" min="1" max="16" value="${escapeHtml(s.concurrency ?? 3)}">
      </label>
      <label>抽帧数
        <input id="cfgFrameCount" type="number" min="1" max="8" value="${escapeHtml(s.frame_count ?? 4)}">
      </label>
      <label>最大分辨率 (px)
        <input id="cfgMaxWidth" type="number" min="128" max="1280" value="${escapeHtml(s.max_width ?? 512)}">
      </label>
      <label>预览缓存上限 (MB)
        <input id="cfgCacheMB" type="number" min="64" value="${escapeHtml(s.preview_cache_max_mb ?? 2048)}">
      </label>
    </div>
    <div class="modal-actions" style="justify-content:flex-start">
      <button id="testDecisionBtn" class="btn btn-soft" type="button">测试连接</button>
      <button id="saveSettingsBtn" class="btn btn-primary" type="button">保存配置</button>
    </div>
    <div id="testConnResult" class="test-result hidden"></div>
    <div class="settings-section-title">局域网手机配对</div>
    <div class="pairing-box">
      <div style="font-size:11px;font-weight:600;color:var(--text-secondary)">局域网访问地址</div>
      ${lan.length ? lan.map((u) => `<div class="pairing-row">
        <code>${escapeHtml(u)}</code>
        <button class="btn btn-mini" data-copy-value="${escapeHtml(u)}" type="button">复制</button>
      </div>`).join('') : '<div class="muted" style="font-size:11px">本机未检测到非回环 IPv4 地址；请在启动时使用 --host 0.0.0.0</div>'}
      <div style="font-size:11px;font-weight:600;color:var(--text-secondary);margin-top:4px">访问令牌 auth_token</div>
      <div class="pairing-row">
        <code id="pairingTokenCode">${escapeHtml(token || '（未获取）')}</code>
        <button class="btn btn-mini" data-copy-value="${escapeHtml(token)}" ${token ? '' : 'disabled'} type="button">复制</button>
      </div>
      <div class="muted" style="font-size:10px">手机浏览器打开上方任一地址，首次遇到 401 时输入该令牌即可；令牌保存在浏览器本地 localStorage。</div>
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
    concurrency: num('cfgConcurrency', 3),
    frame_count: num('cfgFrameCount', 4),
    max_width: num('cfgMaxWidth', 512),
    preview_cache_max_mb: num('cfgCacheMB', 2048),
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
      const tok = res?.output_tokens ? ` · output_tokens=${res.output_tokens}` : '';
      box.textContent = `✓ 连接成功 (HTTP ${res?.status ?? 200}) · model=${res?.model || payload.model}${tok}`;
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
  document.getElementById('openSettingsBtn')?.addEventListener('click', openSettingsModal);
  document.getElementById('settingsBody')?.addEventListener('click', (e) => {
    if (e.target.id === 'saveSettingsBtn') return saveSettings();
    if (e.target.id === 'testDecisionBtn') return testDecision();
    const copyBtn = e.target.closest('[data-copy-value]');
    if (copyBtn) return copyText(copyBtn.dataset.copyValue);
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
    const modal = document.getElementById('settingsModal');
    if (modal && !modal.classList.contains('hidden')) renderSettingsBody();
  });
}
