const state = {
  tab: 'gallery',
  status: null,
  albums: [],
  activeAlbum: null, // null = all albums, '' = unnamed album, string = album name
  assets: [],
  offset: 0,
  hasMore: false,
  permission: 'authorized',
  pendingDeletes: [],
  pendingDeleteKeys: new Set(),
  draftSelectedAlbums: new Set(),
  syncTimer: null,
  sse: null,
  sseTimer: null,
  deletePollTimer: null,
  legacyVisibilityBound: false,
  finishingSync: false,
  galleryLoadSeq: 0,
  loadingMore: false,
  galleryError: '',
  galleryObserver: null,
  lightboxOpen: false,
  lightboxMode: '',
  lightboxIndex: 0,
  lightboxLoadSeq: 0,
  lightboxMediaEndpoint: undefined,
  lightboxMediaEndpointPromise: null,
  lightboxCancelBusy: false,
  lightboxTouch: null,
  lightboxZoom: { scale: 1, tx: 0, ty: 0 },
  lightboxLastTap: null,
  lightboxAnimating: false,
  lightboxAnimSeq: 0,
  lightboxAnimTimer: null,
  networkPermission: null,
  networkCheckBusy: false,
  qrStream: null,
  qrTimer: null,
  qrDecoding: false,
  nativeEventBound: false,
  blackoutOpen: false,
  blackoutTimer: null,
  blackoutLastTap: 0,
};

const isAndroidWebView = typeof window.mygoAndroid !== 'undefined';

function $(id) {
  return document.getElementById(id);
}

function toast(msg, kind = 'info') {
  const container = $('toastContainer');
  if (!container || !msg) return;
  const el = document.createElement('div');
  el.className = `toast ${kind}`;
  el.textContent = msg;
  container.appendChild(el);
  setTimeout(() => el.remove(), 3400);
}

async function api(path, options = {}) {
  const { method = 'GET', body, rawBody, contentType } = options;
  const headers = { Accept: 'application/json' };
  let payload = rawBody;
  if (rawBody !== undefined) {
    if (contentType) headers['Content-Type'] = contentType;
  } else if (body !== undefined && body !== null) {
    payload = JSON.stringify(body);
    headers['Content-Type'] = 'application/json';
  }
  const res = await fetch(path, { method, headers, body: payload });
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = text; }
  }
  if (!res.ok) {
    const msg = data?.error?.message || data?.message || (typeof data === 'string' ? data : '') || `HTTP ${res.status}`;
    const err = new Error(msg);
    err.status = res.status;
    err.payload = data;
    throw err;
  }
  return data;
}

function albumLabel(name) {
  return name && name.trim() ? name : '未命名相册';
}

function thumbUrl(localId, mediaType = '', width = 256) {
  const p = new URLSearchParams({ id: localId, w: String(width) });
  if (mediaType) p.set('type', mediaType);
  return `/_mobile/local/thumb?${p.toString()}`;
}

function formatBytes(n) {
  const v = Number(n || 0);
  if (v < 1024) return `${v} B`;
  if (v < 1024 * 1024) return `${(v / 1024).toFixed(1)} KB`;
  if (v < 1024 * 1024 * 1024) return `${(v / (1024 * 1024)).toFixed(1)} MB`;
  return `${(v / (1024 * 1024 * 1024)).toFixed(2)} GB`;
}

function formatDuration(sec) {
  const total = Math.max(0, Math.round(Number(sec || 0)));
  const m = Math.floor(total / 60);
  const s = total % 60;
  return `${m}:${String(s).padStart(2, '0')}`;
}

function switchTab(tab) {
  state.tab = tab;
  document.querySelectorAll('.tab-view').forEach((sec) => {
    sec.classList.toggle('active', sec.id === (tab === 'gallery' ? 'tabGallery' : tab === 'deletes' ? 'tabDeletes' : 'tabConnect'));
  });
  $('deleteFooter')?.classList.toggle('hidden', tab !== 'deletes');
  document.querySelectorAll('.nav-btn').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.tab === tab);
  });
  if (tab === 'gallery') {
    $('headerTitle').textContent = '相册';
    $('headerSub').textContent = state.status?.configured ? `已配对 · ${state.status.device_name || '本机'}` : '本机照片与视频（未配对 Hub）';
    setTimeout(() => { maybeLoadMoreIfNear(); }, 0);
  } else if (tab === 'deletes') {
    $('headerTitle').textContent = '待删';
    $('headerSub').textContent = 'Web 控制台复检后下发到这里确认';
    loadPendingDeletes().catch(() => {});
  } else {
    $('headerTitle').textContent = '连接';
    $('headerSub').textContent = '扫码配对与 Hub 服务器配置';
  }
}

function syncRangeText(days) {
  if (days === 0) return '全量校准（全部时间）';
  return `最近 ${days} 天（增量）`;
}

function keepAlivePlatform(st) {
  const raw = String(st?.platform || '').toLowerCase();
  if (raw === 'android' || raw === 'ios') return raw;
  if (typeof window.mygoAndroid !== 'undefined') return 'android';
  const ua = String(navigator.userAgent || '');
  if (/iPhone|iPad|iPod/i.test(ua)) return 'ios';
  if (/Android/i.test(ua)) return 'android';
  return raw || 'mobile';
}

function renderKeepAliveControls(st) {
  const ka = st?.keep_alive || {};
  const platform = keepAlivePlatform(st);
  const cb = $('cfgKeepAliveEnabled');
  const awake = $('cfgKeepAwakeEnabled');
  const idleSel = $('cfgKeepAliveIdleMinutes');
  const desc = $('keepAliveDesc');
  if (cb) cb.checked = Boolean(ka.enabled);
  if (awake) awake.checked = ka.keep_awake !== false;
  if (idleSel) {
    const idleVal = String(Number(ka.idle_minutes ?? 30));
    if ([...idleSel.options].some((o) => o.value === idleVal)) idleSel.value = idleVal;
    else idleSel.value = '30';
  }
  if (desc) {
    if (platform === 'android') {
      desc.textContent = 'Android 将启动前台服务并持有网络/唤醒锁，锁屏或切后台后仍可继续响应电脑端原图请求。';
    } else if (platform === 'ios') {
      desc.textContent = 'iOS 将使用静音音频在后台保持连接（不打断其他音频），锁屏或切后台后仍可继续向电脑端提供原图。';
    } else {
      desc.textContent = '开启后切后台或锁屏仍可保持与 Hub 的连接。';
    }
  }
  const batteryRow = $('batteryOptRow');
  if (batteryRow) {
    const show = platform === 'android' && !ka.battery_optimization_ignored;
    batteryRow.classList.toggle('hidden', !show);
  }
  const statusBar = $('keepAliveStatusBar');
  if (statusBar) {
    let cls = '';
    let text = '未开启';
    if (ka.enabled) {
      if (ka.idle_paused) {
        cls = 'paused';
        text = '空闲已自动暂停，回前台自动恢复';
      } else if (ka.keep_alive_active || st?.sync?.running) {
        cls = 'active';
        const idleMinutes = Number(ka.idle_minutes || 0);
        if (idleMinutes > 0) {
          const remSec = Math.max(0, Number(ka.idle_remaining_sec || 0));
          const remMin = Math.max(1, Math.ceil(remSec / 60));
          text = `后台保活运行中（剩余 ${remMin} 分钟省电暂停）`;
        } else {
          text = '后台保活运行中（不自动关闭省电）';
        }
      } else {
        text = '后台保活已开启（等待原生生效）';
      }
    }
    if (ka.last_error) text += ` · ${ka.last_error}`;
    statusBar.textContent = text;
    statusBar.className = `keepalive-status-bar${cls ? ' ' + cls : ''}`;
  }
}

async function saveKeepAlivePatch(patch, okMessage) {
  try {
    const st = await api('/_mobile/config', { method: 'PUT', body: patch });
    if (st && typeof st === 'object') state.status = st;
    renderStatus();
    if (okMessage) toast(okMessage, 'success');
  } catch (err) {
    toast(`保存保活设置失败：${err.message}`, 'error');
    refreshStatus(false).catch(() => {});
  }
}

function updateBlackoutView() {
  const clock = $('blackoutClock');
  const status = $('blackoutStatus');
  const now = new Date();
  if (clock) clock.textContent = `${String(now.getHours()).padStart(2, '0')}:${String(now.getMinutes()).padStart(2, '0')}`;
  if (!status) return;
  const st = state.status || {};
  const ka = st.keep_alive || {};
  const sync = st.sync || {};
  if (sync.running) {
    const total = Number(sync.missing_frames_total || 0);
    const uploaded = Number(sync.uploaded_frames || 0);
    status.textContent = sync.phase === 'uploading'
      ? `正在同步 · 已上传 ${uploaded}/${total} 帧`
      : `正在扫描相册 · 已扫描 ${Number(sync.scanned || 0)} 项`;
  } else if (ka.enabled) {
    if (ka.idle_paused) {
      status.textContent = '空闲已自动暂停保活 · 回到前台自动恢复';
    } else if (ka.keep_alive_active) {
      status.textContent = `后台保活运行中 · ${st.device_name || '本机'} 在线`;
    } else {
      status.textContent = '后台保活已开启 · 等待原生生效';
    }
  } else {
    status.textContent = st.configured ? '已连接 Hub · 未开启后台保活' : '尚未配对 Hub';
  }
}

function openBlackoutMode() {
  const overlay = $('blackoutOverlay');
  if (!overlay) return;
  state.blackoutOpen = true;
  state.blackoutLastTap = 0;
  overlay.classList.remove('hidden');
  updateBlackoutView();
  if (state.blackoutTimer) clearInterval(state.blackoutTimer);
  state.blackoutTimer = setInterval(() => {
    if (!state.blackoutOpen) return;
    updateBlackoutView();
  }, 1000);
}

function closeBlackoutMode() {
  const overlay = $('blackoutOverlay');
  if (overlay) overlay.classList.add('hidden');
  state.blackoutOpen = false;
  if (state.blackoutTimer) {
    clearInterval(state.blackoutTimer);
    state.blackoutTimer = null;
  }
}

function renderNetworkPermissionBanner() {
  const banner = $('networkPermBanner');
  if (!banner) return;
  const np = state.networkPermission || state.status?.network_permission || null;
  const status = String(np?.status || '');
  const configured = Boolean(state.status?.configured || state.status?.hub_url);
  let show = false;
  let mode = 'warn';
  let title = '';
  let detail = '';
  let showSettings = false;
  if (status === 'wireless_restricted') {
    show = true;
    mode = 'warn';
    title = '需要开启网络权限';
    detail = '国行 iPhone 重装后默认禁止联网，请前往系统设置 → 无线数据，选择「无线局域网」';
    showSettings = true;
  } else if (status === 'local_network_denied') {
    show = true;
    mode = 'warn';
    title = '需要开启本地网络权限';
    detail = '请前往系统设置开启「本地网络」以连接局域网 Hub';
    showSettings = true;
  } else if (status === 'no_wifi' && configured) {
    show = true;
    mode = 'info';
    title = '当前未连接 Wi-Fi';
    detail = '请连接到与 Mac Hub 同一局域网的 WLAN';
    showSettings = false;
  }
  banner.classList.toggle('hidden', !show);
  if (!show) return;
  banner.classList.toggle('is-info', mode === 'info');
  const titleEl = $('networkPermTitle');
  const detailEl = $('networkPermDetail');
  if (titleEl) titleEl.textContent = title;
  if (detailEl) detailEl.textContent = detail;
  const settingsBtn = $('networkOpenSettingsBtn');
  const recheckBtn = $('networkRecheckBtn');
  if (settingsBtn) {
    settingsBtn.classList.toggle('hidden', !showSettings);
    settingsBtn.disabled = state.networkCheckBusy;
  }
  if (recheckBtn) {
    recheckBtn.disabled = state.networkCheckBusy;
    recheckBtn.textContent = state.networkCheckBusy ? '检测中…' : '重新检测';
  }
}

