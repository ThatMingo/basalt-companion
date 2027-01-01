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
      okBtn.className = danger ? 'btn danger' : 'btn primary';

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
    const pill = $('strip-engine-state');
    pill.textContent = active
      ? (h?.loading ? `Loading${h.percent != null ? ' ' + Math.round(h.percent) + '%' : '…'}` : 'Running')
      : (eng.active || 'Unknown');
    pill.className = 'pill ' + (active ? (h?.loading ? 'warn' : 'ok') : (eng.active === 'failed' ? 'err' : ''));

    const detail = [];
    if (st?.model && st?.loaded) detail.push(st.model);
    else if (h?.model && h?.loaded) detail.push(h.model);
    else if (h && !h.loaded && !h.loading) detail.push('Unloaded');
    else if (eng.unit) detail.push(eng.unit);
    $('strip-engine-detail').textContent = detail.join(' · ') || '—';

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
        $('strip-gpu-name').textContent = m.gpu.name.replace(/^NVIDIA GeForce /, '');
        $('strip-gpu-meta').textContent = `${Math.round(m.gpu.temp_c)}°C · ${Math.round(m.gpu.util_pct)}% · ${Math.round(m.gpu.power_w)}W`;
        $('strip-vram-text').textContent = `${(m.gpu.used_mib / 1024).toFixed(1)} / ${(m.gpu.total_mib / 1024).toFixed(1)} GiB VRAM`;
        $('strip-vram-bar').style.width = (m.gpu.total_mib > 0 ? Math.min(100, (m.gpu.used_mib / m.gpu.total_mib) * 100) : 0) + '%';
      }
      if (m.ram && m.ram.total_gib > 0) {
        const pct = Math.min(100, (m.ram.used_gib / m.ram.total_gib) * 100);
        $('strip-ram-text').textContent = `${m.ram.used_gib.toFixed(1)} / ${m.ram.total_gib.toFixed(1)} GiB`;
        $('strip-ram-pct').textContent = `${Math.round(pct)}%`;
        $('strip-ram-bar').style.width = pct + '%';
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
      $('strip-gpu-meta').textContent = `${Math.round(g.temp_c)}°C · ${Math.round(g.util_pct)}% · ${Math.round(g.power_w)}W`;
      const pct = g.mem_total_mib > 0 ? Math.min(100, (g.mem_used_mib / g.mem_total_mib) * 100) : 0;
      gpuBody.innerHTML = `
        <div class="strip-val">${esc(g.name.replace(/^NVIDIA GeForce /, ''))}</div>
        <div class="bar-wrap"><div class="bar"><div class="bar-fill accent" style="width:${pct}%"></div></div>
        <span class="mono-meta">${(g.mem_used_mib / 1024).toFixed(1)} / ${(g.mem_total_mib / 1024).toFixed(1)} GiB VRAM</span></div>`;
    } else if (hw.gpus && hw.gpus.length > 1) {
      $('strip-gpu-meta').textContent = `${hw.gpus.length} GPUs`;
      gpuBody.innerHTML = hw.gpus.map((g) => {
        const pct = g.mem_total_mib > 0 ? Math.min(100, (g.mem_used_mib / g.mem_total_mib) * 100) : 0;
        return `<div class="gpu-mini">
          <div class="strip-head"><span class="mono-meta">GPU ${g.index} · ${esc(g.name.replace(/^NVIDIA GeForce /, ''))}</span>
          <span class="mono-meta">${Math.round(g.temp_c)}°C · ${(g.mem_used_mib / 1024).toFixed(1)}/${(g.mem_total_mib / 1024).toFixed(1)}G</span></div>
          <div class="bar"><div class="bar-fill accent" style="width:${pct}%"></div></div>
        </div>`;
      }).join('');
    } else {
      $('strip-gpu-meta').textContent = hw.gpu_error ? 'nvidia-smi unavailable' : '—';
      gpuBody.innerHTML = '<div class="strip-val">Unavailable</div>';
    }

    if (hw.ram && hw.ram.total_kib > 0) {
      const usedG = (hw.ram.used_kib / 1048576).toFixed(1);
      const totG = (hw.ram.total_kib / 1048576).toFixed(1);
      const pct = Math.min(100, (hw.ram.used_kib / hw.ram.total_kib) * 100);
      $('strip-ram-text').textContent = `${usedG} / ${totG} GiB`;
      $('strip-ram-pct').textContent = `${Math.round(pct)}%`;
      $('strip-ram-bar').style.width = pct + '%';
    } else {
      $('strip-ram-text').textContent = 'Unavailable';
      $('strip-ram-pct').textContent = '—';
    }

    if (hw.disk && hw.disk.total_bytes > 0) {
      const pct = Math.min(100, (hw.disk.used_bytes / hw.disk.total_bytes) * 100);
      $('strip-disk-text').textContent = `${fmtBytes(hw.models_total_bytes || 0)} models`;
      $('strip-disk-free').textContent = `${fmtBytes(hw.disk.available_bytes)} free`;
      $('strip-disk-bar').style.width = pct + '%';
      $('strip-cache-text').textContent = `${fmtBytes(hw.cache_total_bytes || 0)} NVMe cache`;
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
      return `<div class="job-row">
        <div><strong>${esc(j.title)}</strong> <span class="mono-meta">${esc(j.kind)} · ${esc(j.id)}</span></div>
        <div class="btn-row">
          <span class="pill ${cls}">${esc(j.status)}</span>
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
          box.textContent += ev.line + '\n';
          box.scrollTop = box.scrollHeight;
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

  function renderLogLines() {
    const box = $('engine-log');
    let lines = state.logLines;
    if (state.logFilter === 'warn') {
      lines = lines.filter((l) => /warn|error|fail|crit|traceback|exception/i.test(l));
    }
    if (state.logSearch) {
      const q = state.logSearch.toLowerCase();
      lines = lines.filter((l) => l.toLowerCase().includes(q));
    }
    box.textContent = lines.join('\n');
    box.scrollTop = box.scrollHeight;
  }

  function connectLogStream() {
    if (state.logSource) return;
    state.logLines = [];
    $('btn-log-toggle').textContent = 'Disconnect';
    $('engine-log').textContent = 'Connecting to journalctl…\n';
    const es = new EventSource('/api/logs/stream?tail=150');
    state.logSource = es;
    es.onmessage = (e) => {
      try {
        const ev = JSON.parse(e.data);
        if (ev.line) {
          state.logLines.push(ev.line);
          if (state.logLines.length > 1500) state.logLines.shift();
          renderLogLines();
        } else if (ev.error) {
          state.logLines.push('[error] ' + ev.error);
          renderLogLines();
        }
      } catch { /* ignore */ }
    };
    es.onerror = () => {
      if (state.logSource === es) {
        stopLogStream();
        state.logLines.push('[stream closed]');
        renderLogLines();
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
    renderLogLines();
  });
  $('log-filter-warn').addEventListener('click', () => {
    state.logFilter = 'warn';
    $('log-filter-all').setAttribute('aria-pressed', 'false');
    $('log-filter-warn').setAttribute('aria-pressed', 'true');
    renderLogLines();
  });

  // Boot immediately
  refreshAll();

  return { $, esc, fmtBytes, fmtTokens, state, api, showNotice, confirmAction, refreshAll, refreshOverview, refreshHardware, watchJob, scheduleNextPoll };
})();
