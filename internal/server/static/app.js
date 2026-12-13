(() => {
  const CHUNK_SIZE = 4 * 1024 * 1024;
  const MAX_RETRIES = 15;
  const isDesktopApp = new URLSearchParams(window.location.search).get('app') === '1';

  let serverInfo = null;
  let drivesCache = [];
  let serverTransfersMap = new Map();
  let browserMode = 'dest';
  let currentBrowsePath = '';
  let currentParentPath = '';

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
    return String(s).replace(/[&<>"']/g, (c) => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  }

  async function api(url, opts = {}) {
    const res = await fetch(url, opts);
    const text = await res.text();
    let data = {};
    try { data = text ? JSON.parse(text) : {}; } catch {}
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

  async function loadInfoAndDrives() {
    try {
      serverInfo = await api('/api/info');
      const qrSrc = `/api/qr.png?t=${Date.now()}`;
      if (isDesktopApp) {
        $('dSub').textContent = `${serverInfo.deviceName} • ${serverInfo.ip}:${serverInfo.port}`;
        $('dLanUrl').textContent = serverInfo.url;
        $('dQrImg').src = qrSrc;
      } else {
        $('deviceSubtitle').textContent = `${serverInfo.deviceName} • ${serverInfo.ip}:${serverInfo.port}`;
        $('lanUrl').textContent = serverInfo.url;
        $('udpBadge').textContent = `UDP :${serverInfo.discoveryPort}`;
        $('qrImg').src = qrSrc;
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

  // ===== SSE Live Transfers =====
  function connectSSE() {
    const es = new EventSource('/api/events');
    es.onopen = () => {
      if (isDesktopApp) $('dStatusText').textContent = 'พร้อมรับไฟล์ (IPv4 Live)';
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
        ? `<div class="empty-hero"><div class="empty-ico">📡</div><div class="empty-title">พร้อมรับไฟล์จากมือถือผ่าน Wi-Fi (IPv4)</div><div class="empty-desc">เปิดแอป <b>LanBeam</b> หรือกด <b>แชร์ → LanBeam</b> จากแอป Files / Gallery บนมือถือได้เลย</div></div>`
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
      const openBtn = (t.status === 'completed' && canOpenLocal && t.finalPath)
        ? `<button class="btn sm" data-open="${escapeHtml(t.finalPath)}">แสดงในโฟลเดอร์</button>` : '';
      const cancelBtn = (t.status === 'receiving')
        ? `<button class="btn sm danger" data-cancel="${escapeHtml(t.id)}">ยกเลิก</button>` : '';
      return `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">${escapeHtml(t.fileName)} ${resumedBadge}</div>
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

  // ===== Outbox =====
  async function loadOutbox() {
    try {
      const data = await api('/api/outbox');
      const items = data.items || [];
      if (isDesktopApp) $('dOutboxCount').textContent = String(items.length);
      const el = isDesktopApp ? $('dOutboxList') : $('outboxList');
      if (!items.length) {
        el.innerHTML = isDesktopApp
          ? `<div class="empty-hero"><div class="empty-ico">📲</div><div class="empty-title">ยังไม่มีไฟล์ในรายการส่งไปมือถือ</div><div class="empty-desc">กดปุ่ม <b>+ เลือกไฟล์จาก PC</b> ด้านบน แล้วเปิดหน้าเว็บจากมือถือเพื่อดาวน์โหลด</div></div>`
          : '<div class="empty">ยังไม่มีไฟล์ในกล่องส่งออก</div>';
        return;
      }
      const canRemove = isDesktopApp || serverInfo?.isLocalClient;
      el.innerHTML = items.map((it) => `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">📄 ${escapeHtml(it.name)}</div>
            <div class="tx-actions">
              ${!isDesktopApp ? `<a class="btn sm primary" href="/api/outbox/${encodeURIComponent(it.id)}" download="${escapeHtml(it.name)}">ดาวน์โหลด</a>` : ''}
              ${canRemove ? `<button class="btn sm danger" data-rm-outbox="${escapeHtml(it.id)}">นำออก</button>` : ''}
            </div>
          </div>
          <div class="tx-meta"><span>${fmtBytes(it.size)}</span></div>
        </div>`).join('');

      el.querySelectorAll('[data-rm-outbox]').forEach((b) => {
        b.addEventListener('click', async () => {
          await api(`/api/outbox/${b.dataset.rmOutbox}`, { method: 'DELETE' });
          loadOutbox();
        });
      });
    } catch {}
  }

  // ===== Mobile Web Resumable Uploader =====
  const uploadQueue = [];
  let isUploading = false;
  let wakeLock = null;

  async function acquireWakeLock() {
    try { if ('wakeLock' in navigator && !wakeLock) wakeLock = await navigator.wakeLock.request('screen'); } catch {}
  }
  function releaseWakeLock() {
    try { if (wakeLock) { wakeLock.release(); wakeLock = null; } } catch {}
  }

  function enqueueFiles(fileList, fromFolder = false) {
    for (const file of fileList) {
      let subDir = '';
      if (file.webkitRelativePath) {
        const parts = file.webkitRelativePath.split('/');
        if (parts.length > 1) subDir = parts.slice(0, -1).join('/');
      }
      uploadQueue.push({
        localId: Math.random().toString(36).slice(2, 10),
        file, subDir, skipExisting: fromFolder || !!subDir,
        uploadId: null, offset: 0, status: 'queued',
        resumed: false, skipped: false, retries: 0, speedBps: 0, error: '', abortCtrl: null,
      });
    }
    renderClientQueue();
    processQueue();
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
    // Render active/error/queued first + latest completed (cap 50 DOM nodes for 1000+ file batches)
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
      return `
        <div class="tx-item">
          <div class="tx-top">
            <div class="tx-name">${escapeHtml(displayName)} ${j.resumed ? '<span class="badge info">Resumed</span>' : ''}</div>
            <div class="tx-actions">${actions}</div>
          </div>
          <div class="progress"><span class="${barCls}" style="width:${pct.toFixed(1)}%"></span></div>
          <div class="tx-meta"><span>${fmtBytes(j.offset)} / ${fmtBytes(j.file.size)}</span><span>${st}</span></div>
        </div>`;
    }).join('');

    el.querySelectorAll('[data-pause]').forEach((b) => b.addEventListener('click', () => {
      const j = uploadQueue.find((x) => x.localId === b.dataset.pause);
      if (j) { j.status = 'paused'; j.abortCtrl?.abort(); renderClientQueue(); }
    }));
    el.querySelectorAll('[data-resume]').forEach((b) => b.addEventListener('click', () => {
      const j = uploadQueue.find((x) => x.localId === b.dataset.resume);
      if (j) { j.status = 'queued'; j.error = ''; j.retries = 0; renderClientQueue(); processQueue(); }
    }));
    el.querySelectorAll('[data-drop]').forEach((b) => b.addEventListener('click', () => {
      const idx = uploadQueue.findIndex((x) => x.localId === b.dataset.drop);
      if (idx >= 0) {
        const j = uploadQueue[idx];
        j.status = 'paused'; j.abortCtrl?.abort();
        if (j.uploadId) api(`/api/uploads/${j.uploadId}`, { method: 'DELETE' }).catch(() => {});
        uploadQueue.splice(idx, 1); renderClientQueue();
      }
    }));
  }

  async function processQueue() {
    if (isUploading) return;
    const next = uploadQueue.find((j) => j.status === 'queued');
    if (!next) { releaseWakeLock(); return; }
    isUploading = true;
    await acquireWakeLock();
    try { await uploadSingleJob(next); } finally {
      isUploading = false;
      renderClientQueue();
      if (uploadQueue.some((j) => j.status === 'queued')) processQueue();
      else releaseWakeLock();
    }
  }

  async function uploadSingleJob(job) {
    job.status = 'uploading'; renderClientQueue();
    const fingerprint = `${job.subDir}|${job.file.name}|${job.file.size}|${job.file.lastModified}`;
    let chunkSize = CHUNK_SIZE;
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
          source: 'Web UI',
        }),
      });
      if (init.skipped) {
        job.offset = job.file.size;
        job.skipped = true;
        job.status = 'done';
        renderClientQueue();
        return;
      }
      job.uploadId = init.uploadId; job.offset = init.offset || 0; job.resumed = !!init.resumed;
      if (init.chunkSize) chunkSize = init.chunkSize;
      renderClientQueue();
    } catch (e) {
      job.status = 'error';
      job.error = e.status === 507 ? `พื้นที่ไดรฟ์ปลายทางไม่พอ! (ว่าง ${fmtBytes(e.data?.freeBytes || 0)})` : e.message;
      renderClientQueue(); return;
    }

    while (job.offset < job.file.size) {
      if (job.status !== 'uploading') return;
      const end = Math.min(job.offset + chunkSize, job.file.size);
      const blob = job.file.slice(job.offset, end);
      const t0 = performance.now();
      job.abortCtrl = new AbortController();
      try {
        const res = await fetch(`/api/uploads/${job.uploadId}/chunk?offset=${job.offset}`, { method: 'PUT', body: blob, signal: job.abortCtrl.signal });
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
      } catch (e) {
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
    try {
      await api(`/api/uploads/${job.uploadId}/complete`, { method: 'POST' });
      job.status = 'done'; job.speedBps = 0; renderClientQueue(); loadDrives();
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

  // ===== Bindings =====
  if (isDesktopApp) {
    $('dPickFolderBtn').addEventListener('click', pickNativeFolder);
    $('dOpenFolderBtn').addEventListener('click', () => api('/api/open-dest', { method: 'POST', body: '{}' }));
    $('dRefreshDrivesBtn').addEventListener('click', loadInfoAndDrives);
    $('dAddFilesBtn').addEventListener('click', pickNativeFiles);

    $('tabIncoming').addEventListener('click', () => {
      $('tabIncoming').classList.add('active'); $('tabOutbox').classList.remove('active');
      $('paneIncoming').classList.remove('hidden'); $('paneOutbox').classList.add('hidden');
      $('dAddFilesBtn').classList.add('hidden');
    });
    $('tabOutbox').addEventListener('click', () => {
      $('tabOutbox').classList.add('active'); $('tabIncoming').classList.remove('active');
      $('paneOutbox').classList.remove('hidden'); $('paneIncoming').classList.add('hidden');
      $('dAddFilesBtn').classList.remove('hidden');
      loadOutbox();
    });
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