function applyNetworkPermissionSnapshot(np, opts = {}) {
  if (!np || typeof np !== 'object') return null;
  state.networkPermission = np;
  if (state.status && typeof state.status === 'object') {
    state.status.network_permission = np;
  }
  renderNetworkPermissionBanner();
  if (opts.refreshStatus !== false && np.status === 'ok' && state.status?.configured) {
    refreshStatus(false).catch(() => {});
  }
  return np;
}

async function checkNetworkPermission(probe = false, opts = {}) {
  if (state.networkCheckBusy) return state.networkPermission;
  state.networkCheckBusy = true;
  renderNetworkPermissionBanner();
  try {
    const res = await api('/_mobile/network/check', {
      method: 'POST',
      body: { probe: Boolean(probe) },
    });
    const np = applyNetworkPermissionSnapshot(res?.network_permission || res, opts);
    return np;
  } catch (err) {
    if (!opts.silent) toast(`网络权限检测失败：${err.message}`, 'error');
    return null;
  } finally {
    state.networkCheckBusy = false;
    renderNetworkPermissionBanner();
  }
}

function renderStatus() {
  const st = state.status;
  const configured = !!st?.configured;
  const pill = $('connPill');
  if (pill) {
    pill.className = `conn-pill ${configured ? 'connected' : 'disconnected'}`;
    $('connPillText').textContent = configured ? '已连接' : '未配对';
  }

  const selected = Array.isArray(st?.selected_albums) ? st.selected_albums : [];
  const albumsSummary = selected.length > 0 ? `已选 ${selected.length} 个相册：${selected.map(albumLabel).join('、')}` : '全部相册（不限制）';
  $('syncAlbumsLabel').textContent = selected.length > 0 ? `已选 ${selected.length} 个相册` : '全部相册';
  $('syncRangeLabel').textContent = syncRangeText(Number(st?.default_since_days ?? 7));
  $('cfgAlbumsSummary').textContent = albumsSummary;

  const s = st?.sync || {};
  const running = !!s.running;
  const phase = s.phase || 'idle';
  const scanned = Number(s.scanned || 0);
  const uploaded = Number(s.uploaded_frames || 0);
  const total = Number(s.missing_frames_total || 0);
  const failed = Number(s.failed || 0);
  const failSuffix = failed > 0 ? ` · 失败 ${failed}` : '';

  let statusMsg = '尚未同步';
  let pct = 0;
  let cls = 'progress-fill';
  if (!configured) {
    statusMsg = '请先到「连接」页扫码或填写 Hub 地址';
  } else if (running) {
    if (phase === 'uploading') {
      statusMsg = `正在上传预览帧 ${uploaded} / 需补 ${total}${failSuffix}（已扫描 ${scanned} 项）`;
      pct = total > 0 ? Math.min(95, Math.max(10, Math.round((uploaded / total) * 100))) : 15;
    } else {
      statusMsg = `正在扫描本机相册… 已扫描 ${scanned} 项${failSuffix}`;
      pct = 15;
    }
  } else if (phase === 'done') {
    statusMsg = `同步完成 · 扫描 ${scanned} 项 · 上传 ${uploaded} 帧${failSuffix}`;
    pct = 100;
    cls += ' done';
  } else if (phase === 'error') {
    statusMsg = `同步失败：${s.last_error || '未知错误'}`;
    pct = 100;
    cls += ' error';
  } else if (phase === 'cancelled') {
    statusMsg = '同步已取消';
    pct = 100;
    cls += ' cancelled';
  } else if (st?.last_sync_at) {
    statusMsg = `上次同步：${st.last_sync_at}`;
  }

  $('syncStatusText').textContent = statusMsg;
  const fill = $('syncFill');
  fill.className = cls;
  fill.style.width = `${pct}%`;

  const syncBtn = $('syncStartBtn');
  syncBtn.disabled = running || !configured;
  syncBtn.textContent = running ? '同步中…' : '同步到 Hub';
  $('syncCancelBtn').classList.toggle('hidden', !running);

  const count = Number(st?.pending_deletes_count || state.pendingDeletes.length || 0);
  updateDeleteBadge(count);
  renderKeepAliveControls(st);
  if (st?.network_permission && typeof st.network_permission === 'object') {
    state.networkPermission = st.network_permission;
  }
  renderNetworkPermissionBanner();
  if (state.blackoutOpen) updateBlackoutView();

  if (state.tab === 'gallery') {
    $('headerSub').textContent = configured ? `已配对 · ${st.device_name || '本机'}` : '本机照片与视频（未配对 Hub）';
  }
}

function updateDeleteBadge(count) {
  const badge = $('deleteNavBadge');
  if (!badge) return;
  if (count > 0) {
    badge.textContent = count > 99 ? '99+' : String(count);
    badge.classList.remove('hidden');
  } else {
    badge.classList.add('hidden');
  }
}

function populateConnectForm(st) {
  if (!st) return;
  if (!$('cfgHubUrl').matches(':focus')) $('cfgHubUrl').value = st.hub_url || '';
  if (!$('cfgDeviceName').matches(':focus')) $('cfgDeviceName').value = st.device_name || '';
  $('cfgAuthToken').placeholder = st.auth_token_set ? `已保存 ${st.auth_token_masked || ''}（留空不变）` : 'auth_token';
  const days = Number(st.default_since_days ?? 7);
  if ([0, 7, 30].includes(days)) {
    $('cfgSinceDays').value = String(days);
  }
}

async function refreshStatus(updateForm = false) {
  const st = await api('/_mobile/status');
  const prevRunning = !!state.status?.sync?.running;
  state.status = st;
  renderStatus();
  if (updateForm) populateConnectForm(st);

  if (st?.sync?.running) {
    state.finishingSync = false;
    scheduleSyncPoll();
  } else if (prevRunning && !state.finishingSync) {
    state.finishingSync = true;
    const phase = st?.sync?.phase;
    if (phase === 'done') {
      toast(`同步完成：扫描 ${st.sync.scanned || 0} 项，上传 ${st.sync.uploaded_frames || 0} 帧`, 'success');
    } else if (phase === 'error') {
      toast(`同步失败：${st.sync.last_error || '未知错误'}`, 'error');
    } else if (phase === 'cancelled') {
      toast('同步已取消', 'warn');
    }
    await loadLocalAlbums(true).catch(() => {});
    await loadLocalAssets(true).catch(() => {});
    state.finishingSync = false;
  }
  return st;
}

function scheduleSyncPoll() {
  if (state.syncTimer) clearTimeout(state.syncTimer);
  state.syncTimer = setTimeout(() => {
    state.syncTimer = null;
    refreshStatus(false).catch(() => {});
  }, 800);
}

function renderPermissionBanners(perm) {
  state.permission = perm || 'authorized';
  $('permBanner').classList.toggle('hidden', perm !== 'denied');
  $('limitedBanner').classList.toggle('hidden', perm !== 'limited');
}

function renderAlbumPills() {
  const wrap = $('albumPills');
  if (!wrap) return;
  wrap.replaceChildren();

  const totalCount = state.albums.reduce((acc, a) => acc + Number(a.count || 0), 0);
  const allBtn = document.createElement('button');
  allBtn.type = 'button';
  allBtn.className = `album-pill ${state.activeAlbum === null ? 'active' : ''}`;
  allBtn.textContent = `全部 (${totalCount})`;
  allBtn.addEventListener('click', () => {
    if (state.activeAlbum === null) return;
    state.activeAlbum = null;
    renderAlbumPills();
    loadLocalAssets(true).catch((err) => toast(err.message, 'error'));
  });
  wrap.appendChild(allBtn);

  for (const alb of state.albums) {
    const btn = document.createElement('button');
    btn.type = 'button';
    const isActive = state.activeAlbum === alb.name;
    btn.className = `album-pill ${isActive ? 'active' : ''}`;
    btn.textContent = `${albumLabel(alb.name)} (${alb.count})`;
    btn.addEventListener('click', () => {
      if (state.activeAlbum === alb.name) return;
      state.activeAlbum = alb.name;
      renderAlbumPills();
      loadLocalAssets(true).catch((err) => toast(err.message, 'error'));
    });
    wrap.appendChild(btn);
  }
}

async function loadLocalAlbums(silent = false) {
  try {
    const resp = await api('/_mobile/local/albums');
    renderPermissionBanners(resp.permission);
    state.albums = Array.isArray(resp.albums) ? resp.albums : [];
    renderAlbumPills();
  } catch (err) {
    if (!silent) toast(`加载相册失败：${err.message}`, 'error');
  }
}

function dedupeLocalAssets(items) {
  const seen = new Set();
  const out = [];
  for (const item of Array.isArray(items) ? items : []) {
    if (!item || !item.local_id || seen.has(item.local_id)) continue;
    seen.add(item.local_id);
    out.push(item);
  }
  return out;
}

function syncTilePendingBadge(tile) {
  if (!tile) return;
  const localId = tile.dataset.localId || '';
  const isPending = state.pendingDeleteKeys.has(localId);
  let pendingBadge = tile.querySelector('.tile-pending-del');
  let syncedDot = tile.querySelector('.tile-synced');
  if (isPending) {
    if (!pendingBadge) {
      pendingBadge = document.createElement('span');
      pendingBadge.className = 'tile-badge tile-pending-del';
      pendingBadge.textContent = '待删';
      tile.appendChild(pendingBadge);
    }
    if (syncedDot) syncedDot.remove();
  } else {
    if (pendingBadge) pendingBadge.remove();
    if (tile.dataset.synced === '1' && !syncedDot) {
      syncedDot = document.createElement('span');
      syncedDot.className = 'tile-badge tile-synced';
      syncedDot.title = '已同步';
      tile.appendChild(syncedDot);
    } else if (tile.dataset.synced !== '1' && syncedDot) {
      syncedDot.remove();
    }
  }
}

function createGalleryTile(item) {
  const tile = document.createElement('div');
  tile.className = 'media-tile';
  tile.dataset.localId = item.local_id;
  tile.dataset.synced = item.synced ? '1' : '0';

  const img = document.createElement('img');
  img.loading = 'lazy';
  img.alt = item.filename || item.local_id;
  img.src = thumbUrl(item.local_id, item.media_type, 256);
  tile.appendChild(img);

  if (item.media_type === 'video') {
    const vid = document.createElement('span');
    vid.className = 'tile-badge tile-video';
    vid.textContent = formatDuration(item.duration);
    tile.appendChild(vid);
  }
  syncTilePendingBadge(tile);
  tile.addEventListener('click', () => openGalleryLightbox(item.local_id));
  return tile;
}

