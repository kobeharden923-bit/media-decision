import { state, toast, confirmAction, emit } from './state.js';
import { loadSources, selectSource } from './sources.js';

const mb = {
  status: null,
  timer: null,
  initialized: false,
  finishing: false,
};

async function bridgeFetch(path, options = {}) {
  const { method = 'GET', body } = options;
  const headers = { Accept: 'application/json' };
  let payload;
  if (body !== undefined && body !== null) {
    payload = JSON.stringify(body);
    headers['Content-Type'] = 'application/json';
  }
  let res;
  try {
    res = await fetch(path, { method, headers, body: payload });
  } catch (err) {
    const e = new Error(`网络请求失败: ${err?.message || err}`);
    e.status = 0;
    throw e;
  }
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = text; }
  }
  if (!res.ok) {
    const msg = data?.error?.message || data?.message || (typeof data === 'string' ? data : '') || `HTTP ${res.status}`;
    const e = new Error(msg);
    e.status = res.status;
    e.payload = data;
    throw e;
  }
  return data;
}

function phaseText(status) {
  const s = status?.sync || {};
  const phase = s.phase || 'idle';
  const scanned = Number(s.scanned || 0);
  const uploaded = Number(s.uploaded_frames || 0);
  const total = Number(s.missing_frames_total || 0);
  const failed = Number(s.failed || 0);
  const failSuffix = failed > 0 ? ` · 失败 ${failed}` : '';
  if (s.running) {
    if (phase === 'uploading') {
      return `正在上传预览帧：已上传 ${uploaded} 帧 / 需补 ${total} 项${failSuffix} · 已扫描 ${scanned}`;
    }
    return `正在扫描相册：已扫描 ${scanned} 项${failSuffix}`;
  }
  if (phase === 'done') return `同步完成 · 已扫描 ${scanned} 项 · 上传 ${uploaded} 帧${failSuffix}`;
  if (phase === 'error') return `同步失败：${s.last_error || '未知错误'}`;
  if (phase === 'cancelled') return '同步已取消';
  const last = status?.last_sync_at ? ` · 上次同步 ${status.last_sync_at}` : '';
  return `尚未同步${last}`;
}

function updateProgressUI() {
  const status = mb.status;
  const s = status?.sync || {};
  const fill = document.getElementById('mbSyncFill');
  const text = document.getElementById('mbSyncText');
  const syncBtn = document.getElementById('mbSyncBtn');
  const cancelBtn = document.getElementById('mbCancelBtn');
  const delBtn = document.getElementById('mbDeleteBtn');
  const running = !!s.running;
  if (text) text.textContent = phaseText(status);
  if (fill) {
    let pct = 0;
    const cls = ['progress-fill'];
    if (s.phase === 'done') pct = 100;
    else if (s.phase === 'error') { pct = 100; cls.push('failed'); }
    else if (s.phase === 'cancelled') { pct = 100; cls.push('paused'); }
    else if (running) {
      const total = Number(s.missing_frames_total || 0);
      const up = Number(s.uploaded_frames || 0);
      pct = total > 0 ? Math.min(95, Math.max(8, Math.round((up / total) * 100))) : 12;
    }
    fill.className = cls.join(' ');
    fill.style.width = `${pct}%`;
  }
  if (syncBtn) {
    syncBtn.disabled = running;
    syncBtn.textContent = running ? '同步中…' : '增量同步相册';
  }
  if (cancelBtn) cancelBtn.disabled = !running;
  if (delBtn) {
    const count = Number(status?.pending_deletes_count || 0);
    delBtn.textContent = `执行手机系统删除（${count} 项待删）`;
    delBtn.disabled = running || !status?.configured || count <= 0;
  }
  const badge = document.getElementById('mbPairBadge');
  if (badge) {
    const configured = !!status?.configured;
    badge.textContent = configured ? '已配对' : '未配对';
    badge.className = `badge ${configured ? 'badge-kept' : 'badge-muted'}`;
  }
  const tokenInput = document.getElementById('mbToken');
  if (tokenInput) {
    tokenInput.placeholder = status?.auth_token_set
      ? `已保存 ${status.auth_token_masked || ''}（留空保持不变）`
      : 'auth_token';
  }
}

function syncInputsFromStatus(status) {
  const hub = document.getElementById('mbHubUrl');
  const device = document.getElementById('mbDeviceName');
  const token = document.getElementById('mbToken');
  const since = document.getElementById('mbSinceDays');
  if (hub) hub.value = status?.hub_url || '';
  if (device) device.value = status?.device_name || '';
  if (token) token.value = '';
  if (since) {
    const def = Number(status?.default_since_days || 7);
    if ([7, 30, 0].includes(def)) since.value = String(def);
  }
}

