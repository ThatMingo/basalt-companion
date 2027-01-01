// Core LAN API, live polling, native EventSource SSE, hardware strip, and native <dialog> prompts.
window.BC = (() => {
  const $ = (id) => document.getElementById(id);
  const esc = (s) => String(s ?? '')
    .replaceAll('&', '&amp;').replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;').replaceAll('"', '&quot;').replaceAll("'", '&#39;');

  const fmtBytes = (b) => {
    if (!Number.isFinite(b) || b <= 0) return '0 B';
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let i = 0, v = b;
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return (v >= 100 ? v.toFixed(0) : v >= 10 ? v.toFixed(1) : v.toFixed(2)) + ' ' + units[i];
  };
  const fmtGiB = (bytes) => {
    const g = bytes / (1024 ** 3);
    if (!Number.isFinite(g) || g <= 0) return '0';
    return g >= 100 ? g.toFixed(0) : g.toFixed(1);
  };
  const fmtTokens = (n) => (n && n > 0 ? Number(n).toLocaleString('en-US') : '—');
  const clock = () => new Date().toLocaleTimeString('en-GB');

  const state = {
    view: 'models',
    overview: null,
    hardware: null,
    configData: null,
    releasesData: null,
    companionData: null,
    loadedOnly: false,
    liveEnabled: true,
    pollTimer: null,
    logSource: null,
    logLines: [],
    logFilter: 'all',
    logSearch: '',
    jobSource: null,
    activeJobId: null,
  };

  function showNotice(msg, isErr = false) {
    const el = $('notice');
    if (!msg) {
      el.hidden = true;
      el.textContent = '';
      el.classList.remove('err');
      return;
    }
    el.textContent = msg;
    el.classList.toggle('err', !!isErr);
    el.hidden = false;
  }

  async function api(path, opts = {}) {
    const headers = { ...(opts.headers || {}) };
    let body = opts.body;
    if (body && typeof body === 'object') {
      headers['Content-Type'] = 'application/json';
      body = JSON.stringify(body);
    }
    const resp = await fetch('/api/' + path, {
      method: opts.method || (body ? 'POST' : 'GET'),
      headers,
      body,
      signal: opts.signal,
    });
    if (resp.status === 204) return null;
    const text = await resp.text();
    let parsed = null;
    try { parsed = text ? JSON.parse(text) : null; } catch { /* plain text */ }
    if (!resp.ok) {
      const errMsg = (parsed && parsed.error) ? parsed.error : (text.trim() || `HTTP ${resp.status}`);
      const err = new Error(errMsg);
      err.payload = parsed;
      err.status = resp.status;
      throw err;
    }
    return parsed;
  }

  // Native <dialog> confirmation with optional extra checkbox (e.g. "Also delete conversation cache").
  function confirmAction({ title, details, paths = [], warnings = [], okLabel = 'Confirm', danger = false, extraCheck = null }) {
    return new Promise((resolve) => {
      const dlg = $('confirm-dialog');
      $('confirm-title').textContent = title || 'Confirm';
      $('confirm-details').textContent = details || '';

      const warnList = $('confirm-warnings');
      if (warnings.length) {
        warnList.innerHTML = warnings.map((w) => `<li>${esc(w)}</li>`).join('');
        warnList.hidden = false;
      } else {
        warnList.hidden = true;
        warnList.innerHTML = '';
      }

      const pathsWrap = $('confirm-paths-wrap');
      if (paths.length) {
        $('confirm-paths').textContent = paths.join('\n');
        pathsWrap.hidden = false;
      } else {
        pathsWrap.hidden = true;
        $('confirm-paths').textContent = '';
      }

      const extraWrap = $('confirm-extra-wrap');
      const extraBox = $('confirm-extra-check');
      if (extraCheck) {
        $('confirm-extra-label').textContent = extraCheck.label;
        extraBox.checked = !!extraCheck.defaultChecked;
        extraWrap.hidden = false;
      } else {
        extraWrap.hidden = true;
        extraBox.checked = false;
      }

      const okBtn = $('confirm-ok');
      okBtn.textContent = okLabel;
      okBtn.className = danger ? 'btn danger solid' : 'btn';

      dlg.returnValue = '';
      const onClose = () => {
        const confirmed = dlg.returnValue === 'confirm';
        const checked = extraBox.checked;
        dlg.returnValue = '';
        dlg.removeEventListener('close', onClose);
        resolve(confirmed ? { ok: true, extraChecked: checked } : null);
      };
      dlg.addEventListener('close', onClose);
      dlg.showModal();
    });
  }

  function scheduleNextPoll() {
    clearTimeout(state.pollTimer);
    if (!state.liveEnabled || document.visibilityState !== 'visible') return;
    const h = state.overview?.basalt?.health;
    const loading = !!h?.loading;
    const activeJobs = (state.overview?.jobs || []).some((j) => j.status === 'running');
    const delay = loading ? 2000 : activeJobs ? 4000 : 10000;
    state.pollTimer = setTimeout(async () => {
      if (document.visibilityState !== 'visible' || !state.liveEnabled) return;
      await refreshOverview(true);
      if (!loading) await refreshHardware();
      scheduleNextPoll();
    }, delay);
  }

  async function refreshAll() {
    $('btn-refresh').disabled = true;
    const fast = refreshOverview(false);
    const slow = refreshHardware();
    try { await fast; } finally { $('btn-refresh').disabled = false; }
    await slow;
    scheduleNextPoll();
  }

  async function refreshOverview(silent = false) {
    try {
      const ov = await api('overview');
      state.overview = ov;
      if (ov.companion) state.companionData = ov.companion;
      renderHeaderAndStrip();
      window.BCViews?.renderAll();
      $('stamp').textContent = 'Updated ' + clock();
      if (!silent) {
        if (ov.warnings && ov.warnings.length) showNotice(ov.warnings.join('\n'), false);
        else showNotice('');
      } else if (ov.warnings && ov.warnings.length && $('notice').hidden) {
        showNotice(ov.warnings.join('\n'), false);
      }
    } catch (err) {
      if (!silent) showNotice('Overview refresh failed: ' + err.message, true);
    }
  }

  async function refreshHardware() {
    try {
      const hw = await api('hardware');
      state.hardware = hw;
      renderHardwareStrip();
      window.BCViews?.renderModels();
      window.BCViews?.renderCacheBreakdown();
    } catch { /* non-fatal */ }
  }

  function formatHostForURL(host) {
    if (host.includes(':') && !host.startsWith('[')) return `[${host}]`;
    return host;
  }

  function renderHeaderAndStrip() {
    const ov = state.overview;
    if (!ov) return;

    const verEl = $('top-ver');
    const tag = ov.install?.current_tag || ov.basalt?.status?.engine || ov.install?.engine_version || '';
    if (tag) {
      verEl.textContent = tag;
      verEl.title = ov.install?.engine_version || tag;
      verEl.hidden = false;
    } else {
      verEl.hidden = true;
    }

    // Basalt-Ada built-in UI link
    const link = $('console-link');
    const c = ov.console || {};
    if (c.no_ui) {
      link.hidden = true;
    } else {
      const targetPort = c.web_port || c.port || 8080;
      let targetHost = c.web_host || c.host || '';
      if (!targetHost || targetHost === '0.0.0.0' || targetHost === '::' || targetHost === '127.0.0.1') {
        targetHost = window.location.hostname || '127.0.0.1';
      }
      link.href = `http://${formatHostForURL(targetHost)}:${targetPort}/`;
      link.hidden = false;
    }

    // Engine strip cell
    const eng = ov.engine || {};
    const h = ov.basalt?.health;
    const st = ov.basalt?.status;
    const active = eng.active === 'active';
    const statusEl = $('strip-engine-state');
    statusEl.textContent = active
      ? (h?.loading ? `Loading${h.percent != null ? ' ' + Math.round(h.percent) + '%' : '…'}` : 'Running')
      : (eng.active || 'Unknown');
    statusEl.className = 'status ' + (active ? (h?.loading ? 'warn' : 'ok') : (eng.active === 'failed' ? 'err' : ''));

    const detail = [];
    if (st?.model && st?.loaded) detail.push(st.model);
    else if (h?.model && h?.loaded) detail.push(h.model);
    else if (h && !h.loaded && !h.loading) detail.push('Unloaded');
    else if (eng.unit) detail.push(eng.unit);
    const detailText = detail.join(' · ') || '—';
    $('strip-engine-detail').textContent = detailText;
    $('strip-engine-detail').title = detailText;

    // Last-request performance snippet from /v1/status.last_timings
    const perfEl = $('strip-engine-perf');
    const t = st?.last_timings;
    if (t && t.predicted_per_second > 0) {
      const parts = [`${t.predicted_per_second.toFixed(1)} t/s gen`];
      if (t.prompt_per_second > 0) parts.push(`${Math.round(t.prompt_per_second)} t/s pp`);
      if (t.draft_n > 0) parts.push(`draft ${Math.round((t.draft_n_accepted / t.draft_n) * 100)}%`);
      perfEl.textContent = parts.join(' · ');
      perfEl.hidden = false;
    } else {
      perfEl.hidden = true;
    }

    // Live model load progress bar
    const loadWrap = $('strip-load-wrap');
    if (h?.loading) {
      const pct = h.percent != null ? Math.max(2, Math.min(100, h.percent)) : 20;
      $('strip-load-bar').style.width = pct + '%';
      $('strip-load-text').textContent = h.message || (h.percent != null ? `${Math.round(h.percent)}% loaded` : 'Loading weights…');
      loadWrap.hidden = false;
    } else {
      loadWrap.hidden = true;
    }

    $('btn-eng-start').disabled = active;
    $('btn-eng-restart').disabled = !active;
    $('btn-eng-stop').disabled = !active;

    // Fast GPU/RAM paint from /v1/status.machine if hardware probe hasn't landed yet
    if (!state.hardware && st?.machine) {
      const m = st.machine;
      if (m.gpu) {
        const usedG = (m.gpu.used_mib / 1024).toFixed(1);
        const totG = (m.gpu.total_mib / 1024).toFixed(1);
        const pct = m.gpu.total_mib > 0 ? Math.min(100, (m.gpu.used_mib / m.gpu.total_mib) * 100) : 0;
        $('strip-gpu-meta').textContent = `${Math.round(m.gpu.temp_c)}°C · ${Math.round(m.gpu.util_pct)}% · ${Math.round(m.gpu.power_w)}W`;
        $('strip-vram-text').innerHTML = `${usedG} <span class="u">/ ${totG} GiB</span>`;
        $('strip-vram-bar').style.width = pct + '%';
        $('strip-gpu-name').textContent = m.gpu.name.replace(/^NVIDIA\s+/i, '').replace(/^GeForce\s+/i, '');
      }
      if (m.ram && m.ram.total_gib > 0) {
        const pct = Math.min(100, (m.ram.used_gib / m.ram.total_gib) * 100);
        const availG = Math.max(0, m.ram.total_gib - m.ram.used_gib);
        $('strip-ram-text').innerHTML = `${m.ram.used_gib.toFixed(1)} <span class="u">/ ${m.ram.total_gib.toFixed(1)} GiB</span>`;
        $('strip-ram-pct').textContent = `${Math.round(pct)}%`;
        $('strip-ram-bar').style.width = pct + '%';
        $('strip-ram-sub').textContent = `${availG.toFixed(1)} GiB available`;
      }
    }

    renderJobsTray(ov.jobs || []);
  }

  function renderHardwareStrip() {
    const hw = state.hardware;
    if (!hw) return;

    const gpuBody = $('strip-gpu-body');
    if (hw.gpus && hw.gpus.length === 1) {
      const g = hw.gpus[0];
      const shortName = g.name.replace(/^NVIDIA\s+/i, '').replace(/^GeForce\s+/i, '');
      const usedG = (g.mem_used_mib / 1024).toFixed(1);
      const totG = (g.mem_total_mib / 1024).toFixed(1);
      const pct = g.mem_total_mib > 0 ? Math.min(100, (g.mem_used_mib / g.mem_total_mib) * 100) : 0;
      $('strip-gpu-meta').textContent = `${Math.round(g.temp_c)}°C · ${Math.round(g.util_pct)}% · ${Math.round(g.power_w)}W`;
      gpuBody.innerHTML = `
        <div class="strip-val">${usedG} <span class="u">/ ${totG} GiB</span></div>
        <div class="bar4"><i class="vram" style="width:${pct}%"></i></div>
        <div class="mono-meta strip-sub">${esc(shortName)}</div>`;
    } else if (hw.gpus && hw.gpus.length > 1) {
      $('strip-gpu-meta').textContent = `${hw.gpus.length} GPUs`;
      gpuBody.innerHTML = hw.gpus.map((g) => {
        const shortName = g.name.replace(/^NVIDIA\s+/i, '').replace(/^GeForce\s+/i, '');
        const pct = g.mem_total_mib > 0 ? Math.min(100, (g.mem_used_mib / g.mem_total_mib) * 100) : 0;
        return `<div class="gpu-mini">
          <div class="strip-head"><span class="mono-meta">GPU ${g.index} · ${esc(shortName)}</span>
          <span class="mono-meta">${Math.round(g.temp_c)}°C · ${(g.mem_used_mib / 1024).toFixed(1)}/${(g.mem_total_mib / 1024).toFixed(1)}G</span></div>
          <div class="bar4"><i class="vram" style="width:${pct}%"></i></div>
        </div>`;
      }).join('');
    } else {
      $('strip-gpu-meta').textContent = hw.gpu_error ? 'nvidia-smi unavailable' : '—';
      gpuBody.innerHTML = '<div class="strip-val">Unavailable</div>';
    }

    if (hw.ram && hw.ram.total_kib > 0) {
      const usedG = (hw.ram.used_kib / 1048576).toFixed(1);
      const totG = (hw.ram.total_kib / 1048576).toFixed(1);
      const availG = Math.max(0, (hw.ram.total_kib - hw.ram.used_kib) / 1048576).toFixed(1);
      const pct = Math.min(100, (hw.ram.used_kib / hw.ram.total_kib) * 100);
      $('strip-ram-text').innerHTML = `${usedG} <span class="u">/ ${totG} GiB</span>`;
      $('strip-ram-pct').textContent = `${Math.round(pct)}%`;
      const ramBar = $('strip-ram-bar');
      ramBar.style.width = pct + '%';
      ramBar.className = pct >= 95 ? 'err' : pct >= 88 ? 'warn' : '';
      $('strip-ram-sub').textContent = `${availG} GiB available`;
    } else {
      $('strip-ram-text').textContent = 'Unavailable';
      $('strip-ram-pct').textContent = '—';
      $('strip-ram-sub').textContent = '—';
    }

    if (hw.disk && hw.disk.total_bytes > 0) {
      const pct = Math.min(100, (hw.disk.used_bytes / hw.disk.total_bytes) * 100);
      const usedGiB = fmtGiB(hw.disk.used_bytes);
      const totalGiB = fmtGiB(hw.disk.total_bytes);
      $('strip-disk-free').textContent = `${fmtBytes(hw.disk.available_bytes)} free`;
      $('strip-disk-text').innerHTML = `${usedGiB} <span class="u">/ ${totalGiB} GiB</span>`;
      const diskBar = $('strip-disk-bar');
      diskBar.style.width = pct + '%';
      diskBar.className = pct >= 95 ? 'err' : pct >= 85 ? 'warn' : '';
      $('strip-cache-text').textContent = `Models ${fmtBytes(hw.models_total_bytes || 0)} · Cache ${fmtBytes(hw.cache_total_bytes || 0)}`;
    }
  }

  function renderJobsTray(jobs) {
    const tray = $('jobs-tray');
    if (!jobs || !jobs.length) {
      tray.hidden = true;
      return;
    }
    tray.hidden = false;
    const running = jobs.filter((j) => j.status === 'running').length;
    $('jobs-count').textContent = running ? `${running} running · ${jobs.length} total` : `${jobs.length} recent`;
    $('jobs-list').innerHTML = jobs.slice(0, 8).map((j) => {
      const cls = j.status === 'done' ? 'ok' : j.status === 'running' ? 'accent' : j.status === 'cancelled' ? 'warn' : 'err';
      let addBtn = '';
      if (j.status === 'done' && j.result) {
        const outPath = j.result.out_path || (Array.isArray(j.result.paths) && j.result.paths.find((p) => p.endsWith('.basalt')));
        const localPack = outPath ? (state.overview?.packs || []).find((p) => p.path === outPath) : null;
        if (localPack && !localPack.configured) {
          addBtn = `<button type="button" class="btn xs" data-job-add-cfg="${esc(outPath)}">Add to Config</button>`;
        }
      }
      return `<div class="list-row">
        <div class="list-row-main">
          <div class="list-row-title">${esc(j.title)} <span class="mono-meta">${esc(j.kind)} · ${esc(j.id)}</span></div>
        </div>
        <div class="list-row-right">
          <span class="status ${cls}">${esc(j.status)}</span>
          ${addBtn}
          <button type="button" class="btn q xs" data-job-watch="${esc(j.id)}">Logs</button>
          ${j.status === 'running' ? `<button type="button" class="btn danger xs" data-job-cancel="${esc(j.id)}">Cancel</button>` : ''}
        </div>
      </div>`;
    }).join('');
  }

  function stopJobStream() {
    if (state.jobSource) { state.jobSource.close(); state.jobSource = null; }
    state.activeJobId = null;
  }

  function watchJob(id) {
    stopJobStream();
    state.activeJobId = id;
    $('job-stream-wrap').hidden = false;
    $('job-log').textContent = '';
    $('job-stream-title').textContent = `Job ${id} · streaming…`;
    $('btn-job-cancel').hidden = false;

    const es = new EventSource(`/api/jobs/${encodeURIComponent(id)}/events`);
    state.jobSource = es;
    es.onmessage = (e) => {
      try {
        const ev = JSON.parse(e.data);
        if (ev.type === 'line' && ev.line) {
          const box = $('job-log');
          const atBottom = box.scrollHeight - box.scrollTop - box.clientHeight < 32;
          const span = document.createElement('span');
          const lvl = logLevel(ev.line);
          span.className = 'log-line' + (lvl ? ' ' + lvl : '');
          span.textContent = ev.line;
          box.appendChild(span);
          if (atBottom) box.scrollTop = box.scrollHeight;
        } else if (ev.type === 'state' && ev.snapshot) {
          const s = ev.snapshot;
          $('job-stream-title').textContent = `${s.title} · ${s.status}`;
          $('btn-job-cancel').hidden = s.status !== 'running';
          if (s.status !== 'running') {
            es.close();
            state.jobSource = null;
            refreshOverview(false);
            refreshHardware();
          }
        }
      } catch { /* ignore */ }
    };
    es.onerror = () => {
      if (state.jobSource === es) {
        es.close();
        state.jobSource = null;
      }
    };
  }

  function stopLogStream() {
    if (state.logSource) { state.logSource.close(); state.logSource = null; }
    const btn = $('btn-log-toggle');
    if (btn) btn.textContent = 'Connect';
  }

  function logLevel(line) {
    if (/(?:\[error\]|\b(?:error|err|fatal|crit|critical|panic|traceback|exception|oom)\b|\bfailed\b|\bfailure\b|\bkilled\b)/i.test(line)) {
      return 'err';
    }
    if (/(?:\[warn(?:ing)?\]|\b(?:warn|warning)\b)/i.test(line)) {
      return 'warn';
    }
    return '';
  }

  let logRenderPending = false;
  let logPendingForceBottom = false;
  function scheduleLogRender(forceBottom = false) {
    if (forceBottom) logPendingForceBottom = true;
    if (logRenderPending) return;
    logRenderPending = true;
    requestAnimationFrame(() => {
      const fb = logPendingForceBottom;
      logRenderPending = false;
      logPendingForceBottom = false;
      renderLogLines(fb);
    });
  }

  function renderLogLines(forceBottom = false) {
    const box = $('engine-log');
    const atBottom = forceBottom || (box.scrollHeight - box.scrollTop - box.clientHeight < 32);
    let lines = state.logLines;
    if (state.logFilter === 'warn') {
      lines = lines.filter((l) => logLevel(l) !== '');
    }
    if (state.logSearch) {
      const q = state.logSearch.toLowerCase();
      lines = lines.filter((l) => l.toLowerCase().includes(q));
    }
    box.innerHTML = lines.map((l) => {
      const lvl = logLevel(l);
      return `<span class="log-line${lvl ? ' ' + lvl : ''}">${esc(l)}</span>`;
    }).join('');
    if (atBottom) box.scrollTop = box.scrollHeight;
  }

  function connectLogStream() {
    if (state.logSource) return;
    state.logLines = [];
    $('btn-log-toggle').textContent = 'Disconnect';
    $('engine-log').innerHTML = '<span class="log-line">Connecting to journalctl…</span>';
    const es = new EventSource('/api/logs/stream?tail=150');
    state.logSource = es;
    const connectedAt = Date.now();
    es.onmessage = (e) => {
      try {
        const ev = JSON.parse(e.data);
        if (ev.line) {
          state.logLines.push(ev.line);
          if (state.logLines.length > 1500) state.logLines.shift();
          scheduleLogRender(Date.now() - connectedAt < 500);
        } else if (ev.error) {
          state.logLines.push('[error] ' + ev.error);
          scheduleLogRender(false);
        }
      } catch { /* ignore */ }
    };
    es.onerror = () => {
      if (state.logSource === es) {
        stopLogStream();
        state.logLines.push('[stream closed]');
        scheduleLogRender(false);
      }
    };
  }

  function switchView(name) {
    state.view = name;
    document.querySelectorAll('.nav-tab').forEach((b) => {
      if (b.dataset.view === name) b.setAttribute('aria-current', 'page');
      else b.removeAttribute('aria-current');
    });
    document.querySelectorAll('.view').forEach((v) => {
      v.hidden = v.id !== 'view-' + name;
    });
    if (name === 'config') window.BCViews?.loadConfig();
    if (name === 'engine') {
      window.BCViews?.loadReleases();
      connectLogStream();
    } else {
      stopLogStream();
    }
  }

  // Event wiring
  $('btn-refresh').addEventListener('click', () => refreshAll());
  $('btn-live').addEventListener('click', () => {
    state.liveEnabled = !state.liveEnabled;
    $('btn-live').setAttribute('aria-pressed', String(state.liveEnabled));
    const dot = $('live-dot');
    dot.textContent = state.liveEnabled ? 'Live' : 'Paused';
    dot.className = state.liveEnabled ? 'status ok' : 'status';
    if (state.liveEnabled) scheduleNextPoll();
    else clearTimeout(state.pollTimer);
  });
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && state.liveEnabled) {
      refreshOverview(true).then(scheduleNextPoll);
    } else {
      clearTimeout(state.pollTimer);
    }
  });

  document.querySelectorAll('.nav-tab').forEach((btn) => {
    btn.addEventListener('click', () => switchView(btn.dataset.view));
  });

  document.querySelectorAll('[data-engine-op]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const action = btn.dataset.engineOp;
      if (action === 'stop' || action === 'restart') {
        const res = await confirmAction({
          title: action === 'stop' ? 'Stop Basalt-Ada?' : 'Restart Basalt-Ada?',
          details: action === 'stop'
            ? 'Stops basalt.service and unloads active models.'
            : 'Restarts basalt.service; active requests will be interrupted.',
          okLabel: action === 'stop' ? 'Stop' : 'Restart',
          danger: action === 'stop',
        });
        if (!res) return;
      }
      btn.disabled = true;
      try {
        await api('engine/action', { method: 'POST', body: { action } });
        showNotice(`Basalt-Ada ${action} succeeded.`, false);
        await refreshOverview(true);
        scheduleNextPoll();
      } catch (err) {
        showNotice(err.message, true);
      } finally {
        btn.disabled = false;
      }
    });
  });

  $('jobs-list').addEventListener('click', async (e) => {
    const watch = e.target.closest('[data-job-watch]');
    if (watch) { watchJob(watch.dataset.jobWatch); return; }
    const addCfg = e.target.closest('[data-job-add-cfg]');
    if (addCfg) {
      window.BCViews?.addModelToConfig(addCfg.dataset.jobAddCfg);
      return;
    }
    const cancel = e.target.closest('[data-job-cancel]');
    if (cancel) {
      try {
        await api(`jobs/${encodeURIComponent(cancel.dataset.jobCancel)}/cancel`, { method: 'POST' });
        await refreshOverview(true);
      } catch (err) { showNotice(err.message, true); }
    }
  });

  $('btn-job-cancel').addEventListener('click', async () => {
    if (!state.activeJobId) return;
    try {
      await api(`jobs/${encodeURIComponent(state.activeJobId)}/cancel`, { method: 'POST' });
      await refreshOverview(true);
    } catch (err) { showNotice(err.message, true); }
  });
  $('btn-job-close').addEventListener('click', () => {
    stopJobStream();
    $('job-stream-wrap').hidden = true;
  });

  $('btn-log-toggle').addEventListener('click', () => {
    if (state.logSource) stopLogStream();
    else connectLogStream();
  });
  $('btn-log-clear').addEventListener('click', () => { state.logLines = []; renderLogLines(); });
  $('log-search').addEventListener('input', (e) => { state.logSearch = e.target.value.trim(); renderLogLines(); });
  $('log-filter-all').addEventListener('click', () => {
    state.logFilter = 'all';
    $('log-filter-all').setAttribute('aria-pressed', 'true');
    $('log-filter-warn').setAttribute('aria-pressed', 'false');
    renderLogLines(true);
  });
  $('log-filter-warn').addEventListener('click', () => {
    state.logFilter = 'warn';
    $('log-filter-all').setAttribute('aria-pressed', 'false');
    $('log-filter-warn').setAttribute('aria-pressed', 'true');
    renderLogLines(true);
  });

  // Boot immediately
  refreshAll();

  return { $, esc, fmtBytes, fmtTokens, state, api, showNotice, confirmAction, refreshAll, refreshOverview, refreshHardware, watchJob, scheduleNextPoll };
})();