function appendGalleryTiles(newItems) {
  const grid = $('galleryGrid');
  if (!grid || !Array.isArray(newItems) || newItems.length === 0) return;
  const frag = document.createDocumentFragment();
  for (const item of newItems) {
    if (!item || !item.local_id) continue;
    frag.appendChild(createGalleryTile(item));
  }
  grid.appendChild(frag);
  if (state.assets.length > 0) $('galleryEmpty')?.classList.add('hidden');
}

function renderGalleryGrid() {
  const grid = $('galleryGrid');
  if (!grid) return;
  grid.replaceChildren();

  if (state.assets.length === 0) {
    $('galleryEmpty')?.classList.remove('hidden');
    const emptyText = $('galleryEmptyText');
    if (emptyText) {
      emptyText.textContent = state.permission === 'denied'
        ? '请先授予相册权限后再浏览本机照片'
        : '当前相册暂无照片或视频';
    }
    renderGalleryStreamStatus();
    return;
  }
  $('galleryEmpty')?.classList.add('hidden');
  appendGalleryTiles(state.assets);
  renderGalleryStreamStatus();
}

function syncGalleryPendingBadges() {
  document.querySelectorAll('#galleryGrid .media-tile').forEach((tile) => syncTilePendingBadge(tile));
}

function renderGalleryStreamStatus() {
  const text = $('galleryStreamText');
  const retry = $('galleryRetryBtn');
  if (!text) return;
  const n = state.assets.length;
  if (state.galleryError) {
    text.textContent = `加载失败：${state.galleryError}`;
    retry?.classList.remove('hidden');
    return;
  }
  retry?.classList.add('hidden');
  if (state.loadingMore) {
    text.textContent = n > 0 ? '正在继续加载…' : '正在加载相册…';
  } else if (state.hasMore) {
    text.textContent = n > 0 ? `已加载 ${n} 项，上滑继续加载` : '正在准备相册…';
  } else if (n > 0) {
    text.textContent = `已加载全部 ${n} 项`;
  } else {
    text.textContent = '暂无照片或视频';
  }
}

function maybeLoadMoreIfNear() {
  if (state.tab !== 'gallery' || state.loadingMore || state.galleryError || !state.hasMore) return;
  const host = document.querySelector('.tab-host');
  const sentinel = $('gallerySentinel');
  if (!host || !sentinel) return;
  const hostRect = host.getBoundingClientRect();
  const sentinelRect = sentinel.getBoundingClientRect();
  if (sentinelRect.top <= hostRect.bottom + 300 && sentinelRect.bottom >= hostRect.top - 300) {
    loadLocalAssets(false).catch(() => {});
  }
}

function initGalleryStreamObserver() {
  if (state.galleryObserver) {
    state.galleryObserver.disconnect();
    state.galleryObserver = null;
  }
  if (typeof IntersectionObserver === 'undefined') return;
  const root = document.querySelector('.tab-host');
  const sentinel = $('gallerySentinel');
  if (!root || !sentinel) return;
  state.galleryObserver = new IntersectionObserver((entries) => {
    if (entries.some((entry) => entry.isIntersecting)) {
      maybeLoadMoreIfNear();
    }
  }, { root, rootMargin: '300px 0px' });
  state.galleryObserver.observe(sentinel);
}

async function loadLocalAssets(reset = true) {
  if (!reset && (state.loadingMore || !state.hasMore)) return;
  const seq = ++state.galleryLoadSeq;
  const requestOffset = reset ? 0 : state.offset;
  if (reset) {
    state.offset = 0;
    state.assets = [];
    state.hasMore = false;
    state.galleryError = '';
    if (state.lightboxOpen && state.lightboxMode === 'gallery') closeLightbox();
    state.loadingMore = true;
    renderGalleryGrid();
  } else {
    state.loadingMore = true;
    state.galleryError = '';
    renderGalleryStreamStatus();
  }
  const p = new URLSearchParams({
    offset: String(requestOffset),
    limit: '60',
  });
  if (state.activeAlbum === null) {
    p.set('all', '1');
  } else {
    p.set('all', '0');
    p.set('album', state.activeAlbum);
  }
  try {
    const resp = await api(`/_mobile/local/assets?${p.toString()}`);
    if (seq !== state.galleryLoadSeq) return;
    renderPermissionBanners(resp.permission);
    const items = Array.isArray(resp.items) ? resp.items : [];
    if (reset) {
      state.assets = dedupeLocalAssets(items);
      state.offset = requestOffset + items.length;
      state.hasMore = !!resp.has_more && items.length > 0;
      renderGalleryGrid();
    } else {
      const existing = new Set(state.assets.map((a) => a.local_id));
      const newItems = [];
      for (const item of items) {
        if (!item || !item.local_id || existing.has(item.local_id)) continue;
        existing.add(item.local_id);
        newItems.push(item);
      }
      state.assets.push(...newItems);
      state.offset = requestOffset + items.length;
      state.hasMore = !!resp.has_more && items.length > 0;
      appendGalleryTiles(newItems);
      if (state.lightboxOpen && state.lightboxMode === 'gallery') renderLightboxChrome();
    }
    state.galleryError = '';
  } catch (err) {
    if (seq !== state.galleryLoadSeq) return;
    state.galleryError = err?.message || String(err);
    throw err;
  } finally {
    if (seq === state.galleryLoadSeq) {
      state.loadingMore = false;
      renderGalleryStreamStatus();
      if (!state.galleryError) {
        setTimeout(() => { maybeLoadMoreIfNear(); }, 0);
      }
    }
  }
}

function syncDeleteLightboxAfterPendingRefresh(activeDeleteId) {
  if (!state.lightboxOpen || state.lightboxMode !== 'deletes' || state.lightboxCancelBusy) return;
  if (state.pendingDeletes.length === 0) {
    closeLightbox();
    return;
  }
  if (activeDeleteId === null) return;
  const newIdx = state.pendingDeletes.findIndex((it) => it.id === activeDeleteId);
  if (newIdx >= 0) {
    state.lightboxIndex = newIdx;
    renderLightboxChrome();
  } else {
    state.lightboxIndex = Math.min(state.lightboxIndex, state.pendingDeletes.length - 1);
    renderLightboxCurrent();
  }
}

async function loadPendingDeletes() {
  const activeDeleteId = (state.lightboxOpen && state.lightboxMode === 'deletes') ? (currentLightboxItem()?.id ?? null) : null;
  if (!state.status?.configured) {
    state.pendingDeletes = [];
    state.pendingDeleteKeys = new Set();
    if (state.status) state.status.pending_deletes_count = 0;
    renderDeletes();
    syncGalleryPendingBadges();
    syncDeleteLightboxAfterPendingRefresh(activeDeleteId);
    return;
  }
  const data = await api('/_mobile/deletes/pending');
  const intents = Array.isArray(data?.intents) ? data.intents : [];
  state.pendingDeletes = intents;
  state.pendingDeleteKeys = new Set(intents.map((it) => it.asset_key));
  if (state.status) state.status.pending_deletes_count = intents.length;
  updateDeleteBadge(intents.length);
  renderDeletes();
  syncGalleryPendingBadges();
  syncDeleteLightboxAfterPendingRefresh(activeDeleteId);
}

function renderDeletes() {
  const list = state.pendingDeletes;
  const n = list.length;
  $('deleteHeadline').textContent = n > 0 ? `共 ${n} 项待移入系统回收站` : '待删除队列';
  const execBtn = $('execDeleteBtn');
  execBtn.textContent = `确认移入系统回收站（${n} 项）`;
  execBtn.disabled = n === 0 || !!state.status?.sync?.running;

  const grid = $('deleteGrid');
  grid.replaceChildren();

  if (n === 0) {
    $('deleteEmpty').classList.remove('hidden');
    $('deleteEmptyText').textContent = state.status?.configured
      ? '暂无待删除照片；在电脑 Web 控制台筛选提交后会同步到这里'
      : '尚未连接 Hub，请先到「连接」页扫码配对';
    return;
  }
  $('deleteEmpty').classList.add('hidden');

  const frag = document.createDocumentFragment();
  for (const it of list) {
    const tile = document.createElement('div');
    tile.className = 'media-tile';
    tile.dataset.intentId = String(it.id);

    const img = document.createElement('img');
    img.loading = 'lazy';
    img.alt = it.filename || it.asset_key;
    img.src = thumbUrl(it.asset_key, it.media_type || '', 256);
    img.onerror = () => {
      if (it.asset_id && !img.dataset.fallbackUsed) {
        img.dataset.fallbackUsed = '1';
        img.src = `/api/v1/assets/${it.asset_id}/thumb`;
      }
    };
    tile.appendChild(img);

    const footer = document.createElement('div');
    footer.className = 'tile-footer';
    footer.textContent = it.filename || it.asset_key;
    tile.appendChild(footer);

    tile.addEventListener('click', () => openDeleteLightbox(it.id));
    frag.appendChild(tile);
  }
  grid.appendChild(frag);
}

async function executePendingDeletes() {
  const btn = $('execDeleteBtn');
  const box = $('deleteResultBanner');
  btn.disabled = true;
  btn.textContent = '正在拉起系统确认…';
  try {
    const res = await api('/_mobile/deletes/execute', { method: 'POST' });
    const parts = [
      `已移入回收站 ${res.confirmed || 0} 项`,
      res.cancelled ? `取消 ${res.cancelled} 项（已保留在队列）` : '',
      res.failed ? `失败 ${res.failed} 项` : '',
    ].filter(Boolean);
    box.textContent = parts.join(' · ');
    box.className = `status-box ${res.failed ? 'err' : 'ok'}`;
    toast(parts[0], res.failed ? 'warn' : 'success');
    await Promise.allSettled([
      refreshStatus(false),
      loadPendingDeletes(),
      loadLocalAlbums(true),
      loadLocalAssets(true),
    ]);
  } catch (err) {
    box.textContent = `执行删除失败：${err.message}`;
    box.className = 'status-box err';
    toast(err.message, 'error');
  } finally {
    renderDeletes();
  }
}

async function openAlbumsModal() {
  if (state.albums.length === 0) {
    await loadLocalAlbums(true);
  }
  const saved = Array.isArray(state.status?.selected_albums) ? state.status.selected_albums : [];
  state.draftSelectedAlbums = new Set(saved);
  renderAlbumsChecklist();
  $('albumsModal').classList.remove('hidden');
}

function renderAlbumsChecklist() {
  const list = $('albumsCheckList');
  list.replaceChildren();

  if (state.albums.length === 0) {
    const empty = document.createElement('div');
    empty.className = 'muted';
    empty.style.padding = '16px 0';
    empty.textContent = state.permission === 'denied' ? '请先授予相册权限' : '未读取到系统相册';
    list.appendChild(empty);
  } else {
    for (const alb of state.albums) {
      const row = document.createElement('label');
      row.className = 'album-row';

      const img = document.createElement('img');
      if (alb.cover_local_id) {
        img.src = thumbUrl(alb.cover_local_id, alb.cover_media_type || '', 128);
      }
      img.alt = albumLabel(alb.name);

      const info = document.createElement('div');
      info.className = 'album-row-info';
      const strong = document.createElement('strong');
      strong.textContent = albumLabel(alb.name);
      const count = document.createElement('span');
      count.textContent = `${alb.count} 项`;
      info.append(strong, count);

      const cb = document.createElement('input');
      cb.type = 'checkbox';
      cb.checked = state.draftSelectedAlbums.has(alb.name);
      cb.addEventListener('change', () => {
        if (cb.checked) state.draftSelectedAlbums.add(alb.name);
        else state.draftSelectedAlbums.delete(alb.name);
        updateAlbumsHint();
      });

      row.append(img, info, cb);
      list.appendChild(row);
    }
  }
  updateAlbumsHint();
}

