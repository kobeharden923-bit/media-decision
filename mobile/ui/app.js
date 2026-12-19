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
  qrStream: null,
  qrTimer: null,
  qrDecoding: false,
  nativeEventBound: false,
};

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
  document.querySelectorAll('.nav-btn').forEach((btn) => {
    btn.classList.toggle('active', btn.dataset.tab === tab);
  });
  if (tab === 'gallery') {
    $('headerTitle').textContent = '相册';
    $('headerSub').textContent = state.status?.configured ? `已配对 · ${state.status.device_name || '本机'}` : '本机照片与视频（未配对 Hub）';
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

function renderGalleryGrid() {
  const grid = $('galleryGrid');
  grid.replaceChildren();

  if (state.assets.length === 0) {
    $('galleryEmpty').classList.remove('hidden');
    $('galleryEmptyText').textContent = state.permission === 'denied'
      ? '请先授予相册权限后再浏览本机照片'
      : '当前相册暂无照片或视频';
    return;
  }
  $('galleryEmpty').classList.add('hidden');

  const frag = document.createDocumentFragment();
  for (const item of state.assets) {
    const tile = document.createElement('div');
    tile.className = 'media-tile';

    const img = document.createElement('img');
    img.loading = 'lazy';
    img.alt = item.filename || item.local_id;
    img.src = thumbUrl(item.local_id, item.media_type, 256);
    tile.appendChild(img);

    if (state.pendingDeleteKeys.has(item.local_id)) {
      const delBadge = document.createElement('span');
      delBadge.className = 'tile-badge tile-pending-del';
      delBadge.textContent = '待删';
      tile.appendChild(delBadge);
    } else if (item.synced) {
      const dot = document.createElement('span');
      dot.className = 'tile-badge tile-synced';
      dot.title = '已同步';
      tile.appendChild(dot);
    }

    if (item.media_type === 'video') {
      const vid = document.createElement('span');
      vid.className = 'tile-badge tile-video';
      vid.textContent = formatDuration(item.duration);
      tile.appendChild(vid);
    }

    tile.addEventListener('click', () => openLightbox({
      title: item.filename || item.local_id,
      src: thumbUrl(item.local_id, item.media_type, 720),
      meta: `${albumLabel(item.album_name)} · ${item.media_type === 'video' ? '视频 ' + formatDuration(item.duration) : '照片'} · ${item.width}×${item.height} · ${formatBytes(item.size)}`,
    }));
    frag.appendChild(tile);
  }
  grid.appendChild(frag);
}

async function loadLocalAssets(reset = true) {
  if (reset) {
    state.offset = 0;
    state.assets = [];
  }
  const p = new URLSearchParams({
    offset: String(state.offset),
    limit: '60',
  });
  if (state.activeAlbum === null) {
    p.set('all', '1');
  } else {
    p.set('all', '0');
    p.set('album', state.activeAlbum);
  }
  const resp = await api(`/_mobile/local/assets?${p.toString()}`);
  renderPermissionBanners(resp.permission);
  const items = Array.isArray(resp.items) ? resp.items : [];
  state.assets = reset ? items : state.assets.concat(items);
  state.offset = state.assets.length;
  state.hasMore = !!resp.has_more;
  $('galleryMoreWrap').classList.toggle('hidden', !state.hasMore);
  renderGalleryGrid();
}

async function loadPendingDeletes() {
  if (!state.status?.configured) {
    state.pendingDeletes = [];
    state.pendingDeleteKeys = new Set();
    renderDeletes();
    return;
  }
  const data = await api('/_mobile/deletes/pending');
  const intents = Array.isArray(data?.intents) ? data.intents : [];
  state.pendingDeletes = intents;
  state.pendingDeleteKeys = new Set(intents.map((it) => it.asset_key));
  updateDeleteBadge(intents.length);
  renderDeletes();
  renderGalleryGrid();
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

    const img = document.createElement('img');
    img.loading = 'lazy';
    img.alt = it.filename || it.asset_key;
    img.src = thumbUrl(it.asset_key, '', 256);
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

    tile.addEventListener('click', () => openLightbox({
      title: it.filename || it.asset_key,
      src: thumbUrl(it.asset_key, '', 720),
      fallbackSrc: it.asset_id ? `/api/v1/assets/${it.asset_id}/thumb` : '',
      meta: `${it.rel_path || it.asset_key}${it.reason ? ' · ' + it.reason : ''}`,
    }));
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

function openLightbox({ title, src, fallbackSrc = '', meta = '' }) {
  const img = $('lightboxImg');
  img.dataset.fallbackUsed = '';
  img.onerror = () => {
    if (fallbackSrc && !img.dataset.fallbackUsed) {
      img.dataset.fallbackUsed = '1';
      img.src = fallbackSrc;
    }
  };
  img.src = src;
  $('lightboxTitle').textContent = title || '预览';
  $('lightboxMeta').textContent = meta || '';
  $('lightboxModal').classList.remove('hidden');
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

async function decodeImageBlobViaBridge(blob) {
  return api('/_mobile/qr/decode', {
    method: 'POST',
    rawBody: blob,
    contentType: blob.type || 'image/jpeg',
  });
}

function canvasToBlob(canvas, mime, quality) {
  return new Promise((resolve, reject) => {
    canvas.toBlob((blob) => {
      if (blob) resolve(blob);
      else reject(new Error('编码图片失败'));
    }, mime, quality);
  });
}

function canvasToJpegBlob(canvas, quality = 0.78) {
  return canvasToBlob(canvas, 'image/jpeg', quality);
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
    const blob = await canvasToJpegBlob(canvas, 0.76);
    if (!state.qrStream) return;
    const res = await decodeImageBlobViaBridge(blob);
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
      // Send the original PNG/JPEG bytes straight to Go; canvas re-encoding
      // can blur QR module edges and break small screenshots.
      res = await decodeImageBlobViaBridge(file);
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
      const blob = isSmallImage
        ? await canvasToBlob(canvas, 'image/png')
        : await canvasToBlob(canvas, 'image/jpeg', 0.92);
      res = await decodeImageBlobViaBridge(blob);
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

  $('galleryLoadMoreBtn').addEventListener('click', () => {
    loadLocalAssets(false).catch((err) => toast(err.message, 'error'));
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

  $('lightboxCloseBtn').addEventListener('click', () => $('lightboxModal').classList.add('hidden'));

  // Poll pending deletes periodically while user is viewing the deletes tab.
  setInterval(() => {
    if (state.tab === 'deletes' && state.status?.configured) {
      loadPendingDeletes().catch(() => {});
    }
  }, 15000);

  // Fallback refresh when the app returns to the foreground.
  document.addEventListener('visibilitychange', () => {
    if (!document.hidden && state.status?.configured) {
      loadPendingDeletes().catch(() => {});
    }
  });
}

async function init() {
  bindEvents();
  await refreshStatus(true);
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