function shellMarkup() {
  return `
    <div class="mb-head">
      <h2>手机配对与同步</h2>
      <span id="mbPairBadge" class="badge badge-muted">未配对</span>
    </div>
    <div class="form-grid compact">
      <label>Mac Hub 地址
        <input id="mbHubUrl" type="text" placeholder="http://192.168.1.x:8787" autocomplete="off">
      </label>
      <label>配对 Token
        <input id="mbToken" type="password" placeholder="auth_token" autocomplete="off">
      </label>
      <label>设备名称
        <input id="mbDeviceName" type="text" placeholder="我的手机" autocomplete="off">
      </label>
      <button id="mbSaveTestBtn" class="btn btn-primary btn-block" type="button">保存并测试连接</button>
      <div id="mbTestResult" class="test-result hidden"></div>
    </div>
    <div class="mb-sync-box">
      <label>同步范围
        <select id="mbSinceDays">
          <option value="7">最近 7 天</option>
          <option value="30">最近 30 天</option>
          <option value="0">全部（全量校准）</option>
        </select>
      </label>
      <div class="mb-btn-row">
        <button id="mbSyncBtn" class="btn btn-soft" type="button">增量同步相册</button>
        <button id="mbCancelBtn" class="btn btn-ghost" type="button" disabled>取消</button>
      </div>
      <div class="mb-progress">
        <div class="progress-track"><div id="mbSyncFill" class="progress-fill"></div></div>
        <div id="mbSyncText" class="task-status-text">尚未同步</div>
      </div>
    </div>
    <div class="mb-delete-box">
      <button id="mbDeleteBtn" class="btn btn-danger btn-block" type="button" disabled>执行手机系统删除（0 项待删）</button>
      <div id="mbDeleteResult" class="test-result hidden"></div>
      <div class="muted mb-hint">仅执行 Hub 的待删队列；系统确认框由手机弹出，取消的条目会保留在待删队列中。</div>
    </div>`;
}

function schedulePoll(delay = 700) {
  if (mb.timer) clearTimeout(mb.timer);
  mb.timer = setTimeout(() => {
    mb.timer = null;
    pollStatus().catch(() => {});
  }, delay);
}

async function onSyncFinished(status) {
  if (mb.finishing) return;
  mb.finishing = true;
  try {
    const s = status?.sync || {};
    if (s.phase === 'done') {
      const parts = [`同步完成：已扫描 ${s.scanned || 0} 项，上传 ${s.uploaded_frames || 0} 帧`];
      if (s.failed) parts.push(`失败 ${s.failed} 项`);
      toast(parts.join('，'), s.failed ? 'warn' : 'success');
    } else if (s.phase === 'error') {
      toast(`同步失败: ${s.last_error || '未知错误'}`, 'error');
    } else if (s.phase === 'cancelled') {
      toast('同步已取消', 'warn');
    }
    try {
      await loadSources(false);
      const sourceId = status?.source_id;
      if (sourceId && state.sources.some((src) => src.id === sourceId)) {
        if (state.currentSourceId !== sourceId) await selectSource(sourceId);
        else emit('source-changed');
      }
    } catch (err) {
      console.error('mobile sync refresh failed', err);
    }
    emit('refresh-assets');
    emit('cleanup-refresh');
  } finally {
    mb.finishing = false;
  }
}

async function pollStatus() {
  if (!mb.initialized) return;
  let status;
  try {
    status = await bridgeFetch('/_mobile/status');
  } catch {
    return;
  }
  const wasRunning = !!mb.status?.sync?.running;
  mb.status = status;
  updateProgressUI();
  const running = !!status?.sync?.running;
  if (running) {
    schedulePoll(700);
  } else if (wasRunning) {
    await onSyncFinished(status);
  }
}