function updateAlbumsHint() {
  const n = state.draftSelectedAlbums.size;
  $('albumsSelectedHint').textContent = n > 0 ? `已选 ${n} 个相册` : '不勾选即同步全部相册';
}

async function saveSelectedAlbums() {
  const selected = Array.from(state.draftSelectedAlbums);
  await api('/_mobile/config', {
    method: 'PUT',
    body: { selected_albums: selected },
  });
  await refreshStatus(false);
  $('albumsModal').classList.add('hidden');
  toast(selected.length ? `已保存 ${selected.length} 个同步相册` : '已切换为同步全部相册', 'success');
}

async function saveAndTestConnection(override = null) {
  const box = $('connectTestResult');
  const patch = {
    hub_url: (override?.hub_url ?? $('cfgHubUrl').value).trim(),
    device_name: $('cfgDeviceName').value.trim() || '我的手机',
    default_since_days: Number($('cfgSinceDays').value),
  };
  const tokenVal = override?.auth_token !== undefined ? override.auth_token : $('cfgAuthToken').value.trim();
  if (tokenVal !== '') {
    patch.auth_token = tokenVal;
  }

  if (!patch.hub_url) {
    toast('请填写或扫码获取 Hub 地址', 'warn');
    return;
  }

  box.className = 'status-box';
  box.textContent = '正在测试连接…';

  try {
    const res = await api('/_mobile/test-hub', { method: 'POST', body: patch });
    await api('/_mobile/config', { method: 'PUT', body: patch });
    $('cfgAuthToken').value = '';
    await refreshStatus(true);
    connectSSE();
    await loadPendingDeletes().catch(() => {});
    box.className = 'status-box ok';
    box.textContent = `✓ 连接成功（延迟 ${res.latency_ms ?? 0}ms · 现有 ${res.sources_count ?? 0} 个媒体源）`;
    toast('Hub 配对成功', 'success');
  } catch (err) {
    box.className = 'status-box err';
    box.textContent = `✗ 连接失败：${err.message}`;
    toast(`连接失败：${err.message}`, 'error');
  }
}

function connectSSE() {
  if (state.deletePollTimer) {
    clearInterval(state.deletePollTimer);
    state.deletePollTimer = null;
  }
  if (typeof window.mygo?.on === 'function') {
    // Native channel mode: Android WebView buffers proxied SSE responses, so
    // events arrive through the Go event loop via mygo.on("hub:event").
    if (state.sse) {
      try { state.sse.close(); } catch { /* ignore */ }
      state.sse = null;
    }
    if (state.sseTimer) {
      clearTimeout(state.sseTimer);
      state.sseTimer = null;
    }
    if (!state.nativeEventBound) {
      state.nativeEventBound = true;
      window.mygo.on('hub:event', (payload) => {
        let evt = payload;
        if (typeof evt === 'string') {
          try { evt = JSON.parse(evt); } catch { evt = null; }
        }
        const name = evt?.event;
        if (name === 'delete_intents.changed' || name === 'mobile.ack') {
          loadPendingDeletes().catch(() => {});
        }
        if (name === 'mobile.keepalive') {
          refreshStatus(false).catch(() => {});
        }
        if (name === 'mobile.network') {
          let payload = evt?.data;
          if (typeof payload === 'string') {
            try { payload = JSON.parse(payload); } catch { payload = null; }
          }
          if (payload && typeof payload === 'object') {
            applyNetworkPermissionSnapshot(payload);
          } else {
            checkNetworkPermission(false, { silent: true, refreshStatus: false }).catch(() => {});
          }
        }
      });
    }
    return;
  }
  if (typeof window.mygoAndroid !== 'undefined') {
    // Old Android WebView without document-start scripts: proxied EventSource
    // SSE responses are buffered by WebResourceResponse, so poll the pending
    // delete queue while visible instead of opening EventSource.
    if (state.sse) {
      try { state.sse.close(); } catch { /* ignore */ }
      state.sse = null;
    }
    if (state.sseTimer) {
      clearTimeout(state.sseTimer);
      state.sseTimer = null;
    }
    if (!state.legacyVisibilityBound) {
      state.legacyVisibilityBound = true;
      document.addEventListener('visibilitychange', () => {
        if (document.visibilityState === 'visible' && state.status?.configured) {
          loadPendingDeletes().catch(() => {});
        }
      });
    }
    state.deletePollTimer = setInterval(() => {
      if (document.visibilityState === 'visible' && state.status?.configured) {
        loadPendingDeletes().catch(() => {});
      }
    }, 6000);
    return;
  }
  if (state.sse) {
    state.sse.close();
    state.sse = null;
  }
  if (!state.status?.configured) return;
  const es = new EventSource('/api/v1/events');
  const refreshDeletes = () => {
    loadPendingDeletes().catch(() => {});
  };
  es.addEventListener('delete_intents.changed', refreshDeletes);
  es.addEventListener('mobile.ack', refreshDeletes);
  es.onerror = () => {
    if (state.sse) {
      state.sse.close();
      state.sse = null;
    }
    if (state.sseTimer) clearTimeout(state.sseTimer);
    state.sseTimer = setTimeout(connectSSE, 5000);
  };
  state.sse = es;
}

function currentLightboxList() {
  return state.lightboxMode === 'deletes' ? state.pendingDeletes : state.assets;
}

function currentLightboxItem() {
  const list = currentLightboxList();
  return Array.isArray(list) ? list[state.lightboxIndex] || null : null;
}

function lightboxItemLocalId(item, mode) {
  if (!item) return '';
  return mode === 'deletes' ? (item.asset_key || '') : (item.local_id || '');
}

function lightboxItemMediaType(item, mode, localId) {
  const mt = String(item?.media_type || '').toLowerCase();
  if (mt === 'video' || String(localId || '').startsWith('video:')) return 'video';
  return mt || 'image';
}

function lightboxItemTitle(item, mode) {
  return item?.filename || item?.asset_key || item?.local_id || (mode === 'deletes' ? '待删素材' : '预览');
}

function lightboxItemMeta(item, mode) {
  if (!item) return '';
  if (mode === 'deletes') {
    return `${item.rel_path || item.asset_key || item.local_id || ''}${item.reason ? ' · ' + item.reason : ''}`;
  }
  const kind = item.media_type === 'video' ? `视频 ${formatDuration(item.duration)}` : '照片';
  return `${albumLabel(item.album_name)} · ${kind} · ${item.width ?? 0}×${item.height ?? 0} · ${formatBytes(item.size)}`;
}

function lightboxStreamUrl(ep, localId) {
  return `${ep.base_url}/media?localId=${encodeURIComponent(localId)}&token=${encodeURIComponent(ep.token)}`;
}

function lightboxProxyMediaUrl(localId, mediaType = '') {
  const base = `/_mobile/local/media?id=${encodeURIComponent(localId)}`;
  return mediaType ? `${base}&type=${encodeURIComponent(mediaType)}` : base;
}

function lightboxAssetThumbUrl(assetId) {
  return `/api/v1/assets/${encodeURIComponent(assetId)}/thumb`;
}

function lightboxStageWidth() {
  const stage = $('lightboxStage');
  return stage && stage.clientWidth ? stage.clientWidth : 0;
}

function resetLightboxTrackInstant() {
  const track = $('lightboxTrack');
  if (!track) return;
  track.style.transition = 'none';
  const width = lightboxStageWidth();
  track.style.transform = width > 0
    ? `translate3d(${-width}px, 0, 0)`
    : 'translate3d(-100%, 0, 0)';
}

function lightboxItemPreviewSrc(item, mode) {
  if (!item) return '';
  const localId = lightboxItemLocalId(item, mode);
  const mediaType = lightboxItemMediaType(item, mode, localId);
  if (localId) return thumbUrl(localId, mediaType, 720);
  if (mode === 'deletes' && item.asset_id) return lightboxAssetThumbUrl(item.asset_id);
  return '';
}

function lightboxItemIsVideo(item, mode) {
  if (!item) return false;
  const localId = lightboxItemLocalId(item, mode);
  return lightboxItemMediaType(item, mode, localId) === 'video';
}

function renderLightboxSlideSlots() {
  const list = currentLightboxList();
  if (!Array.isArray(list)) return;
  const idx = state.lightboxIndex;
  const mode = state.lightboxMode;
  const prev = list[idx - 1] || null;
  const next = list[idx + 1] || null;
  const setSlot = (imgId, badgeId, item) => {
    const img = $(imgId);
    const badge = $(badgeId);
    if (!img) return;
    img.onerror = null;
    if (!item) {
      img.removeAttribute('src');
      img.style.visibility = 'hidden';
      if (badge) badge.classList.add('hidden');
      return;
    }
    img.style.visibility = 'visible';
    const src = lightboxItemPreviewSrc(item, mode);
    if (src) img.src = src;
    else img.removeAttribute('src');
    if (badge) badge.classList.toggle('hidden', !lightboxItemIsVideo(item, mode));
  };
  setSlot('lightboxPrevImg', 'lightboxPrevBadge', prev);
  setSlot('lightboxNextImg', 'lightboxNextBadge', next);
}

function setLightboxCenterPreview(item, mode) {
  stopLightboxVideo();
  resetLightboxZoom({ animate: false });
  const img = $('lightboxImg');
  if (img) {
    img.onerror = null;
    img.classList.remove('hidden');
    const src = lightboxItemPreviewSrc(item, mode);
    if (src) img.src = src;
    else img.removeAttribute('src');
    img.dataset.fallbackStep = '0';
    img.style.transition = 'none';
    img.style.transform = 'translate3d(0, 0, 0) scale(1)';
    img.style.visibility = 'visible';
  }
  const stage = $('lightboxStage');
  if (stage) stage.classList.toggle('is-image', !lightboxItemIsVideo(item, mode));
}

function getLightboxMediaEndpoint() {
  if (state.lightboxMediaEndpoint !== undefined) return Promise.resolve(state.lightboxMediaEndpoint);
  if (state.lightboxMediaEndpointPromise) return state.lightboxMediaEndpointPromise;
  state.lightboxMediaEndpointPromise = api('/_mobile/local/media-endpoint')
    .then((res) => {
      if (res?.ok && res.base_url && res.token) {
        state.lightboxMediaEndpoint = {
          base_url: String(res.base_url).replace(/\/+$/, ''),
          token: String(res.token),
        };
      } else {
        state.lightboxMediaEndpoint = null;
      }
      return state.lightboxMediaEndpoint;
    })
    .catch(() => {
      state.lightboxMediaEndpoint = null;
      return null;
    })
    .finally(() => {
      state.lightboxMediaEndpointPromise = null;
    });
  return state.lightboxMediaEndpointPromise;
}

function isLightboxImageActive() {
  const img = $('lightboxImg');
  const video = $('lightboxVideo');
  if (!img || !img.getAttribute('src')) return false;
  if (img.classList.contains('hidden')) return false;
  if (video && !video.classList.contains('hidden')) return false;
  return true;
}

