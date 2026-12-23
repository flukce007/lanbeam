(() => {
  const DEFAULT_CHUNK_SIZE = 4 * 1024 * 1024;
  const PARALLEL_THRESHOLD = 16 * 1024 * 1024; // >= 16 MB uses 4-stream parallel upload
  const MAX_PARALLEL_STREAMS = 4;
  const MAX_PARALLEL_SMALL_FILES = 3;
  const MAX_RETRIES = 15;

  const urlParams = new URLSearchParams(window.location.search);
  const isDesktopApp = urlParams.get('app') === '1';

  // Capture ?token=... from Remote Pairing URL and persist in sessionStorage
  let remoteToken = urlParams.get('token') || sessionStorage.getItem('lanbeam_remote_token') || '';
  if (urlParams.get('token')) {
    sessionStorage.setItem('lanbeam_remote_token', remoteToken);
  }

  let serverInfo = null;
  let drivesCache = [];
  let serverTransfersMap = new Map();
  let lastPeers = [];
  let outboxSettings = {
    deleteAfterSend: false,
    allowPermanentFallback: false,
    filter: { excludeExtensions: [], includeExtensions: [], excludeKeywords: [], minSizeMB: 0 },
  };
  let browserMode = 'dest';
  let currentBrowsePath = '';
  let currentParentPath = '';
  let sseConn = null;

  const $ = (id) => document.getElementById(id);

  if (isDesktopApp) {
    document.body.classList.add('desktop-app');
    $('desktopShell').classList.remove('hidden');
    $('webShell').classList.add('hidden');
  }

  function fmtBytes(b) {
    if (b === undefined || b === null || isNaN(b)) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let v = Number(b), i = 0;
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return `${v.toFixed(i >= 2 ? 1 : 0)} ${units[i]}`;
  }

  function fmtSpeed(bps) {
    if (!bps || bps <= 0) return '0 MB/s';
    return `${(bps / (1024 * 1024)).toFixed(1)} MB/s`;
  }

  function escapeHtml(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  }

  function withAuthHeaders(headers = {}) {
    const out = { ...headers };
    if (remoteToken) out['X-LanBeam-Token'] = remoteToken;
    return out;
  }

  function showTokenModal(msg = '') {
    if (isDesktopApp) return;
    $('remoteTokenError').textContent = msg;
    $('remoteTokenInput').value = remoteToken || '';
    $('tokenModal').classList.remove('hidden');
  }

  async function api(url, opts = {}) {
    const fetchOpts = { ...opts, headers: withAuthHeaders(opts.headers || {}) };
    const res = await fetch(url, fetchOpts);
    const text = await res.text();
    let data = {};
    try { data = text ? JSON.parse(text) : {}; } catch {}
    if (res.status === 401 && data.code === 'REMOTE_AUTH_REQUIRED') {
      showTokenModal('กรุณากรอก Remote Token ให้ถูกต้องเพื่อเชื่อมต่อ');
    }
    if (!res.ok) {
      const err = new Error(data.error || `HTTP ${res.status}`);
      err.status = res.status;
      err.data = data;
      throw err;
    }
    return data;
  }

  function updateDestDisplay(destDir, fsName, freeBytes, totalBytes) {
    const meta = `${fsName || 'FS'} • ว่าง ${fmtBytes(freeBytes)} / ${fmtBytes(totalBytes)}`;
    if (isDesktopApp) {
      $('dDestPath').textContent = destDir;
      $('dDestMeta').textContent = meta;
    } else {
      $('destPathText').textContent = destDir;
      $('destMetaText').textContent = meta;
      $('destSummaryPill').textContent = `ปลายทาง: ${destDir} (ว่าง ${fmtBytes(freeBytes)})`;
    }
  }

  function renderTunnelUI(tun, pairUrl) {
    if (!isDesktopApp) return;
    const state = tun?.state || 'stopped';
    const url = tun?.url || '';
    const err = tun?.error || '';
    const card = $('dTunnelCard');
    const startBtn = $('dStartTunnelBtn');
    const stopBtn = $('dStopTunnelBtn');
    const urlBar = $('dTunnelUrlBar');
    const errEl = $('dTunnelErr');

    if (card) card.classList.toggle('running', state === 'running');
    if (startBtn) {
      if (state === 'starting') {
        startBtn.disabled = true;
        startBtn.textContent = '⏳ กำลังเปิด Tunnel...';
        startBtn.classList.remove('hidden');
      } else if (state === 'running') {
        startBtn.disabled = false;
        startBtn.classList.add('hidden');
      } else {
        startBtn.disabled = false;
        startBtn.textContent = tun?.installed === false ? '⬇️ ติดตั้ง cloudflared & เปิด Tunnel' : '🌐 เปิด Tunnel นอกบ้าน';
        startBtn.classList.remove('hidden');
      }
    }
    if (stopBtn) stopBtn.classList.toggle('hidden', state !== 'running' && state !== 'starting');
    if (urlBar) {
      urlBar.classList.toggle('hidden', state !== 'running' || !url);
      if ($('dTunnelLiveUrl')) $('dTunnelLiveUrl').textContent = url;
    }
    if (errEl) {
      errEl.textContent = err ? `❌ ${err}` : '';
      errEl.classList.toggle('hidden', !err);
    }

    if (pairUrl !== undefined && serverInfo) {
      serverInfo.remotePairingUrl = pairUrl;
      const pairEl = $('dRemotePairUrl');
      const qrImg = $('dRemoteQrImg');
      if (pairUrl) {
        if (pairEl) pairEl.textContent = pairUrl;
        if (qrImg) {
          qrImg.src = `/api/qr.png?mode=remote&t=${Date.now()}`;
          qrImg.classList.remove('hidden');
        }
      } else {
        if (pairEl) pairEl.textContent = 'กด "🌐 เปิด Tunnel นอกบ้าน" เพื่อสร้างลิงก์';
        if (qrImg) qrImg.classList.add('hidden');
      }
    }
  }

  function renderRemoteUI(info) {
    if (!isDesktopApp || !info) return;
    const vpns = info.remoteVpnList || [];
    const primary = info.primaryRemoteVpn || vpns.find((v) => v.mobileCompatible) || null;
    const tun = info.tunnel || { state: 'stopped' };
    const enabled = !!info.remoteEnabled;
    const token = info.remoteToken || '';
    const customUrl = info.remoteCustomUrl || '';
    const pairUrl = info.remotePairingUrl || '';

    // Sidebar mini indicator
    const dot = $('dRemoteMiniDot');
    const txt = $('dRemoteMiniText');
    if (tun.state === 'running' && tun.url) {
      dot.className = 'dot-sm ok';
      txt.textContent = 'Tunnel นอกบ้าน: ออนไลน์ ✓';
    } else if (tun.state === 'starting') {
      dot.className = 'dot-sm warn';
      txt.textContent = 'Tunnel นอกบ้าน: กำลังเปิด...';
    } else if (enabled && primary) {
      dot.className = 'dot-sm ok';
      txt.textContent = `${primary.provider || 'VPN'}: ${primary.ip}`;
    } else if (enabled && customUrl) {
      dot.className = 'dot-sm ok';
      txt.textContent = 'Remote Custom URL พร้อม';
    } else if (!enabled) {
      dot.className = 'dot-sm warn';
      txt.textContent = 'Remote: ปิดอยู่';
    } else {
      dot.className = 'dot-sm warn';
      txt.textContent = 'Tunnel นอกบ้าน: ปิดอยู่';
    }

    renderTunnelUI(tun, pairUrl);

    // Remote Tab controls
    if ($('dRemoteEnabledCb')) $('dRemoteEnabledCb').checked = enabled;
    if ($('dTunnelAutoStartCb')) $('dTunnelAutoStartCb').checked = !!info.tunnelAutoStart;
    if ($('dRemoteTokenCode')) $('dRemoteTokenCode').textContent = token || '-';
    if ($('dRemoteCustomUrlInput') && document.activeElement !== $('dRemoteCustomUrlInput')) {
      $('dRemoteCustomUrlInput').value = customUrl;
    }

    const box = $('dVpnStatusBox');
    if (box) {
      if (vpns.length > 0) {
        const hasMobileVpn = vpns.some((v) => v.mobileCompatible);
        const header = hasMobileVpn
          ? `<div><b>✓ ตรวจพบ Mesh VPN ที่รองรับมือถือ (${vpns.length})</b></div>`
          : `<div><b>ℹ️ Mesh VPN:</b> ยังไม่พบ VPN ที่รองรับมือถือ (ใช้ปุ่ม <b>🌐 เปิด Tunnel นอกบ้าน</b> ด้านบนแทนได้เลย!)</div>`;
        box.innerHTML = header +
          vpns.map((v) => `
            <div class="vpn-chip ${v.provider === 'EasyTier' ? 'easytier' : ''}">
              <div>
                <b>${v.provider === 'EasyTier' ? '⚡ ' : (v.mobileCompatible ? '🌐 ' : '💻 ')}${escapeHtml(v.provider || 'VPN')}</b>
                <span style="color:var(--muted);font-size:11px"> (${escapeHtml(v.interfaceName)})${v.mobileCompatible ? '' : ' • PC-only'}</span>
              </div>
              <code>${escapeHtml(v.ip)}:${info.port}</code>
            </div>`).join('');
      } else {
        box.innerHTML =
          `<div><b>ℹ️ Mesh VPN:</b> ไม่จำเป็นต้องลง VPN — กดปุ่ม <b>🌐 เปิด Tunnel นอกบ้าน</b> ด้านบนเพื่อส่งข้ามเน็ตได้ทันที</div>`;
      }
    }
  }

  async function loadInfoAndDrives() {
    try {
      serverInfo = await api('/api/info');
      const ver = serverInfo.version ? `v${serverInfo.version}` : 'v1.2.0';
      const qrSrc = `/api/qr.png?t=${Date.now()}`;
      if (isDesktopApp) {
        $('dVerPill').textContent = ver;
        $('dSub').textContent = `${serverInfo.deviceName} • ${serverInfo.ip}:${serverInfo.port}`;
        $('dLanUrl').textContent = serverInfo.url;
        $('dQrImg').src = qrSrc;
        renderRemoteUI(serverInfo);
      } else {
        $('wVerPill').textContent = ver;
        $('deviceSubtitle').textContent = `${serverInfo.deviceName} • ${serverInfo.ip}:${serverInfo.port}`;
        $('lanUrl').textContent = serverInfo.url;
        $('udpBadge').textContent = `UDP :${serverInfo.discoveryPort}`;
        $('qrImg').src = qrSrc;
        $('wNetBadge').textContent = serverInfo.isRemoteClient ? '🌐 Remote HTTPS' : 'LAN IPv4';
        if (!serverInfo.isLocalClient) {
          $('qrCard').style.display = 'none';
          $('openExplorerBtn').style.display = 'none';
          $('addOutboxBtn').style.display = 'none';
        }
      }
      updateDestDisplay(serverInfo.destDir, serverInfo.destFs, serverInfo.destFreeBytes, serverInfo.destTotalBytes);
    } catch (e) {
      console.error(e);
    }
    await loadDrives();
    await loadOutbox();
  }

  async function loadDrives() {
    try {
      const d = await api('/api/drives');
      drivesCache = d.drives || [];
      const curRoot = (d.destDir || '').slice(0, 3).toUpperCase();

      if (isDesktopApp) {
        $('dDrivesList').innerHTML = drivesCache.map((dr) => {
          const usedPct = dr.totalBytes ? Math.min(100, Math.round(((dr.totalBytes - dr.freeBytes) / dr.totalBytes) * 100)) : 0;
          const low = dr.freeBytes < 15 * 1024 * 1024 * 1024;
          const active = dr.root.toUpperCase() === curRoot ? 'active' : '';
          return `
            <button type="button" class="sb-drive-row ${active}" data-quick-drive="${escapeHtml(dr.root)}">
              <div class="sb-drive-top">
                <span>${escapeHtml(dr.root.slice(0,2))} ${escapeHtml(dr.label || '')}</span>
                <span class="drive-fs">${escapeHtml(dr.fileSystem)}</span>
              </div>
              <div class="sb-drive-sub">
                <span>ว่าง ${fmtBytes(dr.freeBytes)}</span>
                <span>${usedPct}%</span>
              </div>
              <div class="drive-bar"><span class="${low ? 'low' : ''}" style="width:${usedPct}%"></span></div>
            </button>`;
        }).join('');
        $('dDrivesList').querySelectorAll('[data-quick-drive]').forEach((btn) => {
          btn.addEventListener('click', () => pickNativeFolder());
        });
      } else {
        $('drivesGrid').innerHTML = drivesCache.map((dr) => {
          const usedPct = dr.totalBytes ? Math.min(100, Math.round(((dr.totalBytes - dr.freeBytes) / dr.totalBytes) * 100)) : 0;
          const low = dr.freeBytes < 15 * 1024 * 1024 * 1024;
          const active = dr.root.toUpperCase() === curRoot ? 'active' : '';
          return `
            <button type="button" class="drive-chip ${active}" data-root="${escapeHtml(dr.root)}">
              <div class="drive-top">
                <span>${escapeHtml(dr.root.slice(0,2))} ${escapeHtml(dr.label || '')}</span>
                <span class="drive-fs">${escapeHtml(dr.fileSystem)}</span>
              </div>
              <div class="drive-free">ว่าง ${fmtBytes(dr.freeBytes)}</div>
              <div class="drive-bar"><span class="${low ? 'low' : ''}" style="width:${usedPct}%"></span></div>
            </button>`;
        }).join('');
        $('drivesGrid').querySelectorAll('.drive-chip').forEach((btn) => {
          btn.addEventListener('click', () => openBrowser('dest', btn.dataset.root));
        });
      }
    } catch (e) {
      console.error(e);
    }
  }

  async function pickNativeFolder() {
    try {
      const res = await api('/api/native/pick-folder', { method: 'POST' });
      if (!res.cancelled && res.destDir) {
        serverInfo.destDir = res.destDir;
        updateDestDisplay(res.destDir, res.destFs, res.destFreeBytes, res.destTotalBytes);
        loadDrives();
      }
    } catch {
      openBrowser('dest', serverInfo?.destDir);
    }
  }

  async function pickNativeFiles() {
    try {
      const res = await api('/api/native/pick-files', { method: 'POST' });
      if (!res.cancelled) loadOutbox();
    } catch {
      openBrowser('outbox', serverInfo?.destDir);
    }
  }

  // ===== LocalSend-Style Nearby Devices Discovery =====
  function showPeerToast(msg) {
    const el = $('dPeerSendToast');
    if (!el) return;
    el.textContent = msg;
    el.classList.remove('hidden');
    clearTimeout(el._t);
    el._t = setTimeout(() => el.classList.add('hidden'), 6000);
  }

  async function scanNearbyPeers() {
    if (!isDesktopApp) return;
    const ring = $('dRadarRing');
    const st = $('dNearbyStatus');
    ring?.classList.add('scanning');
    if (st) st.textContent = 'กำลังส่งคลื่นค้นหาอุปกรณ์ LanBeam (UDP IPv4 + Known Peers)...';
    try {
      const data = await api('/api/peers/discover');
      lastPeers = data.peers || [];
      $('dPeerCount').textContent = String(lastPeers.length);
      const newCnt = lastPeers.filter((p) => p.isNew).length;
      if (st) {
        st.textContent = lastPeers.length
          ? `พบ ${lastPeers.length} อุปกรณ์${newCnt ? ` (อุปกรณ์ใหม่ ${newCnt} เครื่อง ✨)` : ' (รู้จักแล้วทั้งหมด)'}`
          : 'ยังไม่พบอุปกรณ์อื่นในตอนนี้ — เปิด LanBeam บนมือถือหรือ PC เครื่องอื่นแล้วกดสแกนใหม่';
      }
      renderNearbyPeers(lastPeers);
      renderKnownDevices(data.knownDevices || []);
    } catch (e) {
      if (st) st.textContent = `สแกนไม่สำเร็จ: ${e.message}`;
    } finally {
      ring?.classList.remove('scanning');
    }
  }

  function deviceIcon(type) {
    if (type === 'android' || type === 'ios' || type === 'mobile') return { ico: '📱', cls: 'android', label: 'Android' };
    return { ico: '💻', cls: 'pc', label: 'PC' };
  }

  function renderNearbyPeers(peers) {
    const grid = $('dNearbyGrid');
    if (!grid) return;
    if (!peers.length) {
      grid.innerHTML = `
        <div class="empty-hero compact">
          <div class="empty-ico">📡</div>
          <div class="empty-title">ยังไม่พบอุปกรณ์ LanBeam อื่นในวงเครือข่ายนี้</div>
          <div class="empty-desc">เปิดแอป <b>LanBeam</b> บนมือถือ Android หรือเปิด <b>lanbeam.exe</b> บน PC เครื่องอื่นใน Wi-Fi / EasyTier เดียวกัน แล้วกดสแกนอีกครั้ง</div>
        </div>`;
      return;
    }

    grid.innerHTML = peers.map((p, idx) => {
      const dev = deviceIcon(p.deviceType);
      const badge = p.isNew
        ? '<span class="badge warn peer-badge-corner">✨ อุปกรณ์ใหม่</span>'
        : '<span class="badge ok peer-badge-corner">✓ รู้จักแล้ว</span>';
      const freeTxt = p.freeBytes ? ` • ว่าง ${fmtBytes(p.freeBytes)}` : '';
      const netTag = p.transport === 'vpn'
        ? '<span class="badge info">🌐 VPN/EasyTier</span>'
        : '<span class="badge ok">📶 LAN</span>';
      const verTag = p.version ? `<span class="badge info">v${escapeHtml(p.version)}</span>` : '';
      const rememberBtn = p.isNew
        ? `<button class="btn sm" data-remember="${idx}">⭐ จดจำ</button>` : '';
      const primaryAction = p.deviceType === 'android'
        ? `<button class="btn sm primary" data-goto-outbox="${idx}">📲 ส่งไฟล์</button>`
        : `<button class="btn sm primary" data-send-pc="${idx}">📤 ส่งไฟล์ไป PC</button>`;

      return `
        <div class="peer-card ${p.isNew ? 'is-new' : ''}">
          ${badge}
          <div class="peer-avatar ${dev.cls}">${dev.ico}</div>
          <div class="peer-name">${escapeHtml(p.name || 'LanBeam Device')}</div>
          <div class="peer-meta">
            ${escapeHtml(dev.label)} • ${escapeHtml(p.ip)}${p.port ? ':' + p.port : ''}${freeTxt}
          </div>
          <div class="peer-tags">${netTag}${verTag}</div>
          <div class="peer-actions">
            ${rememberBtn}
            ${primaryAction}
          </div>
        </div>`;
    }).join('');

    grid.querySelectorAll('[data-remember]').forEach((b) => {
      b.addEventListener('click', async () => {
        const p = lastPeers[Number(b.dataset.remember)];
        if (!p) return;
        await api('/api/peers/remember', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            id: p.deviceId,
            name: p.name,
            deviceType: p.deviceType,
            lastIp: p.ip,
            port: p.port || 8765,
          }),
        });
        showPeerToast(`⭐ บันทึก "${p.name}" เป็นอุปกรณ์ที่รู้จักแล้ว`);
        scanNearbyPeers();
      });
    });

    grid.querySelectorAll('[data-goto-outbox]').forEach((b) => {
      b.addEventListener('click', () => {
        switchDesktopTab('outbox');
        showPeerToast('เลือกไฟล์ในแท็บ "ส่งไปมือถือ" แล้วกดรับจากแอป LanBeam บนมือถือได้เลย');
      });
    });

    grid.querySelectorAll('[data-send-pc]').forEach((b) => {
      b.addEventListener('click', async () => {
        const p = lastPeers[Number(b.dataset.sendPc)];
        if (!p) return;
        let tok = '';
        if (p.transport === 'vpn') {
          tok = prompt(`ใส่ Remote Token ของเครื่อง ${p.name} (${p.ip}):`, '') || '';
        }
        try {
          // Remember automatically on send
          await api('/api/peers/remember', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ id: p.deviceId, name: p.name, deviceType: p.deviceType, lastIp: p.ip, port: p.port || 8765 }),
          }).catch(() => {});
          const res = await api('/api/peers/send', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              targetUrl: `http://${p.ip}:${p.port || 8765}`,
              token: tok,
              pickFiles: true,
            }),
          });
          if (!res.cancelled) {
            showPeerToast(`🚀 กำลังส่ง ${res.count} ไฟล์ตรงไปยัง ${p.name} (${p.ip})...`);
          }
        } catch (e) {
          showPeerToast(`❌ ส่งไฟล์ไม่สำเร็จ: ${e.message}`);
        }
      });
    });
  }

  function renderKnownDevices(list) {
    const el = $('dKnownList');
    if (!el) return;
    if (!list.length) {
      el.innerHTML = '<div class="empty">ยังไม่มีอุปกรณ์ที่บันทึกไว้</div>';
      return;
    }
    el.innerHTML = list.map((d) => {
      const dev = deviceIcon(d.deviceType);
      return `
        <div class="known-row">
          <div class="known-left">
            <div class="known-ico">${dev.ico}</div>
            <div>
              <div style="font-size:13px;font-weight:700">${escapeHtml(d.name || d.id)}</div>
              <div style="font-size:11.5px;color:var(--muted)">${escapeHtml(dev.label)} • ${escapeHtml(d.lastIp || '-')}:${d.port || 8765}</div>
            </div>
          </div>
          <button class="btn sm danger" data-forget="${escapeHtml(d.id)}">ลบออก</button>
        </div>`;
    }).join('');
    el.querySelectorAll('[data-forget]').forEach((b) => {
      b.addEventListener('click', async () => {
        await api(`/api/peers/known/${encodeURIComponent(b.dataset.forget)}`, { method: 'DELETE' });
        scanNearbyPeers();
      });
    });
  }

  // ===== SSE Live Transfers =====
  function connectSSE() {
    if (sseConn) { try { sseConn.close(); } catch {} }
    const sseUrl = remoteToken ? `/api/events?token=${encodeURIComponent(remoteToken)}` : '/api/events';
    const es = new EventSource(sseUrl);
    sseConn = es;
    es.onopen = () => {
      if (isDesktopApp) $('dStatusText').textContent = 'พร้อมรับไฟล์ (IPv4 Parallel Live)';
      else $('sseStatus').textContent = '● Live';
    };
    es.onerror = () => {
      if (isDesktopApp) $('dStatusText').textContent = 'กำลังเชื่อมต่อใหม่...';
      else $('sseStatus').textContent = '○ Reconnecting...';
    };
    es.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (msg.type === 'snapshot') {
          serverTransfersMap.clear();
          (msg.data || []).forEach((t) => serverTransfersMap.set(t.id, t));
          renderServerTransfers();
        } else if (msg.type === 'transfer' && msg.data) {
          serverTransfersMap.set(msg.data.id, msg.data);
          renderServerTransfers();
          if (msg.data.status === 'completed') loadDrives();
        } else if (msg.type === 'outbox' && msg.data) {
          if (msg.data.settings) applyOutboxSettingsToUI(msg.data.settings);
          renderOutboxItems(msg.data.items || []);
          refreshRecycleStatus();
        } else if (msg.type === 'tunnel' && msg.data) {
          if (serverInfo) {
            serverInfo.tunnel = msg.data;
            serverInfo.remotePairingUrl = msg.data.remotePairingUrl || '';
            renderRemoteUI(serverInfo);
          }
        } else if (msg.type === 'peer_send' && msg.data) {
          if (msg.data.status === 'completed') {
            showPeerToast(`✓ ส่ง "${msg.data.file}" ไปยัง ${msg.data.target} เสร็จสมบูรณ์ (SHA-256 ✓)`);
          } else if (msg.data.status === 'error') {
            showPeerToast(`❌ ส่ง "${msg.data.file}" ล้มเหลว: ${msg.data.error}`);
          }
        }
      } catch {}
    };
  }

  function renderServerTransfers() {
    const items = Array.from(serverTransfersMap.values()).sort((a, b) => {
      if (a.status === 'receiving' && b.status !== 'receiving') return -1;
      if (a.status !== 'receiving' && b.status === 'receiving') return 1;
      return (b.updatedAt || 0) - (a.updatedAt || 0);
    });
    const el = isDesktopApp ? $('dTransfersList') : $('serverTransfers');
    if (!items.length) {
      el.innerHTML = isDesktopApp
        ? `<div class="empty-hero"><div class="empty-ico">📡</div><div class="empty-title">พร้อมรับไฟล์ความเร็วสูง (Parallel Multi-Stream IPv4)</div><div class="empty-desc">เปิดแอป <b>LanBeam</b> หรือกด <b>แชร์ → LanBeam</b> จากมือถือ (ใช้ได้ทั้ง Wi-Fi บ้าน และนอกบ้านผ่าน <b>EasyTier</b>)</div></div>`
        : '<div class="empty">ยังไม่มีรายการรับส่งไฟล์</div>';
      return;
    }
    const canOpenLocal = isDesktopApp || serverInfo?.isLocalClient;
    el.innerHTML = items.map((t) => {
      const pct = (t.progress || 0).toFixed(1);
      const barCls = t.status === 'completed' ? 'done' : (t.status === 'error' || t.status === 'cancelled' ? 'err' : '');
      const statusText = t.status === 'completed'
        ? '<span class="status-ok">✓ เสร็จสมบูรณ์</span>'
        : t.status === 'receiving'
          ? `กำลังรับ ${pct}% • ${fmtSpeed(t.speedBps)}`
          : t.status === 'cancelled'
            ? '<span class="status-warn">ยกเลิกแล้ว</span>'
            : `<span class="status-err">ผิดพลาด: ${escapeHtml(t.error || '')}</span>`;
      const resumedBadge = t.resumed ? '<span class="badge info">Resumed</span>' : '';
      const parallelBadge = t.parallel ? '<span class="badge info">⚡ Parallel</span>' : '';
      const usbSafeBadge = t.diskSafeMode ? '<span class="badge ok">🛡️ USB-Safe</span>' : '';
      const verifiedBadge = t.verified ? '<span class="badge ok">SHA-256 ✓</span>' : '';
      const openBtn = (t.status === 'completed' && canOpenLocal && t.finalPath)
        ? `<button class="btn sm" data-open="${escapeHtml(t.finalPath)}">แสดงในโฟลเดอร์</button>` : '';
      const cancelBtn = (t.status === 'receiving')
        ? `<button class="btn sm danger" data-cancel="${escapeHtml(t.id)}">ยกเลิก</button>` : '';
      return `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">${escapeHtml(t.fileName)} ${parallelBadge} ${usbSafeBadge} ${resumedBadge} ${verifiedBadge}</div>
            <div class="tx-actions">${openBtn}${cancelBtn}</div>
          </div>
          <div class="progress"><span class="${barCls}" style="width:${pct}%"></span></div>
          <div class="tx-meta">
            <span>${fmtBytes(t.receivedBytes)} / ${fmtBytes(t.fileSize)}</span>
            <span>${statusText}</span>
            <span>${escapeHtml(t.destDir)}</span>
          </div>
        </div>`;
    }).join('');

    el.querySelectorAll('[data-open]').forEach((b) => {
      b.addEventListener('click', () => api('/api/open-dest', { method: 'POST', body: JSON.stringify({ path: b.dataset.open }) }));
    });
    el.querySelectorAll('[data-cancel]').forEach((b) => {
      b.addEventListener('click', () => api(`/api/uploads/${b.dataset.cancel}`, { method: 'DELETE' }));
    });
  }

  // ===== Recycle Bin Shortcut & Outbox Policy/Filters =====
  async function openRecycleBin() {
    try { await api('/api/open-recycle-bin', { method: 'POST' }); } catch {}
  }

  async function refreshRecycleStatus() {
    if (!isDesktopApp) return;
    try {
      const data = await api('/api/recycle-bin/status');
      const drives = data.drives || [];
      let totalUsed = 0, totalItems = 0;
      drives.forEach((d) => { if (d.supported) { totalUsed += (d.usedBytes || 0); totalItems += (d.numItems || 0); } });
      const btn = $('dOpenRecycleBinBtn');
      if (btn) {
        btn.textContent = totalItems > 0
          ? `🗑️ เปิดถังขยะ Windows (${totalItems} ไฟล์ • ${fmtBytes(totalUsed)})`
          : '🗑️ เปิดถังขยะ Windows (ว่าง)';
      }
    } catch {}
  }

  function parseCsvList(str) {
    return String(str || '').split(/[,;\s]+/).map((x) => x.trim()).filter(Boolean);
  }

  function applyOutboxSettingsToUI(st) {
    outboxSettings = st || outboxSettings;
    if (!isDesktopApp) return;
    const f = outboxSettings.filter || {};
    if ($('dDeleteAfterSendCb')) $('dDeleteAfterSendCb').checked = !!outboxSettings.deleteAfterSend;
    if ($('fExcludeExt') && document.activeElement !== $('fExcludeExt')) $('fExcludeExt').value = (f.excludeExtensions || []).join(', ');
    if ($('fIncludeExt') && document.activeElement !== $('fIncludeExt')) $('fIncludeExt').value = (f.includeExtensions || []).join(', ');
    if ($('fExcludeKw') && document.activeElement !== $('fExcludeKw')) $('fExcludeKw').value = (f.excludeKeywords || []).join(', ');
    if ($('fMinSizeMb') && document.activeElement !== $('fMinSizeMb')) $('fMinSizeMb').value = String(f.minSizeMB || 0);
  }

  async function saveOutboxSettings(patch) {
    const next = {
      deleteAfterSend: patch.deleteAfterSend !== undefined ? patch.deleteAfterSend : outboxSettings.deleteAfterSend,
      allowPermanentFallback: patch.allowPermanentFallback !== undefined ? patch.allowPermanentFallback : outboxSettings.allowPermanentFallback,
      filter: patch.filter || outboxSettings.filter,
    };
    const res = await api('/api/outbox/settings', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(next),
    });
    if (res.settings) applyOutboxSettingsToUI(res.settings);
    renderOutboxItems(res.items || []);
  }

  async function loadOutbox() {
    try {
      const data = await api('/api/outbox');
      if (data.settings) applyOutboxSettingsToUI(data.settings);
      renderOutboxItems(data.items || []);
      refreshRecycleStatus();
    } catch {}
  }

  function renderOutboxItems(items) {
    if (isDesktopApp) {
      $('dOutboxCount').textContent = String(items.length);
      const activeBlockedRecycle = outboxSettings.deleteAfterSend
        ? items.filter((it) => it.status !== 'trashed' && it.status !== 'deleted_permanently' && !it.filterBlocked && it.recycleCheck && !it.recycleCheck.canRecycle)
        : [];
      const warnEl = $('dTrashFullBanner');
      const riskEl = $('dRiskAcceptedBanner');
      if (outboxSettings.deleteAfterSend && outboxSettings.allowPermanentFallback) {
        warnEl.classList.add('hidden');
        riskEl.classList.remove('hidden');
      } else if (activeBlockedRecycle.length > 0) {
        riskEl.classList.add('hidden');
        warnEl.classList.remove('hidden');
        const firstReason = activeBlockedRecycle[0].recycleCheck?.reason || 'ถังขยะเต็มหรือไม่รองรับไดรฟ์นี้';
        $('dTrashFullText').textContent = `⚠️ พบ ${activeBlockedRecycle.length} ไฟล์ที่ลงถังขยะ Windows ไม่ได้ (${firstReason}) — หากไม่กดยอมรับความเสี่ยง ไฟล์เหล่านี้จะถูกเก็บไว้ไม่ลบถาวร`;
      } else {
        warnEl.classList.add('hidden');
        riskEl.classList.add('hidden');
      }
    }

    const el = isDesktopApp ? $('dOutboxList') : $('outboxList');
    if (!items.length) {
      el.innerHTML = isDesktopApp
        ? `<div class="empty-hero"><div class="empty-ico">📲</div><div class="empty-title">ยังไม่มีไฟล์ในรายการส่งไปมือถือ</div><div class="empty-desc">กดปุ่ม <b>+ เลือกไฟล์จาก PC</b> ด้านบน แล้วเปิดแอป <b>LanBeam</b> บนมือถือเพื่อรับไฟล์ (หรือเปิดหน้าเว็บจากมือถือ)</div></div>`
        : '<div class="empty">ยังไม่มีไฟล์ในกล่องส่งออก</div>';
      return;
    }
    const canManage = isDesktopApp || serverInfo?.isLocalClient;
    el.innerHTML = items.map((it) => {
      const badges = [];
      if (it.status === 'trashed') {
        badges.push('<span class="badge ok">🗑️ ย้ายลงถังขยะแล้ว</span>');
      } else if (it.status === 'deleted_permanently') {
        badges.push('<span class="badge err">🔥 ลบถาวรแล้ว</span>');
      } else if (it.status === 'trash_full_pending') {
        badges.push('<span class="badge err">⚠️ ถังขยะเต็ม — รอยืนยัน</span>');
      } else if (it.status === 'kept_by_filter') {
        badges.push('<span class="badge info">🛡️ เก็บไว้ตามฟิลเตอร์</span>');
      } else if (outboxSettings.deleteAfterSend) {
        if (it.keepProtected || it.filterBlocked) {
          badges.push(`<span class="badge info">🛡️ ไม่ลบ (${escapeHtml(it.filterReason || 'ล็อกไว้')})</span>`);
        } else if (it.recycleCheck && !it.recycleCheck.canRecycle) {
          badges.push(`<span class="badge warn">⚠️ ลงถังขยะไม่ได้</span>`);
        } else {
          badges.push('<span class="badge warn">🗑️ ย้ายลงถังขยะหลังส่ง</span>');
        }
      }

      const protectBtn = (canManage && it.status !== 'trashed' && it.status !== 'deleted_permanently')
        ? `<button class="btn sm ${it.keepProtected ? 'primary' : ''}" data-protect="${escapeHtml(it.id)}" title="ล็อกยกเว้นไม่ให้ลบไฟล์นี้">${it.keepProtected ? '🛡️ ล็อกไว้แล้ว' : '🛡️ เก็บไว้'}</button>`
        : '';
      const dlHref = remoteToken
        ? `/api/outbox/${encodeURIComponent(it.id)}?token=${encodeURIComponent(remoteToken)}`
        : `/api/outbox/${encodeURIComponent(it.id)}`;
      const downloadBtn = (!isDesktopApp && it.status !== 'trashed' && it.status !== 'deleted_permanently')
        ? `<a class="btn sm primary" href="${dlHref}" download>⬇️ ดาวน์โหลด</a>` : '';
      const removeBtn = canManage
        ? `<button class="btn sm danger" data-rm-outbox="${escapeHtml(it.id)}">นำออก</button>` : '';

      const pendingBar = (canManage && it.status === 'trash_full_pending')
        ? `<div class="pending-bar">
            <span>⚠️ ส่งไปมือถือแล้ว แต่ลงถังขยะ Windows ไม่ได้ (${escapeHtml(it.deleteError || 'ถังขยะเต็ม')})</span>
            <div style="display:flex;gap:6px">
              <button class="btn sm" data-keep-pending="${escapeHtml(it.id)}">🛡️ เก็บไฟล์ไว้</button>
              <button class="btn sm danger" data-perm-del="${escapeHtml(it.id)}">🔥 ยืนยันลบถาวร</button>
            </div>
          </div>`
        : '';

      return `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">📄 ${escapeHtml(it.name)} ${badges.join(' ')}</div>
            <div class="tx-actions">${downloadBtn}${protectBtn}${removeBtn}</div>
          </div>
          <div class="tx-meta"><span>${fmtBytes(it.size)}</span><span>${escapeHtml(it.path)}</span></div>
          ${pendingBar}
        </div>`;
    }).join('');

    el.querySelectorAll('[data-rm-outbox]').forEach((b) => {
      b.addEventListener('click', async () => {
        await api(`/api/outbox/${b.dataset.rmOutbox}`, { method: 'DELETE' });
        loadOutbox();
      });
    });
    el.querySelectorAll('[data-protect]').forEach((b) => {
      b.addEventListener('click', async () => {
        await api(`/api/outbox/${b.dataset.protect}/protect`, { method: 'POST' });
        loadOutbox();
      });
    });
    el.querySelectorAll('[data-keep-pending]').forEach((b) => {
      b.addEventListener('click', async () => {
        await api(`/api/outbox/${b.dataset.keepPending}/keep-pending`, { method: 'POST' });
        loadOutbox();
      });
    });
    el.querySelectorAll('[data-perm-del]').forEach((b) => {
      b.addEventListener('click', async () => {
        if (!confirm('⚠️ ยืนยันลบไฟล์ต้นทางนี้อย่างถาวร? (ไม่สามารถกู้คืนจากถังขยะได้)')) return;
        await api(`/api/outbox/${b.dataset.permDel}/confirm-permanent`, { method: 'POST' });
        loadOutbox();
      });
    });
  }

  // ===== Mobile / Web Parallel High-Speed Uploader =====
  let uploadQueue = [];
  let activeWorkers = 0;
  let wakeLock = null;

  async function acquireWakeLock() {
    try { if ('wakeLock' in navigator && !wakeLock) wakeLock = await navigator.wakeLock.request('screen'); } catch {}
  }
  function releaseWakeLock() {
    try { wakeLock?.release(); wakeLock = null; } catch {}
  }

  function enqueueFiles(fileList, fromFolder = false) {
    for (const file of fileList) {
      let subDir = '';
      if (file.webkitRelativePath && file.webkitRelativePath.includes('/')) {
        const parts = file.webkitRelativePath.split('/');
        parts.pop();
        subDir = parts.join('/');
      }
      uploadQueue.push({
        localId: `${Date.now()}_${Math.random().toString(36).slice(2, 8)}`,
        file, subDir, skipExisting: fromFolder || !!subDir,
        uploadId: null, offset: 0, status: 'queued',
        resumed: false, skipped: false, parallel: false, retries: 0, speedBps: 0, error: '', abortCtrls: [],
      });
    }
    renderClientQueue();
    pumpQueue();
  }

  function renderClientQueue() {
    const el = $('clientQueue');
    const sumEl = $('clientBatchSummary');
    if (!el || !uploadQueue.length) {
      if (el) el.innerHTML = '';
      if (sumEl) sumEl.textContent = '';
      return;
    }
    const doneCnt = uploadQueue.filter((x) => x.status === 'done').length;
    const skipCnt = uploadQueue.filter((x) => x.skipped).length;
    const errCnt = uploadQueue.filter((x) => x.status === 'error').length;
    if (sumEl) {
      sumEl.textContent = `คิวทั้งหมด ${uploadQueue.length} ไฟล์ • เสร็จแล้ว ${doneCnt}` +
        (skipCnt ? ` (ข้ามไฟล์ซ้ำ ${skipCnt})` : '') +
        (errCnt ? ` • ผิดพลาด ${errCnt}` : '');
    }
    const activeItems = uploadQueue.filter((x) => x.status !== 'done').slice(0, 35);
    const doneItems = uploadQueue.filter((x) => x.status === 'done').slice(-15).reverse();
    const visible = activeItems.concat(doneItems);

    el.innerHTML = visible.map((j) => {
      const pct = j.file.size ? Math.min(100, (j.offset * 100) / j.file.size) : (j.status === 'done' ? 100 : 0);
      const barCls = j.status === 'done' ? 'done' : j.status === 'error' ? 'err' : j.status === 'paused' ? 'warn' : '';
      let st = 'รอส่ง...';
      if (j.status === 'uploading') st = `กำลังส่ง ${pct.toFixed(1)}% • ${fmtSpeed(j.speedBps)}` + (j.retries ? ` (retry #${j.retries})` : '');
      else if (j.status === 'done') st = j.skipped ? '<span class="status-ok">⏭ ข้าม (มีไฟล์นี้อยู่แล้ว)</span>' : '<span class="status-ok">✓ ส่งสำเร็จ</span>';
      else if (j.status === 'paused') st = '<span class="status-warn">หยุดชั่วคราว</span>';
      else if (j.status === 'error') st = `<span class="status-err">${escapeHtml(j.error)}</span>`;

      let actions = '';
      if (j.status === 'uploading') actions = `<button class="btn sm" data-pause="${j.localId}">พัก</button>`;
      else if (j.status === 'paused' || j.status === 'error') actions = `<button class="btn sm primary" data-resume="${j.localId}">ส่งต่อ</button>`;
      if (j.status !== 'done') actions += ` <button class="btn sm danger" data-drop="${j.localId}">ลบ</button>`;

      const displayName = j.subDir ? `${j.subDir}/${j.file.name}` : j.file.name;
      const pTag = j.parallel ? '<span class="badge info">⚡ 4x</span>' : '';
      return `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">${escapeHtml(displayName)} ${pTag} ${j.resumed ? '<span class="badge info">Resumed</span>' : ''}</div>
            <div class="tx-actions">${actions}</div>
          </div>
          <div class="progress"><span class="${barCls}" style="width:${pct.toFixed(1)}%"></span></div>
          <div class="tx-meta"><span>${fmtBytes(j.offset)} / ${fmtBytes(j.file.size)}</span><span>${st}</span></div>
        </div>`;
    }).join('');

    el.querySelectorAll('[data-pause]').forEach((b) => b.addEventListener('click', () => {
      const j = uploadQueue.find((x) => x.localId === b.dataset.pause);
      if (j) {
        j.status = 'paused';
        (j.abortCtrls || []).forEach((c) => c.abort());
        renderClientQueue();
      }
    }));
    el.querySelectorAll('[data-resume]').forEach((b) => b.addEventListener('click', () => {
      const j = uploadQueue.find((x) => x.localId === b.dataset.resume);
      if (j) { j.status = 'queued'; j.error = ''; j.retries = 0; renderClientQueue(); pumpQueue(); }
    }));
    el.querySelectorAll('[data-drop]').forEach((b) => b.addEventListener('click', () => {
      const idx = uploadQueue.findIndex((x) => x.localId === b.dataset.drop);
      if (idx >= 0) {
        const j = uploadQueue[idx];
        j.status = 'paused';
        (j.abortCtrls || []).forEach((c) => c.abort());
        if (j.uploadId) api(`/api/uploads/${j.uploadId}`, { method: 'DELETE' }).catch(() => {});
        uploadQueue.splice(idx, 1); renderClientQueue();
      }
    }));
  }

  function isRangeCovered(ranges, start, end) {
    return (ranges || []).some((r) => r.start <= start && r.end >= end);
  }

  async function pumpQueue() {
    while (activeWorkers < MAX_PARALLEL_SMALL_FILES) {
      // If a large parallel multi-stream file is already running, wait for it so streams don't contend
      const runningBig = uploadQueue.some((j) => j.status === 'uploading' && j.file.size >= PARALLEL_THRESHOLD);
      if (runningBig) break;

      const next = uploadQueue.find((j) => j.status === 'queued');
      if (!next) break;
      if (next.file.size >= PARALLEL_THRESHOLD && activeWorkers > 0) break;

      next.status = 'uploading';
      activeWorkers++;
      acquireWakeLock();
      uploadSingleJob(next).finally(() => {
        activeWorkers--;
        renderClientQueue();
        if (uploadQueue.some((j) => j.status === 'queued')) pumpQueue();
        else if (activeWorkers === 0) releaseWakeLock();
      });
    }
  }

  async function uploadSingleJob(job) {
    renderClientQueue();
    const fingerprint = `${job.subDir}|${job.file.name}|${job.file.size}|${job.file.lastModified}`;
    const wantParallel = job.file.size >= PARALLEL_THRESHOLD;
    let chunkSize = wantParallel ? 8 * 1024 * 1024 : DEFAULT_CHUNK_SIZE;
    let completedRanges = [];
    let parallelSupported = false;
    let maxStreams = MAX_PARALLEL_STREAMS;

    try {
      const init = await api('/api/uploads/init', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          fileName: job.file.name,
          fileSize: job.file.size,
          lastModified: job.file.lastModified,
          fingerprint,
          subDir: job.subDir || '',
          skipExisting: !!job.skipExisting,
          parallel: wantParallel,
          chunkSize,
          source: 'Web UI',
        }),
      });
      if (init.skipped) {
        job.offset = job.file.size; job.skipped = true; job.status = 'done';
        renderClientQueue(); return;
      }
      job.uploadId = init.uploadId;
      job.offset = init.offset || 0;
      job.resumed = !!init.resumed;
      if (init.chunkSize) chunkSize = init.chunkSize;
      completedRanges = init.completedRanges || [];
      parallelSupported = !!init.parallelSupported && wantParallel;
      maxStreams = Math.min(MAX_PARALLEL_STREAMS, init.maxStreams || MAX_PARALLEL_STREAMS);
      job.parallel = parallelSupported;
      renderClientQueue();
    } catch (e) {
      job.status = 'error';
      job.error = e.status === 507 ? `พื้นที่ไดรฟ์ปลายทางไม่พอ! (ว่าง ${fmtBytes(e.data?.freeBytes || 0)})` : e.message;
      renderClientQueue(); return;
    }

    if (parallelSupported && job.file.size > 0) {
      // Build list of missing chunks for parallel upload
      const tasks = [];
      for (let start = 0; start < job.file.size; start += chunkSize) {
        const end = Math.min(start + chunkSize, job.file.size);
        if (!isRangeCovered(completedRanges, start, end)) {
          tasks.push({ start, end });
        }
      }
      let nextIdx = 0;
      let totalSentSession = 0;
      const tStart = performance.now();
      let fatalErr = null;
      job.abortCtrls = [];

      const worker = async () => {
        while (!fatalErr && job.status === 'uploading') {
          const i = nextIdx++;
          if (i >= tasks.length) break;
          const { start, end } = tasks[i];
          const blob = job.file.slice(start, end);
          let ok = false;
          for (let attempt = 1; attempt <= MAX_RETRIES; attempt++) {
            if (job.status !== 'uploading' || fatalErr) return;
            const ctrl = new AbortController();
            job.abortCtrls.push(ctrl);
            try {
              const res = await fetch(`/api/uploads/${job.uploadId}/chunk?offset=${start}&parallel=1`, {
                method: 'PUT',
                headers: withAuthHeaders(),
                body: blob,
                signal: ctrl.signal,
              });
              if (!res.ok) throw new Error(`HTTP ${res.status}`);
              const data = await res.json();
              totalSentSession += (end - start);
              const dt = Math.max(0.05, (performance.now() - tStart) / 1000);
              job.speedBps = totalSentSession / dt;
              job.offset = Math.max(job.offset, data.receivedBytes ?? 0);
              job.retries = 0;
              renderClientQueue();
              ok = true;
              break;
            } catch (err) {
              if (job.status === 'paused') return;
              job.retries = attempt;
              renderClientQueue();
              if (attempt === MAX_RETRIES) {
                fatalErr = err;
                return;
              }
              await new Promise((r) => setTimeout(r, Math.min(5000, attempt * 1000)));
            }
          }
          if (!ok) return;
        }
      };

      const workers = [];
      for (let w = 0; w < Math.min(maxStreams, tasks.length); w++) workers.push(worker());
      await Promise.all(workers);

      if (job.status !== 'uploading') return;
      if (fatalErr) {
        job.status = 'error';
        job.error = `หลุดซ้ำเกิน ${MAX_RETRIES} ครั้ง — กด "ส่งต่อ" เพื่อต่อจากส่วนที่ค้างได้เลย`;
        renderClientQueue();
        return;
      }
    } else {
      // Sequential resumable path for smaller files
      while (job.offset < job.file.size) {
        if (job.status !== 'uploading') return;
        const end = Math.min(job.offset + chunkSize, job.file.size);
        const blob = job.file.slice(job.offset, end);
        const t0 = performance.now();
        const ctrl = new AbortController();
        job.abortCtrls = [ctrl];
        try {
          const res = await fetch(`/api/uploads/${job.uploadId}/chunk?offset=${job.offset}`, {
            method: 'PUT', headers: withAuthHeaders(), body: blob, signal: ctrl.signal,
          });
          if (res.status === 409) {
            const data = await res.json();
            if (typeof data.expectedOffset === 'number') { job.offset = data.expectedOffset; continue; }
          }
          if (!res.ok) throw new Error(`HTTP ${res.status}`);
          const data = await res.json();
          const sent = (data.receivedBytes ?? end) - job.offset;
          const dt = Math.max(0.01, (performance.now() - t0) / 1000);
          job.speedBps = sent / dt; job.offset = data.receivedBytes ?? end; job.retries = 0;
          renderClientQueue();
        } catch {
          if (job.status === 'paused') return;
          job.retries++;
          if (job.retries > MAX_RETRIES) {
            job.status = 'error';
            job.error = `หลุดซ้ำเกิน ${MAX_RETRIES} ครั้ง — กด "ส่งต่อ" เพื่อต่อจาก ${fmtBytes(job.offset)} ได้เลย`;
            renderClientQueue(); return;
          }
          renderClientQueue();
          await new Promise((r) => setTimeout(r, Math.min(5000, job.retries * 1000)));
          try {
            const st = await api(`/api/uploads/${job.uploadId}/status`);
            if (typeof st.receivedBytes === 'number') job.offset = st.receivedBytes;
          } catch {}
        }
      }
    }

    try {
      await api(`/api/uploads/${job.uploadId}/complete`, { method: 'POST' });
      job.status = 'done'; job.offset = job.file.size; job.speedBps = 0;
      renderClientQueue(); loadDrives();
    } catch (e) {
      job.status = 'error'; job.error = 'ปิดไฟล์ไม่สำเร็จ: ' + e.message; renderClientQueue();
    }
  }

  // ===== Fallback Browser Modal =====
  async function openBrowser(mode, startPath) {
    browserMode = mode;
    $('browserTitle').textContent = mode === 'dest' ? 'เลือกโฟลเดอร์ปลายทางบน PC' : 'เลือกไฟล์บน PC เพื่อส่งไปมือถือ';
    $('selectFolderBtn').style.display = mode === 'dest' ? '' : 'none';
    $('browserModal').classList.remove('hidden');
    $('modalDrives').innerHTML = drivesCache.map((dr) =>
      `<button type="button" class="btn sm" data-mroot="${escapeHtml(dr.root)}">${escapeHtml(dr.root.slice(0,2))} (${escapeHtml(dr.fileSystem)}, ว่าง ${fmtBytes(dr.freeBytes)})</button>`
    ).join('');
    $('modalDrives').querySelectorAll('[data-mroot]').forEach((b) => b.addEventListener('click', () => browseTo(b.dataset.mroot)));
    await browseTo(startPath || serverInfo?.destDir || 'C:\\');
  }

  async function browseTo(path) {
    try {
      const data = await api(`/api/browse?path=${encodeURIComponent(path)}&files=${browserMode === 'outbox' ? '1' : '0'}`);
      currentBrowsePath = data.path; currentParentPath = data.parent || '';
      $('manualPathInput').value = data.path; $('upDirBtn').disabled = !currentParentPath;
      $('modalSpaceInfo').textContent = `${data.fileSystem || ''} • ว่าง ${fmtBytes(data.freeBytes)}`;
      const dirs = (data.dirs || []).map((d) => `<button type="button" class="dir-row" data-dir="${escapeHtml(d.path)}"><span>📁 ${escapeHtml(d.name)}</span></button>`);
      const files = (data.files || []).map((f) => `<button type="button" class="dir-row" data-file="${escapeHtml(f.path)}"><span>📄 ${escapeHtml(f.name)}</span><span style="color:var(--muted)">${fmtBytes(f.size)}</span></button>`);
      const all = dirs.concat(files);
      $('browserList').innerHTML = all.length ? all.join('') : '<div class="empty">โฟลเดอร์นี้ว่าง</div>';
      $('browserList').querySelectorAll('[data-dir]').forEach((b) => b.addEventListener('click', () => browseTo(b.dataset.dir)));
      $('browserList').querySelectorAll('[data-file]').forEach((b) => b.addEventListener('click', async () => {
        await api('/api/outbox', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ path: b.dataset.file }) });
        closeModal(); loadOutbox();
      }));
    } catch (e) {
      $('browserList').innerHTML = `<div class="empty status-err">${escapeHtml(e.message)}</div>`;
    }
  }
  function closeModal() { $('browserModal').classList.add('hidden'); }

  function switchDesktopTab(tab) {
    const map = {
      incoming: ['tabIncoming', 'paneIncoming'],
      nearby: ['tabNearby', 'paneNearby'],
      outbox: ['tabOutbox', 'paneOutbox'],
      remote: ['tabRemote', 'paneRemote'],
    };
    Object.entries(map).forEach(([key, [tId, pId]]) => {
      $(tId)?.classList.toggle('active', key === tab);
      $(pId)?.classList.toggle('hidden', key !== tab);
    });
    $('dAddFilesBtn')?.classList.toggle('hidden', tab !== 'outbox');
    $('dScanPeersTopBtn')?.classList.toggle('hidden', tab !== 'nearby');
    if (tab === 'outbox') loadOutbox();
    if (tab === 'nearby') scanNearbyPeers();
    if (tab === 'remote') loadInfoAndDrives();
  }

  async function saveRemoteConfig(payload) {
    const res = await api('/api/config/remote', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    if (serverInfo) {
      serverInfo.remoteEnabled = res.remote.enabled;
      serverInfo.remoteToken = res.remote.token;
      serverInfo.remoteCustomUrl = res.remote.customUrl;
      serverInfo.tunnelAutoStart = !!res.remote.tunnelAutoStart;
      serverInfo.remoteVpnList = res.remoteVpnList || [];
      serverInfo.primaryRemoteVpn = res.primaryRemoteVpn || null;
      serverInfo.remotePairingUrl = res.remotePairingUrl || '';
      renderRemoteUI(serverInfo);
    }
  }

  // ===== Bindings =====
  if (isDesktopApp) {
    $('dPickFolderBtn').addEventListener('click', pickNativeFolder);
    $('dOpenFolderBtn').addEventListener('click', () => api('/api/open-dest', { method: 'POST', body: '{}' }));
    $('dOpenRecycleBinBtn').addEventListener('click', openRecycleBin);
    $('dOutboxRecycleBtn').addEventListener('click', openRecycleBin);
    $('dBannerOpenRecycleBtn').addEventListener('click', openRecycleBin);
    $('dRefreshDrivesBtn').addEventListener('click', () => { loadInfoAndDrives(); refreshRecycleStatus(); });
    $('dAddFilesBtn').addEventListener('click', pickNativeFiles);
    $('dRemoteMini').addEventListener('click', () => switchDesktopTab('remote'));

    $('dScanPeersBtn').addEventListener('click', scanNearbyPeers);
    $('dScanPeersTopBtn').addEventListener('click', scanNearbyPeers);

    $('dRefreshRemoteBtn').addEventListener('click', loadInfoAndDrives);
    $('dStartTunnelBtn').addEventListener('click', async () => {
      renderTunnelUI({ state: 'starting', installed: serverInfo?.tunnel?.installed });
      try {
        const res = await api('/api/tunnel/start', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ autoInstall: true }),
        });
        if (serverInfo) {
          serverInfo.tunnel = res;
          serverInfo.remoteEnabled = true;
          serverInfo.remotePairingUrl = res.remotePairingUrl || '';
          renderRemoteUI(serverInfo);
        }
      } catch (e) {
        renderTunnelUI({ state: 'error', error: e.message, installed: serverInfo?.tunnel?.installed });
      }
    });
    $('dStopTunnelBtn').addEventListener('click', async () => {
      try {
        const res = await api('/api/tunnel/stop', { method: 'POST' });
        if (serverInfo) {
          serverInfo.tunnel = res;
          serverInfo.remotePairingUrl = res.remotePairingUrl || '';
          renderRemoteUI(serverInfo);
        }
      } catch (e) {
        alert('ปิด Tunnel ไม่สำเร็จ: ' + e.message);
      }
    });
    $('dCopyTunnelUrlBtn').addEventListener('click', () => {
      const txt = serverInfo?.remotePairingUrl || $('dTunnelLiveUrl').textContent;
      if (txt && txt.startsWith('http')) {
        navigator.clipboard?.writeText(txt);
        $('dCopyTunnelUrlBtn').textContent = 'คัดลอกแล้ว ✓';
        setTimeout(() => ($('dCopyTunnelUrlBtn').textContent = 'คัดลอกลิงก์พร้อม Token'), 1500);
      }
    });
    $('dRemoteEnabledCb').addEventListener('change', (e) => {
      saveRemoteConfig({ enabled: !!e.target.checked });
    });
    $('dTunnelAutoStartCb')?.addEventListener('change', (e) => {
      saveRemoteConfig({ tunnelAutoStart: !!e.target.checked });
    });
    $('dSaveRemoteBtn').addEventListener('click', async () => {
      await saveRemoteConfig({ customUrl: $('dRemoteCustomUrlInput').value });
      $('dSaveRemoteBtn').textContent = 'บันทึกแล้ว ✓';
      setTimeout(() => ($('dSaveRemoteBtn').textContent = 'บันทึก'), 1200);
    });
    $('dRegenTokenBtn').addEventListener('click', () => {
      if (!confirm('สุ่ม Remote Token ใหม่? อุปกรณ์ที่จับคู่ไว้ก่อนหน้าจะต้องอัปเดต Token ใหม่')) return;
      saveRemoteConfig({ regenerateToken: true });
    });
    $('dCopyTokenBtn').addEventListener('click', () => {
      navigator.clipboard?.writeText($('dRemoteTokenCode').textContent);
      $('dCopyTokenBtn').textContent = 'คัดลอกแล้ว ✓';
      setTimeout(() => ($('dCopyTokenBtn').textContent = 'คัดลอก'), 1200);
    });
    $('dCopyPairUrlBtn').addEventListener('click', () => {
      const txt = $('dRemotePairUrl').textContent;
      if (txt && txt.startsWith('http')) {
        navigator.clipboard?.writeText(txt);
        $('dCopyPairUrlBtn').textContent = 'คัดลอกแล้ว ✓';
        setTimeout(() => ($('dCopyPairUrlBtn').textContent = 'คัดลอกลิงก์จับคู่'), 1500);
      }
    });

    $('dDeleteAfterSendCb').addEventListener('change', (e) => {
      const checked = !!e.target.checked;
      saveOutboxSettings({ deleteAfterSend: checked, allowPermanentFallback: checked ? outboxSettings.allowPermanentFallback : false });
    });
    $('dToggleFilterBtn').addEventListener('click', () => $('dFilterPanel').classList.toggle('hidden'));
    $('dSaveFilterBtn').addEventListener('click', async () => {
      await saveOutboxSettings({
        filter: {
          excludeExtensions: parseCsvList($('fExcludeExt').value),
          includeExtensions: parseCsvList($('fIncludeExt').value),
          excludeKeywords: parseCsvList($('fExcludeKw').value),
          minSizeMB: Math.max(0, parseInt($('fMinSizeMb').value || '0', 10) || 0),
        },
      });
      $('dSaveFilterBtn').textContent = 'บันทึกแล้ว ✓';
      setTimeout(() => ($('dSaveFilterBtn').textContent = 'บันทึกฟิลเตอร์'), 1200);
    });
    $('dAcceptPermRiskBtn').addEventListener('click', () => {
      if (!confirm('⚠️ คำเตือนความเสี่ยง:\nไฟล์ที่ถังขยะ Windows ไม่พอรองรับ (หรืออยู่บนไดรฟ์ USB/exFAT ที่ไม่มีถังขยะ) จะถูก "ลบถาวร" ทันทีหลังส่งไปมือถือและตรวจสอบ SHA-256 ผ่าน 100%\n\nคุณยอมรับความเสี่ยงนี้หรือไม่?')) return;
      saveOutboxSettings({ allowPermanentFallback: true });
    });
    $('dRevokePermRiskBtn').addEventListener('click', () => saveOutboxSettings({ allowPermanentFallback: false }));

    $('tabIncoming').addEventListener('click', () => switchDesktopTab('incoming'));
    $('tabNearby').addEventListener('click', () => switchDesktopTab('nearby'));
    $('tabOutbox').addEventListener('click', () => switchDesktopTab('outbox'));
    $('tabRemote').addEventListener('click', () => switchDesktopTab('remote'));
  } else {
    $('fileInput').addEventListener('change', (e) => { if (e.target.files?.length) enqueueFiles(e.target.files, false); e.target.value = ''; });
    $('folderInput').addEventListener('change', (e) => { if (e.target.files?.length) enqueueFiles(e.target.files, true); e.target.value = ''; });
    $('pickFolderUploadBtn').addEventListener('click', () => $('folderInput').click());
    const dz = $('dropzone');
    ['dragenter', 'dragover'].forEach((ev) => dz.addEventListener(ev, (e) => { e.preventDefault(); dz.classList.add('dragover'); }));
    ['dragleave', 'drop'].forEach((ev) => dz.addEventListener(ev, (e) => { e.preventDefault(); dz.classList.remove('dragover'); }));
    dz.addEventListener('drop', (e) => { if (e.dataTransfer?.files?.length) enqueueFiles(e.dataTransfer.files); });
    $('copyUrlBtn').addEventListener('click', () => {
      navigator.clipboard?.writeText($('lanUrl').textContent);
      $('copyUrlBtn').textContent = 'คัดลอกแล้ว ✓';
      setTimeout(() => ($('copyUrlBtn').textContent = 'คัดลอก'), 1500);
    });
    $('openExplorerBtn').addEventListener('click', () => api('/api/open-dest', { method: 'POST', body: '{}' }));
    $('browseDestBtn').addEventListener('click', () => openBrowser('dest', serverInfo?.destDir));
    $('refreshDrivesBtn').addEventListener('click', loadInfoAndDrives);
    $('addOutboxBtn').addEventListener('click', () => openBrowser('outbox', serverInfo?.destDir));
    $('submitRemoteTokenBtn').addEventListener('click', async () => {
      const val = $('remoteTokenInput').value.trim();
      if (!val) return;
      remoteToken = val;
      sessionStorage.setItem('lanbeam_remote_token', remoteToken);
      try {
        await api('/api/info');
        $('tokenModal').classList.add('hidden');
        loadInfoAndDrives();
        connectSSE();
      } catch (e) {
        $('remoteTokenError').textContent = `ไม่ถูกต้อง: ${e.message}`;
      }
    });
  }

  $('closeModalBtn').addEventListener('click', closeModal);
  $('cancelModalBtn').addEventListener('click', closeModal);
  $('upDirBtn').addEventListener('click', () => { if (currentParentPath) browseTo(currentParentPath); });
  $('goDirBtn').addEventListener('click', () => browseTo($('manualPathInput').value));
  $('selectFolderBtn').addEventListener('click', async () => {
    try {
      const res = await api('/api/config/dest', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ destDir: $('manualPathInput').value || currentBrowsePath }) });
      serverInfo.destDir = res.destDir;
      updateDestDisplay(res.destDir, res.destFs, res.destFreeBytes, res.destTotalBytes);
      closeModal(); loadDrives();
    } catch (e) { alert('ตั้งโฟลเดอร์ไม่สำเร็จ: ' + e.message); }
  });

  loadInfoAndDrives();
  connectSSE();
})();