async function saveAndTest() {
  const hub = document.getElementById('mbHubUrl')?.value.trim() || '';
  const device = document.getElementById('mbDeviceName')?.value.trim() || '';
  const tokenInput = document.getElementById('mbToken');
  const token = tokenInput?.value.trim() || '';
  const box = document.getElementById('mbTestResult');
  if (!hub) return toast('请填写 Mac Hub 地址', 'warn');
  const payload = { hub_url: hub, device_name: device };
  if (token) payload.auth_token = token;
  if (box) {
    box.classList.remove('hidden', 'ok', 'err');
    box.textContent = '正在保存并测试连接…';
  }
  try {
    const status = await bridgeFetch('/_mobile/config', { method: 'PUT', body: payload });
    mb.status = status;
    if (tokenInput) tokenInput.value = '';
    updateProgressUI();
    const res = await bridgeFetch('/_mobile/test-hub', { method: 'POST', body: {} });
    if (box) {
      box.classList.add('ok');
      box.textContent = `✓ 连接成功 · ${res.hub_url} · 已有源 ${res.sources_count ?? 0} 个${res.version ? ` · v${res.version}` : ''}`;
    }
    toast('Hub 配对成功', 'success');
    emit('hub-paired');
    schedulePoll(150);
  } catch (err) {
    if (box) {
      box.classList.add('err');
      box.textContent = `✗ ${err.message}`;
    }
    toast(`连接测试失败: ${err.message}`, 'error');
  }
}

async function startSync() {
  if (!mb.status?.configured) return toast('请先填写并保存 Hub 地址', 'warn');
  const since = Number(document.getElementById('mbSinceDays')?.value ?? 7);
  const btn = document.getElementById('mbSyncBtn');
  if (btn) btn.disabled = true;
  try {
    const st = await bridgeFetch('/_mobile/sync/start', {
      method: 'POST',
      body: { since_days: Number.isFinite(since) ? since : 7 },
    });
    mb.status = { ...(mb.status || {}), sync: st, configured: true };
    updateProgressUI();
    toast(`开始同步相册（${since === 0 ? '全部时间' : `最近 ${since} 天`}）`);
    schedulePoll(250);
  } catch (err) {
    toast(`启动同步失败: ${err.message}`, 'error');
    pollStatus().catch(() => {});
  }
}

async function cancelSync() {
  try {
    await bridgeFetch('/_mobile/sync/cancel', { method: 'POST' });
    toast('已请求取消同步', 'warn');
    schedulePoll(150);
  } catch (err) {
    toast(`取消失败: ${err.message}`, 'error');
  }
}

async function executeDeletes() {
  const count = Number(mb.status?.pending_deletes_count || 0);
  if (count <= 0) return toast('当前没有待删除项', 'info');
  const ok = await confirmAction(
    '执行手机系统删除',
    `确定在手机相册中删除这 ${count} 项吗？系统会弹出确认框，确认后移入系统回收站/最近删除（可恢复）。`,
    '执行删除',
  );
  if (!ok) return;
  const box = document.getElementById('mbDeleteResult');
  const btn = document.getElementById('mbDeleteBtn');
  if (btn) btn.disabled = true;
  if (box) {
    box.classList.remove('hidden', 'ok', 'err');
    box.textContent = '正在调用手机系统删除…';
  }
  try {
    const res = await bridgeFetch('/_mobile/deletes/execute', { method: 'POST' });
    const parts = [`已确认删除 ${res.confirmed ?? 0} 项`];
    if (res.cancelled) parts.push(`用户取消 ${res.cancelled} 项（保留待删）`);
    if (res.failed) parts.push(`失败 ${res.failed} 项`);
    const msg = parts.join('，');
    if (box) {
      box.classList.add(res.failed ? 'err' : 'ok');
      box.textContent = `✓ ${msg}`;
    }
    toast(msg, res.failed ? 'warn' : 'success');
    await pollStatus();
    emit('refresh-assets');
    emit('cleanup-refresh');
  } catch (err) {
    if (box) {
      box.classList.add('err');
      box.textContent = `✗ 执行失败: ${err.message}`;
    }
    toast(`执行手机系统删除失败: ${err.message}`, 'error');
    pollStatus().catch(() => {});
  }
}

function bindPanel() {
  document.getElementById('mbSaveTestBtn')?.addEventListener('click', saveAndTest);
  document.getElementById('mbSyncBtn')?.addEventListener('click', startSync);
  document.getElementById('mbCancelBtn')?.addEventListener('click', cancelSync);
  document.getElementById('mbDeleteBtn')?.addEventListener('click', executeDeletes);
}

export async function initMobileBridge() {
  if (mb.initialized) return;
  const panel = document.getElementById('mobileBridgePanel');
  if (!panel) return;
  let status;
  try {
    status = await bridgeFetch('/_mobile/status');
  } catch (err) {
    // 404 on a normal PC Hub browser: stay completely silent and invisible.
    if (err?.status === 404) return;
    return;
  }
  if (!status || typeof status !== 'object') return;
  mb.initialized = true;
  mb.status = status;
  panel.innerHTML = shellMarkup();
  panel.classList.remove('hidden');
  syncInputsFromStatus(status);
  updateProgressUI();
  bindPanel();
  if (status?.sync?.running) schedulePoll(400);
}