function lightboxZoomMetrics() {
  const img = $('lightboxImg');
  const stage = $('lightboxStage');
  if (!img || !stage || img.classList.contains('hidden')) return null;
  const rect = stage.getBoundingClientRect();
  if (!rect.width || !rect.height) return null;
  const baseW = img.clientWidth || rect.width;
  const baseH = img.clientHeight || rect.height;
  return {
    img,
    stage,
    rect,
    baseW,
    baseH,
    cx: rect.left + rect.width / 2,
    cy: rect.top + rect.height / 2,
  };
}

function clampLightboxTranslation(scale, tx, ty, metrics) {
  const scaledW = metrics.baseW * scale;
  const scaledH = metrics.baseH * scale;
  const maxX = scaledW > metrics.rect.width ? (scaledW - metrics.rect.width) / 2 : 0;
  const maxY = scaledH > metrics.rect.height ? (scaledH - metrics.rect.height) / 2 : 0;
  return {
    tx: Math.max(-maxX, Math.min(maxX, tx)),
    ty: Math.max(-maxY, Math.min(maxY, ty)),
  };
}

function updateLightboxZoomPill() {
  const pill = $('lightboxZoomPill');
  if (!pill) return;
  const z = state.lightboxZoom || { scale: 1 };
  const active = z.scale > 1.02 && isLightboxImageActive();
  pill.classList.toggle('hidden', !active);
  if (active) {
    const label = z.scale >= 10 ? z.scale.toFixed(0) : z.scale.toFixed(1);
    pill.textContent = `${label.replace(/\.0$/, '')}x · 点击复原`;
  }
}

function applyLightboxZoomTransform(animate = false) {
  const metrics = lightboxZoomMetrics();
  const z = state.lightboxZoom || { scale: 1, tx: 0, ty: 0 };
  const img = $('lightboxImg');
  if (img) {
    img.style.transformOrigin = 'center center';
    img.style.transition = animate ? 'transform 0.2s cubic-bezier(.2,.8,.2,1)' : 'none';
    img.style.transform = `translate3d(${z.tx}px, ${z.ty}px, 0) scale(${z.scale})`;
    img.classList.toggle('is-zoomed', z.scale > 1.02);
  }
  if (metrics) {
    metrics.stage.classList.toggle('is-zoomed', z.scale > 1.02);
  }
  updateLightboxZoomPill();
}

function resetLightboxZoom(opts = {}) {
  state.lightboxZoom = { scale: 1, tx: 0, ty: 0 };
  const img = $('lightboxImg');
  if (img) {
    img.style.transition = opts.animate ? 'transform 0.2s cubic-bezier(.2,.8,.2,1)' : 'none';
    img.style.transform = 'translate3d(0, 0, 0) scale(1)';
    img.classList.remove('is-zoomed');
  }
  const stage = $('lightboxStage');
  if (stage) stage.classList.remove('is-zoomed');
  updateLightboxZoomPill();
}

function lightboxSmartZoomScale(metrics) {
  const img = metrics?.img;
  if (!img || !metrics) return 2.4;
  const nw = Number(img.naturalWidth || 0) || metrics.baseW;
  const nh = Number(img.naturalHeight || 0) || metrics.baseH;
  if (!nw || !nh || !metrics.baseW || !metrics.baseH) return 2.4;
  const ratio = nw / nh;
  let scale = 2.4;
  if (ratio <= 1 / 1.6) {
    // Long portrait screenshot: fill viewport width.
    scale = metrics.rect.width / metrics.baseW;
  } else if (ratio >= 1.8) {
    // Wide panorama: fill viewport height.
    scale = metrics.rect.height / metrics.baseH;
  }
  return Math.max(2.4, Math.min(4.5, scale));
}

function zoomLightboxTo(scale, focalClientX, focalClientY, animate = true) {
  const metrics = lightboxZoomMetrics();
  if (!metrics) return;
  const z = state.lightboxZoom || { scale: 1, tx: 0, ty: 0 };
  const targetScale = Math.max(1, Math.min(6, Number(scale) || 1));
  if (targetScale <= 1.02) {
    resetLightboxZoom({ animate });
    return;
  }
  const fx = focalClientX == null ? metrics.cx : focalClientX;
  const fy = focalClientY == null ? metrics.cy : focalClientY;
  const vx = fx - metrics.cx;
  const vy = fy - metrics.cy;
  const k = targetScale / (z.scale || 1);
  let tx = vx - k * (vx - z.tx);
  let ty = vy - k * (vy - z.ty);
  const clamped = clampLightboxTranslation(targetScale, tx, ty, metrics);
  state.lightboxZoom = { scale: targetScale, tx: clamped.tx, ty: clamped.ty };
  applyLightboxZoomTransform(animate);
}

function toggleLightboxDoubleTap(clientX, clientY) {
  const metrics = lightboxZoomMetrics();
  if (!metrics || !isLightboxImageActive()) return;
  if ((state.lightboxZoom?.scale || 1) > 1.02) {
    resetLightboxZoom({ animate: true });
    return;
  }
  zoomLightboxTo(lightboxSmartZoomScale(metrics), clientX, clientY, true);
}

function stopLightboxVideo() {
  const video = $('lightboxVideo');
  if (!video) return;
  video.onerror = null;
  video.classList.add('hidden');
  try { video.pause(); } catch { /* ignore */ }
  video.removeAttribute('src');
  video.removeAttribute('poster');
  try { video.load(); } catch { /* ignore */ }
}

function closeLightbox() {
  const modal = $('lightboxModal');
  if (!modal || modal.classList.contains('hidden')) return;
  state.lightboxLoadSeq++;
  state.lightboxAnimSeq++;
  state.lightboxAnimating = false;
  stopLightboxVideo();
  for (const id of ['lightboxImg', 'lightboxPrevImg', 'lightboxNextImg']) {
    const img = $(id);
    if (!img) continue;
    img.onerror = null;
    img.removeAttribute('src');
    img.style.visibility = id === 'lightboxImg' ? '' : 'hidden';
  }
  const prevBadge = $('lightboxPrevBadge');
  const nextBadge = $('lightboxNextBadge');
  if (prevBadge) prevBadge.classList.add('hidden');
  if (nextBadge) nextBadge.classList.add('hidden');
  modal.classList.add('hidden');
  state.lightboxOpen = false;
  state.lightboxMode = '';
  state.lightboxIndex = 0;
  state.lightboxCancelBusy = false;
  state.lightboxTouch = null;
  state.lightboxLastTap = null;
  resetLightboxZoom({ animate: false });
  const track = $('lightboxTrack');
  if (track) {
    track.style.transition = 'none';
    track.style.transform = 'translate3d(-100%, 0, 0)';
  }
  const stage = $('lightboxStage');
  if (stage) stage.classList.remove('is-image', 'is-zoomed');
}

function openGalleryLightbox(localId) {
  const idx = state.assets.findIndex((a) => a.local_id === localId);
  if (idx >= 0) openLightbox('gallery', idx);
}

function openDeleteLightbox(intentId) {
  const idx = state.pendingDeletes.findIndex((it) => it.id === intentId);
  if (idx >= 0) openLightbox('deletes', idx);
}

function openLightbox(mode, index) {
  const list = mode === 'deletes' ? state.pendingDeletes : state.assets;
  if (!Array.isArray(list) || list.length === 0) return;
  const modal = $('lightboxModal');
  if (!modal) return;
  state.lightboxMode = mode === 'deletes' ? 'deletes' : 'gallery';
  state.lightboxOpen = true;
  state.lightboxIndex = Math.max(0, Math.min(Number(index) || 0, list.length - 1));
  state.lightboxCancelBusy = false;
  state.lightboxTouch = null;
  state.lightboxLastTap = null;
  state.lightboxAnimating = false;
  state.lightboxAnimSeq++;
  resetLightboxZoom({ animate: false });
  resetLightboxTrackInstant();
  modal.classList.remove('hidden');
  renderLightboxCurrent();
}

function renderLightboxChrome() {
  if (!state.lightboxOpen) return;
  const list = currentLightboxList();
  const item = currentLightboxItem();
  if (!item || !Array.isArray(list) || list.length === 0) {
    closeLightbox();
    return;
  }
  state.lightboxIndex = Math.max(0, Math.min(state.lightboxIndex, list.length - 1));
  const counter = $('lightboxCounter');
  if (counter) counter.textContent = `${state.lightboxIndex + 1} / ${list.length}`;
  const title = $('lightboxTitle');
  if (title) title.textContent = lightboxItemTitle(item, state.lightboxMode);
  const meta = $('lightboxMeta');
  if (meta) meta.textContent = lightboxItemMeta(item, state.lightboxMode);
  const cancelBtn = $('lightboxCancelDeleteBtn');
  if (cancelBtn) {
    cancelBtn.classList.toggle('hidden', state.lightboxMode !== 'deletes');
    cancelBtn.disabled = state.lightboxCancelBusy;
    cancelBtn.textContent = state.lightboxCancelBusy ? '取消中…' : '取消待删';
  }
  const prevBtn = $('lightboxPrevBtn');
  if (prevBtn) prevBtn.disabled = state.lightboxIndex <= 0;
  const nextBtn = $('lightboxNextBtn');
  if (nextBtn) {
    const canLoadMore = state.lightboxMode === 'gallery' && state.hasMore;
    nextBtn.disabled = state.lightboxIndex >= list.length - 1 && !canLoadMore;
  }
}

async function setupLightboxImage({ item, seq, mode, localId, mediaType }) {
  stopLightboxVideo();
  const img = $('lightboxImg');
  if (!img) return;
  const stage = $('lightboxStage');
  if (stage) stage.classList.add('is-image');
  resetLightboxZoom({ animate: false });
  img.classList.remove('hidden');
  img.onerror = null;
  const placeholder = thumbUrl(localId, mediaType, 720);
  const fallback720 = thumbUrl(localId, mediaType, 720);
  img.src = placeholder;
  let candidates = [];
  if (isAndroidWebView) {
    candidates = [
      lightboxProxyMediaUrl(localId, mediaType),
      fallback720,
    ];
    if (mode === 'deletes' && item.asset_id) candidates.push(lightboxAssetThumbUrl(item.asset_id));
  } else {
    const ep = await getLightboxMediaEndpoint();
    if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
    candidates = [
      ...(ep?.base_url && ep?.token ? [lightboxStreamUrl(ep, localId)] : []),
      lightboxProxyMediaUrl(localId, mediaType),
      fallback720,
    ];
    if (mode === 'deletes' && item.asset_id) candidates.push(lightboxAssetThumbUrl(item.asset_id));
  }
  if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
  let idx = 0;
  const tryNext = () => {
    if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
    if (idx >= candidates.length) return;
    const next = candidates[idx++];
    img.dataset.fallbackStep = String(idx);
    img.src = next;
  };
  img.onerror = tryNext;
  tryNext();
}

