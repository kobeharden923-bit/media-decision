const TOKEN_KEY = 'decision_hub_token';

export function getToken() {
  try { return localStorage.getItem(TOKEN_KEY) || ''; } catch { return ''; }
}
export function setToken(value) {
  try {
    if (value) localStorage.setItem(TOKEN_KEY, value);
    else localStorage.removeItem(TOKEN_KEY);
  } catch { /* ignore storage errors */ }
}
export function withToken(url) {
  const t = getToken();
  if (!t) return url;
  const sep = url.includes('?') ? '&' : '?';
  return `${url}${sep}token=${encodeURIComponent(t)}`;
}

export class ApiError extends Error {
  constructor(message, status, payload) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.payload = payload;
  }
}

export async function api(path, options = {}) {
  const { method = 'GET', body, headers = {}, timeoutMs = 120000, signal } = options;
  const h = { ...headers };
  const token = getToken();
  if (token) h.Authorization = `Bearer ${token}`;
  let payload;
  if (body !== undefined && body !== null) {
    if (body instanceof FormData || body instanceof Blob) {
      payload = body;
    } else if (typeof body === 'string') {
      payload = body;
      if (!h['Content-Type']) h['Content-Type'] = 'application/json';
    } else {
      payload = JSON.stringify(body);
      if (!h['Content-Type']) h['Content-Type'] = 'application/json';
    }
  }
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  let abortedByCaller = false;
  const onCallerAbort = () => {
    abortedByCaller = true;
    ctrl.abort();
  };
  if (signal) {
    if (signal.aborted) {
      abortedByCaller = true;
      ctrl.abort();
    } else {
      signal.addEventListener('abort', onCallerAbort, { once: true });
    }
  }
  let res;
  try {
    res = await fetch(path, { method, headers: h, body: payload, signal: ctrl.signal });
  } catch (err) {
    clearTimeout(timer);
    if (signal) signal.removeEventListener('abort', onCallerAbort);
    if (err?.name === 'AbortError') {
      if (abortedByCaller) throw new ApiError('已取消', 0, null);
      throw new ApiError('请求超时', 0, null);
    }
    throw new ApiError(`网络请求失败: ${err?.message || err}`, 0, null);
  }
  clearTimeout(timer);
  if (signal) signal.removeEventListener('abort', onCallerAbort);
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = text; }
  }
  if (res.status === 401) {
    window.dispatchEvent(new CustomEvent('decision-hub-auth-required'));
  }
  if (!res.ok) {
    let msg = data?.error?.message || data?.message || (typeof data === 'string' ? data : '') || `HTTP ${res.status}`;
    if (res.status === 401) msg = '需要有效的访问令牌（请检查 auth_token）';
    throw new ApiError(msg, res.status, data);
  }
  return data;
}

export function qs(params) {
  const sp = new URLSearchParams();
  for (const [key, value] of Object.entries(params || {})) {
    if (value === undefined || value === null || value === '' || value === false) continue;
    sp.set(key, String(value));
  }
  const s = sp.toString();
  return s ? `?${s}` : '';
}

export function formatBytes(n) {
  const v = Number(n) || 0;
  if (v < 1024) return `${v} B`;
  if (v < 1024 * 1024) return `${(v / 1024).toFixed(1)} KB`;
  if (v < 1024 * 1024 * 1024) return `${(v / 1024 / 1024).toFixed(1)} MB`;
  return `${(v / 1024 / 1024 / 1024).toFixed(2)} GB`;
}

export function formatDuration(sec) {
  const v = Number(sec) || 0;
  if (v <= 0) return '—';
  if (v < 60) return `${v.toFixed(1)}s`;
  const m = Math.floor(v / 60);
  const s = Math.round(v % 60);
  return `${m}:${String(s).padStart(2, '0')}`;
}

export function formatTime(ts) {
  if (!ts) return '—';
  if (typeof ts === 'number') {
    const ms = ts > 1e12 ? ts : ts * 1000;
    const d = new Date(ms);
    if (Number.isNaN(d.getTime())) return '—';
    return d.toLocaleString('zh-CN', { hour12: false });
  }
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return String(ts);
  return d.toLocaleString('zh-CN', { hour12: false });
}

export function escapeHtml(value) {
  return String(value ?? '').replace(/[&<>"']/g, (ch) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[ch]));
}