async function setupLightboxVideo({ item, seq, mode, localId, mediaType }) {
  stopLightboxVideo();
  const stage = $('lightboxStage');
  if (stage) stage.classList.remove('is-image');
  resetLightboxZoom({ animate: false });
  state.lightboxLastTap = null;
  state.lightboxTouch = null;
  const img = $('lightboxImg');
  if (img) {
    img.onerror = null;
    img.classList.add('hidden');
    img.removeAttribute('src');
  }
  const video = $('lightboxVideo');
  if (!video) return;
  video.classList.remove('hidden');
  const poster = thumbUrl(localId, mediaType || 'video', 256);
  video.setAttribute('poster', poster);
  video.onerror = null;
  const fallbackToImage = () => {
    if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
    setupLightboxImage({ item, seq, mode, localId, mediaType }).catch(() => {});
  };
  if (isAndroidWebView) {
    let stage = 0;
    const tryAndroid = () => {
      if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
      if (stage === 0) {
        stage = 1;
        video.onerror = tryAndroid;
        video.src = lightboxProxyMediaUrl(localId, 'video');
        video.load();
        return;
      }
      if (stage === 1) {
        stage = 2;
        getLightboxMediaEndpoint().then((ep) => {
          if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
          if (ep?.base_url && ep?.token) {
            video.onerror = tryAndroid;
            video.src = lightboxStreamUrl(ep, localId);
            video.load();
            return;
          }
          fallbackToImage();
        }).catch(() => { fallbackToImage(); });
        return;
      }
      fallbackToImage();
    };
    tryAndroid();
    return;
  }
  const ep = await getLightboxMediaEndpoint();
  if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
  const candidates = [
    ...(ep?.base_url && ep?.token ? [lightboxStreamUrl(ep, localId)] : []),
    lightboxProxyMediaUrl(localId, 'video'),
  ];
  let idx = 0;
  const tryNext = () => {
    if (seq !== state.lightboxLoadSeq || !state.lightboxOpen) return;
    if (idx >= candidates.length) {
      fallbackToImage();
      return;
    }
    const next = candidates[idx++];
    video.onerror = tryNext;
    video.src = next;
    video.load();
  };
  tryNext();
}

function showLightboxIndex(index, opts = {}) {
  if (!state.lightboxOpen) return;
  const list = currentLightboxList();
  if (!Array.isArray(list) || list.length === 0) {
    closeLightbox();
    return;
  }
  const idx = Math.max(0, Math.min(Number(index) || 0, list.length - 1));
  const mode = state.lightboxMode;
  const item = list[idx];
  if (!item) {
    closeLightbox();
    return;
  }
  state.lightboxIndex = idx;
  state.lightboxTouch = null;
  state.lightboxLastTap = null;
  setLightboxCenterPreview(item, mode);
  resetLightboxTrackInstant();
  renderLightboxSlideSlots();
  renderLightboxChrome();
  if (opts.upgrade !== false) {
    const seq = ++state.lightboxLoadSeq;
    const localId = lightboxItemLocalId(item, mode);
    const mediaType = lightboxItemMediaType(item, mode, localId);
    if (mediaType === 'video') {
      setupLightboxVideo({ item, seq, mode, localId, mediaType }).catch(() => {});
    } else {
      setupLightboxImage({ item, seq, mode, localId, mediaType }).catch(() => {});
    }
  }
  if (mode === 'gallery') maybePreloadGalleryForLightbox();
}

function renderLightboxCurrent() {
  if (!state.lightboxOpen) return;
  const list = currentLightboxList();
  if (!Array.isArray(list) || list.length === 0) {
    closeLightbox();
    return;
  }
  const idx = Math.max(0, Math.min(state.lightboxIndex, list.length - 1));
  showLightboxIndex(idx, { upgrade: true });
}

function waitLightboxTrackTransition(track, timeoutMs = 360) {
  return new Promise((resolve) => {
    let finished = false;
    let timer = null;
    const finish = () => {
      if (finished) return;
      finished = true;
      track.removeEventListener('transitionend', onEnd);
      if (timer) clearTimeout(timer);
      if (state.lightboxAnimTimer === timer) state.lightboxAnimTimer = null;
      resolve();
    };
    const onEnd = (ev) => {
      if (ev.target === track && ev.propertyName === 'transform') finish();
    };
    track.addEventListener('transitionend', onEnd);
    timer = setTimeout(finish, timeoutMs);
    state.lightboxAnimTimer = timer;
  });
}

async function performLightboxTrackSlide(direction, fromOffsetPx, onFinish) {
  if (!state.lightboxOpen) return false;
  const stage = $('lightboxStage');
  const track = $('lightboxTrack');
  if (!stage || !track) return false;
  if (state.lightboxAnimating) return false;
  const seq = ++state.lightboxAnimSeq;
  state.lightboxAnimating = true;
  resetLightboxZoom({ animate: false });
  const width = lightboxStageWidth() || window.innerWidth || 1;
  const base = -width;
  const start = base + (Number(fromOffsetPx) || 0);
  track.style.transition = 'none';
  track.style.transform = `translate3d(${start}px, 0, 0)`;
  void track.offsetWidth;
  const wait = waitLightboxTrackTransition(track, 360);
  track.style.transition = 'transform 240ms cubic-bezier(.22, 1, .36, 1)';
  const target = direction > 0 ? -2 * width : 0;
  track.style.transform = `translate3d(${target}px, 0, 0)`;
  await wait;
  track.style.transition = 'none';
  if (seq !== state.lightboxAnimSeq || !state.lightboxOpen) {
    return false;
  }
  state.lightboxAnimating = false;
  if (typeof onFinish === 'function') onFinish();
  return true;
}

async function bounceLightboxTrack() {
  if (!state.lightboxOpen || state.lightboxAnimating) return;
  const track = $('lightboxTrack');
  if (!track) return;
  const seq = ++state.lightboxAnimSeq;
  state.lightboxAnimating = true;
  const width = lightboxStageWidth() || window.innerWidth || 1;
  const base = -width;
  const wait = waitLightboxTrackTransition(track, 320);
  track.style.transition = 'transform 240ms cubic-bezier(.22, 1, .36, 1)';
  track.style.transform = `translate3d(${base}px, 0, 0)`;
  await wait;
  track.style.transition = 'none';
  if (seq !== state.lightboxAnimSeq || !state.lightboxOpen) return;
  state.lightboxAnimating = false;
}

async function animateLightboxSlide(delta, fromOffsetPx = 0) {
  if (!state.lightboxOpen || state.lightboxCancelBusy || state.lightboxAnimating) return false;
  const dir = Number(delta) > 0 ? 1 : (Number(delta) < 0 ? -1 : 0);
  if (!dir) return false;
  let list = currentLightboxList();
  if (!Array.isArray(list) || list.length === 0) return false;
  const next = state.lightboxIndex + dir;
  if (next < 0) return false;
  if (next >= list.length) {
    if (state.lightboxMode === 'gallery' && state.hasMore) {
      await loadLocalAssets(false).catch(() => {});
      if (!state.lightboxOpen || state.lightboxMode !== 'gallery') return false;
      list = currentLightboxList();
      if (next >= list.length) return false;
      renderLightboxSlideSlots();
    } else {
      return false;
    }
  }
  renderLightboxSlideSlots();
  return performLightboxTrackSlide(dir, fromOffsetPx, () => {
    showLightboxIndex(state.lightboxIndex + dir);
  });
}

function maybePreloadGalleryForLightbox() {
  if (!state.lightboxOpen || state.lightboxMode !== 'gallery') return;
  if (!state.hasMore || state.loadingMore) return;
  if (state.lightboxIndex >= state.assets.length - 5) {
    loadLocalAssets(false)
      .then(() => {
        if (state.lightboxOpen && state.lightboxMode === 'gallery') {
          renderLightboxSlideSlots();
          renderLightboxChrome();
        }
      })
      .catch(() => {});
  }
}

async function navigateLightbox(delta) {
  if (!state.lightboxOpen || state.lightboxCancelBusy || state.lightboxAnimating) return;
  await animateLightboxSlide(delta, 0);
}

async function cancelLightboxDelete() {
  if (!state.lightboxOpen || state.lightboxMode !== 'deletes' || state.lightboxCancelBusy || state.lightboxAnimating) return;
  const item = currentLightboxItem();
  if (!item || !item.id) return;
  const curIdx = state.lightboxIndex;
  state.lightboxCancelBusy = true;
  renderLightboxChrome();
  try {
    await api('/_mobile/deletes/cancel', {
      method: 'POST',
      body: { intent_id: item.id },
    });
    const oldList = state.pendingDeletes;
    const newList = oldList.filter((it) => it.id !== item.id);
    const applyNewList = () => {
      state.pendingDeletes = newList;
      state.pendingDeleteKeys = new Set(newList.map((it) => it.asset_key));
      if (state.status) state.status.pending_deletes_count = newList.length;
      updateDeleteBadge(newList.length);
      renderDeletes();
      syncGalleryPendingBadges();
      state.lightboxCancelBusy = false;
    };
    if (newList.length === 0) {
      applyNewList();
      closeLightbox();
      toast('已取消待删，素材已重置为未评估', 'success');
      toast('待删列表已清空', 'info');
      return;
    }
    let dir;
    let targetNewIdx;
    if (curIdx + 1 < oldList.length) {
      dir = 1;
      targetNewIdx = curIdx;
    } else {
      dir = -1;
      targetNewIdx = newList.length - 1;
    }
    // Old prev/next side slots are still rendered before the list mutation.
    const moved = await performLightboxTrackSlide(dir, 0, () => {
      applyNewList();
      showLightboxIndex(targetNewIdx);
    });
    if (!moved) {
      applyNewList();
      if (state.lightboxOpen) showLightboxIndex(Math.min(curIdx, newList.length - 1));
    }
    toast('已取消待删，素材已重置为未评估', 'success');
  } catch (err) {
    state.lightboxCancelBusy = false;
    if (state.lightboxOpen) renderLightboxChrome();
    toast(`取消待删失败：${err?.message || err}`, 'error');
  }
}

function bindLightboxGestures() {
  const stage = $('lightboxStage');
  if (!stage) return;
  const isVideoVisible = () => {
    const video = $('lightboxVideo');
    return Boolean(video && !video.classList.contains('hidden'));
  };
  const isVideoControlTouch = (t) => {
    const video = $('lightboxVideo');
    if (!video || video.classList.contains('hidden')) return false;
    const rect = video.getBoundingClientRect();
    return t.clientY >= rect.bottom - 64 && t.clientY <= rect.bottom &&
      t.clientX >= rect.left && t.clientX <= rect.right;
  };
  const distance = (a, b) => {
    const dx = a.clientX - b.clientX;
    const dy = a.clientY - b.clientY;
    return Math.hypot(dx, dy) || 1;
  };
  const midpoint = (a, b) => ({
    x: (a.clientX + b.clientX) / 2,
    y: (a.clientY + b.clientY) / 2,
  });
  const hasNeighborInDirection = (dir) => {
    const list = currentLightboxList();
    if (!Array.isArray(list) || !list.length) return false;
    return dir > 0 ? state.lightboxIndex < list.length - 1 : state.lightboxIndex > 0;
  };
  const beginPinch = (touches) => {
    const a = touches[0];
    const b = touches[1];
    if (!a || !b) return;
    const mid = midpoint(a, b);
    const z = state.lightboxZoom || { scale: 1, tx: 0, ty: 0 };
    state.lightboxLastTap = null;
    state.lightboxTouch = {
      mode: 'pinch',
      startDistance: distance(a, b),
      startMidX: mid.x,
      startMidY: mid.y,
      startScale: z.scale,
      startTx: z.tx,
      startTy: z.ty,
    };
    resetLightboxTrackInstant();
  };

  stage.addEventListener('touchstart', (e) => {
    if (!state.lightboxOpen || state.lightboxAnimating) return;
    if (isVideoVisible()) {
      if (e.touches.length !== 1) return;
      const t = e.touches[0];
      if (isVideoControlTouch(t)) return;
      state.lightboxTouch = {
        mode: 'pending',
        startX: t.clientX,
        startY: t.clientY,
        startTime: Date.now(),
        dx: 0,
        dy: 0,
        appliedDx: 0,
        moved: false,
      };
      return;
    }
    if (!isLightboxImageActive()) return;
    if (e.touches.length >= 2) {
      if (e.cancelable) e.preventDefault();
      beginPinch(e.touches);
      return;
    }
    if (e.touches.length !== 1) return;
    const t = e.touches[0];
    const z = state.lightboxZoom || { scale: 1, tx: 0, ty: 0 };
    state.lightboxTouch = {
      mode: 'pending',
      startX: t.clientX,
      startY: t.clientY,
      startTime: Date.now(),
      dx: 0,
      dy: 0,
      appliedDx: 0,
      moved: false,
      startScale: z.scale,
      startTx: z.tx,
      startTy: z.ty,
    };
    const track = $('lightboxTrack');
    if (track) track.style.transition = 'none';
  }, { passive: false });

  stage.addEventListener('touchmove', (e) => {
    if (!state.lightboxOpen || state.lightboxAnimating) return;
    let gesture = state.lightboxTouch;
    if (!gesture) return;
    const videoVisible = isVideoVisible();
    if (!videoVisible) {
      if (e.touches.length >= 2) {
        if (!gesture || gesture.mode !== 'pinch') {
          beginPinch(e.touches);
          gesture = state.lightboxTouch;
        }
        if (!gesture) return;
        if (e.touches.length < 2) return;
        const a = e.touches[0];
        const b = e.touches[1];
        const metrics = lightboxZoomMetrics();
        if (!metrics) return;
        const dist = distance(a, b);
        const mid = midpoint(a, b);
        const ratio = dist / (gesture.startDistance || 1);
        const liveScale = Math.max(0.85, Math.min(6.8, gesture.startScale * ratio));
        const f0x = gesture.startMidX - metrics.cx;
        const f0y = gesture.startMidY - metrics.cy;
        const f1x = mid.x - metrics.cx;
        const f1y = mid.y - metrics.cy;
        const k = liveScale / (gesture.startScale || 1);
        const tx = f1x - k * (f0x - gesture.startTx);
        const ty = f1y - k * (f0y - gesture.startTy);
        const clamped = clampLightboxTranslation(liveScale, tx, ty, metrics);
        state.lightboxZoom = { scale: liveScale, tx: clamped.tx, ty: clamped.ty };
        applyLightboxZoomTransform(false);
        if (e.cancelable) e.preventDefault();
        return;
      }
      if (gesture.mode === 'pinch') return;
    } else if (e.touches.length !== 1) {
      gesture.mode = 'cancel';
      return;
    }
    if (e.touches.length !== 1) return;
    const t = e.touches[0];
    const dx = t.clientX - gesture.startX;
    const dy = t.clientY - gesture.startY;
    if (gesture.mode === 'pending') {
      if (Math.hypot(dx, dy) < 8) return;
      const imageActive = !videoVisible && isLightboxImageActive();
      if (imageActive && (state.lightboxZoom.scale || 1) > 1.02) {
        gesture.mode = 'pan';
        gesture.moved = true;
      } else if (Math.abs(dy) > Math.abs(dx)) {
        gesture.mode = 'cancel';
        gesture.moved = true;
        return;
      } else {
        gesture.mode = 'swipe';
        gesture.moved = true;
      }
    }
    if (gesture.mode === 'pan') {
      const metrics = lightboxZoomMetrics();
      if (!metrics) return;
      const z = state.lightboxZoom;
      const clamped = clampLightboxTranslation(z.scale, gesture.startTx + dx, gesture.startTy + dy, metrics);
      z.tx = clamped.tx;
      z.ty = clamped.ty;
      applyLightboxZoomTransform(false);
      if (e.cancelable) e.preventDefault();
      return;
    }
    if (gesture.mode === 'swipe') {
      const dir = dx < 0 ? 1 : -1;
      let appliedDx = dx;
      if (Math.abs(dx) > 0 && !hasNeighborInDirection(dir)) {
        appliedDx = dx * 0.28;
      }
      gesture.dx = dx;
      gesture.appliedDx = appliedDx;
      gesture.lastX = t.clientX;
      gesture.lastT = Date.now();
      const width = lightboxStageWidth() || window.innerWidth || 1;
      const track = $('lightboxTrack');
      if (track) {
        track.style.transition = 'none';
        track.style.transform = `translate3d(${-width + appliedDx}px, 0, 0)`;
      }
      if (e.cancelable) e.preventDefault();
    }
  }, { passive: false });

  const finishTouch = (e) => {
    if (!state.lightboxOpen) return;
    const gesture = state.lightboxTouch;
    if (!gesture) return;
    const cancelled = e.type === 'touchcancel';
    if (gesture.mode === 'pinch') {
      if (e.touches && e.touches.length >= 2) return;
      const z = state.lightboxZoom || { scale: 1, tx: 0, ty: 0 };
      state.lightboxTouch = null;
      state.lightboxLastTap = null;
      if (z.scale < 1.05) {
        resetLightboxZoom({ animate: true });
        return;
      }
      if (z.scale > 6) {
        zoomLightboxTo(6, null, null, true);
        return;
      }
      const metrics = lightboxZoomMetrics();
      if (metrics) {
        const clamped = clampLightboxTranslation(z.scale, z.tx, z.ty, metrics);
        state.lightboxZoom = { scale: z.scale, tx: clamped.tx, ty: clamped.ty };
      }
      applyLightboxZoomTransform(true);
      return;
    }
    if (gesture.mode === 'pan') {
      state.lightboxTouch = null;
      state.lightboxLastTap = null;
      applyLightboxZoomTransform(true);
      return;
    }
    if (gesture.mode === 'swipe') {
      const touch = e.changedTouches && e.changedTouches[0];
      const rawDx = touch ? touch.clientX - gesture.startX : gesture.dx;
      const appliedDx = gesture.appliedDx || 0;
      state.lightboxTouch = null;
      state.lightboxLastTap = null;
      if (cancelled) {
        bounceLightboxTrack();
        return;
      }
      const elapsed = Math.max(1, Date.now() - gesture.startTime);
      const velocity = Math.abs(rawDx) / elapsed;
      const width = lightboxStageWidth() || window.innerWidth || 1;
      const wantSlide = Math.abs(rawDx) >= width * 0.22 ||
        (Math.abs(rawDx) >= 16 && velocity >= 0.45);
      const dir = rawDx < 0 ? 1 : -1;
      if (wantSlide) {
        animateLightboxSlide(dir, appliedDx)
          .then((moved) => {
            if (!moved && state.lightboxOpen) bounceLightboxTrack();
          })
          .catch(() => {
            if (state.lightboxOpen) bounceLightboxTrack();
          });
      } else {
        bounceLightboxTrack();
      }
      return;
    }
    // Single tap: detect double tap within 300ms and nearby position.
    const touch = e.changedTouches && e.changedTouches[0];
    state.lightboxTouch = null;
    if (cancelled || gesture.mode === 'cancel' || gesture.moved) return;
    if (!touch || !isLightboxImageActive()) return;
    const now = Date.now();
    const last = state.lightboxLastTap;
    if (last && now - last.time <= 300 &&
      Math.abs(touch.clientX - last.x) <= 40 && Math.abs(touch.clientY - last.y) <= 40) {
      state.lightboxLastTap = null;
      if (e.cancelable) e.preventDefault();
      toggleLightboxDoubleTap(touch.clientX, touch.clientY);
    } else {
      state.lightboxLastTap = { time: now, x: touch.clientX, y: touch.clientY };
    }
  };
  stage.addEventListener('touchend', finishTouch, { passive: false });
  stage.addEventListener('touchcancel', finishTouch, { passive: false });
}

// --- QR Pairing (live camera + image picker fallback) ---

async function applyPairingInfo(info) {
  stopQrScanner();
  $('cfgHubUrl').value = info.hub_url || '';
  if (info.auth_token) $('cfgAuthToken').value = info.auth_token;
  switchTab('connect');
  await saveAndTestConnection({
    hub_url: info.hub_url,
    auth_token: info.auth_token || '',
  });
}

// Send QR images as plain JSON strings instead of Blob/File bodies. The iOS
// WKURLSchemeHandler host cannot serialize Blob/File request bodies into
// NSURLRequest.httpBody, while JSON string bodies arrive reliably.
async function decodeImageDataURLViaBridge(dataUrl, mimeType) {
  return api('/_mobile/qr/decode', {
    method: 'POST',
    body: {
      image_base64: dataUrl,
      mime_type: mimeType || 'image/jpeg',
    },
  });
}

function readFileAsDataURL(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => resolve(String(reader.result || ''));
    reader.onerror = () => reject(new Error('读取图片失败'));
    reader.readAsDataURL(file);
  });
}

async function scanQrFrame() {
  if (state.qrDecoding || !state.qrStream) return;
  const video = $('qrVideo');
  if (!video || video.readyState < 2 || !video.videoWidth || !video.videoHeight) return;

  state.qrDecoding = true;
  try {
    const scale = Math.min(1, 640 / video.videoWidth);
    const w = Math.max(160, Math.round(video.videoWidth * scale));
    const h = Math.max(160, Math.round(video.videoHeight * scale));
    const canvas = document.createElement('canvas');
    canvas.width = w;
    canvas.height = h;
    const ctx = canvas.getContext('2d');
    ctx.drawImage(video, 0, 0, w, h);

    // Decode directly via the in-process pure-Go ZXing decoder instead of
    // Chromium's GMS-dependent BarcodeDetector (which logs native errors and
    // silently resolves [] on devices without Play Services vision modules).
    const dataUrl = canvas.toDataURL('image/jpeg', 0.76);
    if (!state.qrStream) return;
    const res = await decodeImageDataURLViaBridge(dataUrl, 'image/jpeg');
    if (!state.qrStream) return;
    if (res?.found && res.hub_url) {
      await applyPairingInfo(res);
    }
  } catch (err) {
    if (err.status === 400) {
      $('qrStatusText').textContent = `二维码无效：${err.message}`;
    }
  } finally {
    state.qrDecoding = false;
  }
}

async function openQrScanner() {
  $('qrModal').classList.remove('hidden');
  $('qrStatusText').textContent = '正在请求相机权限…';
  if (!navigator.mediaDevices?.getUserMedia) {
    $('qrStatusText').textContent = '当前环境不支持实时相机，请点击下方拍照/选图识别';
    return;
  }
  try {
    const stream = await navigator.mediaDevices.getUserMedia({
      video: { facingMode: { ideal: 'environment' } },
      audio: false,
    });
    if ($('qrModal').classList.contains('hidden')) {
      stream.getTracks().forEach((t) => t.stop());
      return;
    }
    state.qrStream = stream;
    const video = $('qrVideo');
    video.srcObject = stream;
    await video.play().catch(() => {});
    $('qrStatusText').textContent = '请对准 Web 控制台上的「手机配对」二维码';
    state.qrTimer = setInterval(() => {
      scanQrFrame().catch(() => {});
    }, 320);
  } catch (err) {
    $('qrStatusText').textContent = `无法启动实时相机（${err.message || err}），请点下方拍照/选图识别`;
  }
}

function stopQrScanner() {
  if (state.qrTimer) {
    clearInterval(state.qrTimer);
    state.qrTimer = null;
  }
  if (state.qrStream) {
    state.qrStream.getTracks().forEach((t) => t.stop());
    state.qrStream = null;
  }
  const video = $('qrVideo');
  if (video) video.srcObject = null;
  $('qrModal').classList.add('hidden');
}

async function handlePickedQrFile(file) {
  if (!file) return;
  $('qrStatusText').textContent = '正在识别图片中的二维码…';
  let url = null;
  let img = null;
  try {
    let res;
    const directType = file.type === 'image/png' || file.type === 'image/jpeg';
    if (directType && file.size <= 2 * 1024 * 1024) {
      // Send original PNG/JPEG as a JSON data URL so QR modules stay crisp and
      // the iOS custom-scheme WebView receives a regular string body.
      const dataUrl = await readFileAsDataURL(file);
      res = await decodeImageDataURLViaBridge(dataUrl, file.type || 'image/jpeg');
    } else {
      url = URL.createObjectURL(file);
      img = await new Promise((resolve, reject) => {
        const i = new Image();
        i.onload = () => resolve(i);
        i.onerror = () => reject(new Error('无法读取图片'));
        i.src = url;
      });
      const maxDim = 1200;
      const scale = Math.min(1, maxDim / Math.max(img.width, img.height));
      const canvas = document.createElement('canvas');
      canvas.width = Math.max(120, Math.round(img.width * scale));
      canvas.height = Math.max(120, Math.round(img.height * scale));
      canvas.getContext('2d').drawImage(img, 0, 0, canvas.width, canvas.height);
      const isSmallImage = Math.max(img.width, img.height) <= maxDim;
      const mime = isSmallImage ? 'image/png' : 'image/jpeg';
      const dataUrl = isSmallImage
        ? canvas.toDataURL(mime)
        : canvas.toDataURL(mime, 0.92);
      res = await decodeImageDataURLViaBridge(dataUrl, mime);
    }
    if (!res?.found || !res.hub_url) {
      $('qrStatusText').textContent = '未在图片中识别到配对二维码，请换一张清晰的截图';
      return;
    }
    await applyPairingInfo(res);
  } catch (err) {
    $('qrStatusText').textContent = `识别失败：${err.message}`;
  } finally {
    if (img) img.src = '';
    if (url) URL.revokeObjectURL(url);
  }
}

function bindEvents() {
  document.querySelectorAll('.nav-btn').forEach((btn) => {
    btn.addEventListener('click', () => switchTab(btn.dataset.tab));
  });
  $('connPill').addEventListener('click', () => switchTab('connect'));

  $('cfgKeepAliveEnabled')?.addEventListener('change', (e) => {
    saveKeepAlivePatch({ keep_alive_enabled: Boolean(e.target.checked) }, e.target.checked ? '已开启后台保持连接' : '已关闭后台保持连接');
  });
  $('cfgKeepAwakeEnabled')?.addEventListener('change', (e) => {
    saveKeepAlivePatch({ keep_awake_enabled: Boolean(e.target.checked) }, e.target.checked ? '已开启前台屏幕常亮' : '已关闭前台屏幕常亮');
  });
  $('cfgKeepAliveIdleMinutes')?.addEventListener('change', (e) => {
    const minutes = Number(e.target.value);
    saveKeepAlivePatch({ keep_alive_idle_minutes: Number.isFinite(minutes) ? minutes : 30 }, minutes > 0 ? `已设置 ${minutes} 分钟空闲后自动暂停保活` : '已设置不自动关闭保活');
  });
  $('batteryOptBtn')?.addEventListener('click', async () => {
    try {
      const res = await api('/_mobile/keepalive/battery-opt', { method: 'POST' });
      if (res?.supported) toast('已请求关闭电池优化，请按系统提示允许', 'success');
      else toast('当前平台无需设置电池优化白名单', 'info');
      refreshStatus(false).catch(() => {});
    } catch (err) {
      toast(`请求电池优化白名单失败：${err.message}`, 'error');
    }
  });
  $('blackoutModeBtn')?.addEventListener('click', openBlackoutMode);
  $('blackoutExitBtn')?.addEventListener('click', (e) => {
    e.stopPropagation();
    closeBlackoutMode();
  });
  $('blackoutOverlay')?.addEventListener('click', (e) => {
    if (e.target.closest('#blackoutExitBtn')) return;
    const now = Date.now();
    if (now - state.blackoutLastTap < 350) {
      state.blackoutLastTap = 0;
      closeBlackoutMode();
    } else {
      state.blackoutLastTap = now;
    }
  });

  $('networkOpenSettingsBtn')?.addEventListener('click', async () => {
    try {
      await api('/_mobile/network/open-settings', { method: 'POST' });
    } catch (err) {
      toast(`打开系统设置失败：${err.message}`, 'error');
    }
  });
  $('networkRecheckBtn')?.addEventListener('click', () => {
    checkNetworkPermission(true).catch(() => {});
  });

  $('grantPermBtn').addEventListener('click', async () => {
    try {
      await api('/_mobile/permission', { method: 'POST' });
      await loadLocalAlbums();
      await loadLocalAssets(true);
    } catch (err) {
      toast(err.message, 'error');
    }
  });
  $('recheckPermBtn').addEventListener('click', async () => {
    await api('/_mobile/permission', { method: 'POST' }).catch(() => {});
    await loadLocalAlbums();
    await loadLocalAssets(true);
  });

  $('syncStartBtn').addEventListener('click', async () => {
    try {
      await api('/_mobile/sync/start', { method: 'POST', body: {} });
      await refreshStatus(false);
    } catch (err) {
      toast(err.message, 'error');
    }
  });
  $('syncCancelBtn').addEventListener('click', async () => {
    await api('/_mobile/sync/cancel', { method: 'POST' }).catch(() => {});
    await refreshStatus(false);
  });

  initGalleryStreamObserver();
  document.querySelector('.tab-host')?.addEventListener('scroll', () => {
    maybeLoadMoreIfNear();
  }, { passive: true });
  $('galleryRetryBtn')?.addEventListener('click', () => {
    if (state.loadingMore) return;
    const reset = state.assets.length === 0;
    loadLocalAssets(reset).catch(() => {});
  });

  $('openAlbumsModalBtn').addEventListener('click', () => openAlbumsModal().catch((err) => toast(err.message, 'error')));
  $('cfgChooseAlbumsBtn').addEventListener('click', () => openAlbumsModal().catch((err) => toast(err.message, 'error')));
  $('albumsCloseBtn').addEventListener('click', () => $('albumsModal').classList.add('hidden'));
  $('albumsCancelBtn').addEventListener('click', () => $('albumsModal').classList.add('hidden'));
  $('albumsSelectAllBtn').addEventListener('click', () => {
    state.draftSelectedAlbums = new Set(state.albums.map((a) => a.name));
    renderAlbumsChecklist();
  });
  $('albumsClearBtn').addEventListener('click', () => {
    state.draftSelectedAlbums = new Set();
    renderAlbumsChecklist();
  });
  $('albumsSaveBtn').addEventListener('click', () => {
    saveSelectedAlbums().catch((err) => toast(err.message, 'error'));
  });

  $('refreshDeletesBtn').addEventListener('click', () => {
    loadPendingDeletes().then(() => toast('待删列表已更新', 'info')).catch((err) => toast(err.message, 'error'));
  });
  $('execDeleteBtn').addEventListener('click', () => executePendingDeletes());

  $('saveConnectBtn').addEventListener('click', () => saveAndTestConnection(null));
  $('scanQrBtn').addEventListener('click', () => openQrScanner());
  $('qrCloseBtn').addEventListener('click', () => stopQrScanner());
  $('qrFileInput').addEventListener('change', (e) => {
    const f = e.target.files?.[0];
    e.target.value = '';
    handlePickedQrFile(f);
  });

  $('pastePairBtn').addEventListener('click', async () => {
    try {
      if (navigator.clipboard?.readText) {
        const text = (await navigator.clipboard.readText()).trim();
        if (text) {
          const parsed = await api('/_mobile/pair/parse', { method: 'POST', body: { text } });
          await applyPairingInfo(parsed);
          return;
        }
      }
    } catch {
      // Clipboard API restricted; open manual paste box.
    }
    $('pastePairInput').value = '';
    $('pastePairModal').classList.remove('hidden');
    $('pastePairInput').focus();
  });
  $('pasteCloseBtn').addEventListener('click', () => $('pastePairModal').classList.add('hidden'));
  $('pasteCancelBtn').addEventListener('click', () => $('pastePairModal').classList.add('hidden'));
  $('pasteApplyBtn').addEventListener('click', async () => {
    const text = $('pastePairInput').value.trim();
    if (!text) return toast('请粘贴配对口令', 'warn');
    try {
      const parsed = await api('/_mobile/pair/parse', { method: 'POST', body: { text } });
      $('pastePairModal').classList.add('hidden');
      await applyPairingInfo(parsed);
    } catch (err) {
      toast(err.message, 'error');
    }
  });

  $('lightboxCloseBtn')?.addEventListener('click', closeLightbox);
  $('lightboxCancelDeleteBtn')?.addEventListener('click', () => cancelLightboxDelete());
  $('lightboxPrevBtn')?.addEventListener('click', () => navigateLightbox(-1).catch(() => {}));
  $('lightboxNextBtn')?.addEventListener('click', () => navigateLightbox(1).catch(() => {}));
  $('lightboxZoomPill')?.addEventListener('click', () => resetLightboxZoom({ animate: true }));
  bindLightboxGestures();
  document.addEventListener('keydown', (e) => {
    const modal = $('lightboxModal');
    if (!modal || modal.classList.contains('hidden')) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      closeLightbox();
    } else if (e.key === 'ArrowLeft') {
      e.preventDefault();
      navigateLightbox(-1).catch(() => {});
    } else if (e.key === 'ArrowRight') {
      e.preventDefault();
      navigateLightbox(1).catch(() => {});
    }
  });

  // Poll pending deletes periodically while user is viewing the deletes tab.
  setInterval(() => {
    if (state.tab === 'deletes' && state.status?.configured) {
      loadPendingDeletes().catch(() => {});
    }
  }, 15000);

  // App returned to foreground: notify Go bridge (double insurance with native
  // lifecycle hooks), refresh keep-alive status and pending deletes.
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) return;
    api('/_mobile/foreground', { method: 'POST' })
      .then((st) => {
        if (st && typeof st === 'object') {
          state.status = st;
          renderStatus();
        }
      })
      .catch(() => {});
    checkNetworkPermission(false, { silent: true, refreshStatus: false }).catch(() => {});
    refreshStatus(false).catch(() => {});
    if (state.status?.configured) {
      loadPendingDeletes().catch(() => {});
    }
  });
}

async function init() {
  bindEvents();
  await refreshStatus(true);
  // Boot-time permission check (probe=true) triggers China-iPhone wireless /
  // local-network permission prompts on first launch.
  await checkNetworkPermission(true, { silent: true, refreshStatus: false }).catch(() => {});
  await loadLocalAlbums(true);
  await loadLocalAssets(true);
  if (state.status?.configured) {
    connectSSE();
    await loadPendingDeletes().catch(() => {});
  }
}

init().catch((err) => {
  console.error('mobile ui init error', err);
  toast(`初始化失败：${err?.message || err}`, 'error');
});
