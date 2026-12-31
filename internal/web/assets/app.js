// Core API, auth, split-probe refresh, SSE helper, and confirmation dialog.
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
    loadedOnly: false,
    logAbort: null,
    logLines: [],
    logFilter: 'all',
    jobAbort: null,
    activeJobId: null,
  };

  function setSignedIn(ok) {
    $('login-view').hidden = ok;
    $('app-main').hidden = !ok;
    $('primary-nav').hidden = !ok;
    $('nav-sep').hidden = !ok;
    $('top-tools').hidden = !ok;
    if (!ok) {
      state.overview = null;
      state.hardware = null;
      stopLogStream();
      stopJobStream();
      $('confirm-dialog').close();
      $('login-form').reset();
      $('login-password').type = 'password';
      $('toggle-pw').setAttribute('aria-pressed', 'false');
      $('toggle-pw').textContent = 'Show';
      $('login-password').focus();
    }
  }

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
    const headers = { 'X-Companion': '1', ...(opts.headers || {}) };
    let body = opts.body;
    if (body && !(body instanceof URLSearchParams) && typeof body === 'object') {
      headers['Content-Type'] = 'application/json';
      body = JSON.stringify(body);
    }
    const resp = await fetch('/api/' + path, {
      method: opts.method || (body ? 'POST' : 'GET'),
      headers,
      body,
      signal: opts.signal,
    });
    if (resp.status === 401 && path !== 'login') {
      if (state.overview) $('login-error').textContent = 'Session expired. Sign in again.';
      setSignedIn(false);
      throw new Error('Sign in required');
    }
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

  // Fetch-based SSE reader so X-Companion: 1 header works on every streaming route.
  async function streamSSE(path, onData, signal) {
    const resp = await fetch('/api/' + path, {
      headers: { 'X-Companion': '1', 'Accept': 'text/event-stream' },
      signal,
    });
    if (resp.status === 401) {
      setSignedIn(false);
      return;
    }
    if (!resp.ok || !resp.body) {
      throw new Error(`Stream failed (HTTP ${resp.status})`);
    }
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';
    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      const frames = buf.split('\n\n');
      buf = frames.pop() || '';
      for (const frame of frames) {
        for (const line of frame.split('\n')) {
          if (line.startsWith('data:')) {
            const raw = line.slice(5).trim();
            if (!raw) continue;
            try { onData(JSON.parse(raw)); } catch { /* ignore */ }
          }
        }
      }
    }
  }

  // Native <dialog> confirmation flow (resets returnValue cleanly on close).
  function confirmPreview(preview) {
    return new Promise((resolve) => {
      const dlg = $('confirm-dialog');
      $('confirm-title').textContent = preview.title || 'Confirm action';
      $('confirm-details').textContent = preview.details || '';

      const warnList = $('confirm-warnings');
      if (preview.warnings && preview.warnings.length) {
        warnList.innerHTML = preview.warnings.map((w) => `<li>${esc(w)}</li>`).join('');
        warnList.hidden = false;
      } else {
        warnList.hidden = true;
        warnList.innerHTML = '';
      }

      const pathsWrap = $('confirm-paths-wrap');
      if (preview.paths && preview.paths.length) {
        $('confirm-paths').textContent = preview.paths.join('\n');
        pathsWrap.hidden = false;
      } else {
        pathsWrap.hidden = true;
        $('confirm-paths').textContent = '';
      }

      dlg.returnValue = '';
      const onClose = () => {
        const val = dlg.returnValue;
        dlg.returnValue = '';
        dlg.removeEventListener('close', onClose);
        resolve(val === 'confirm');
      };
      dlg.addEventListener('close', onClose);
      dlg.showModal();
    });
  }

  async function executePreview(preview) {
    const ok = await confirmPreview(preview);
    if (!ok) return null;
    return api('confirm', { method: 'POST', body: { token: preview.token } });
  }

  // Split refresh: fast overview renders immediately; slower hardware/NVMe probe runs independently in parallel!
  async function refreshAll() {
    $('btn-refresh').disabled = true;
    const fastPromise = refreshOverview();
    const slowPromise = refreshHardware();
    try {
      await fastPromise;
    } finally {
      $('btn-refresh').disabled = false;
    }
    await slowPromise;
  }

  async function refreshOverview() {
    try {
      const ov = await api('overview');
      state.overview = ov;
      setSignedIn(true);
      renderHeaderAndStrip();
      window.BCViews?.renderAll();
      $('stamp').textContent = 'Updated ' + clock();
      if (ov.warnings && ov.warnings.length) {
        showNotice(ov.warnings.join('\n'), false);
      } else {
        showNotice('');
      }
    } catch (err) {
      if (err.message !== 'Sign in required') {
        showNotice('Overview refresh failed: ' + err.message, true);
      }
    }
  }

  async function refreshHardware() {
    try {
      const hw = await api('hardware');
      state.hardware = hw;
      renderHardwareStrip();
      window.BCViews?.renderCacheBreakdown();
    } catch {
      // Hardware failures stay non-fatal so overview remains responsive.
    }
  }

  function renderHeaderAndStrip() {
    const ov = state.overview;
    if (!ov) return;

    const verEl = $('top-ver');
    const tag = ov.install?.current_tag || ov.install?.engine_version || '';
    if (tag) {
      verEl.textContent = tag;
      verEl.title = ov.install?.engine_version || tag;
      verEl.hidden = false;
    } else {
      verEl.hidden = true;
    }

    // Quick link to Basalt-Ada's own UI when no-ui is not enabled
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
      link.href = `http://${targetHost}:${targetPort}/`;
      link.hidden = false;
    }

    // Engine strip cell
    const eng = ov.engine || {};
    const h = ov.basalt?.health;
    const active = eng.active === 'active';
    const pill = $('strip-engine-state');
    pill.textContent = active ? (h?.loading ? `Loading ${h.percent ?? ''}%` : 'Running') : (eng.active || 'Unknown');
    pill.className = 'pill ' + (active ? (h?.loading ? 'warn' : 'ok') : (eng.active === 'failed' ? 'err' : ''));

    const detail = [];
    if (eng.adapter) detail.push(eng.adapter);
    if (h?.model && h?.loaded) detail.push(h.model);
    else if (h && !h.loaded && !h.loading) detail.push('Unloaded');
    $('strip-engine-detail').textContent = detail.join(' · ') || '—';

    $('btn-eng-start').disabled = active;
    $('btn-eng-restart').disabled = !active;
    $('btn-eng-stop').disabled = !active;

    renderJobsTray(ov.jobs || []);
  }

  function renderHardwareStrip() {
    const hw = state.hardware;
    if (!hw) return;

    if (hw.gpus && hw.gpus.length) {
      const g = hw.gpus[0];
      const extra = hw.gpus.length > 1 ? ` (+${hw.gpus.length - 1})` : '';
      $('strip-gpu-name').textContent = g.name.replace(/^NVIDIA GeForce /, '') + extra;
      $('strip-gpu-meta').textContent = `${Math.round(g.temp_c)}°C · ${Math.round(g.util_pct)}% · ${Math.round(g.power_w)}W`;
      const usedG = (g.mem_used_mib / 1024).toFixed(1);
      const totG = (g.mem_total_mib / 1024).toFixed(1);
      $('strip-vram-text').textContent = `${usedG} / ${totG} GiB VRAM`;
      $('strip-vram-bar').style.width = (g.mem_total_mib > 0 ? Math.min(100, (g.mem_used_mib / g.mem_total_mib) * 100) : 0) + '%';
    } else {
      $('strip-gpu-name').textContent = 'Unavailable';
      $('strip-gpu-meta').textContent = hw.gpu_error ? 'nvidia-smi unavailable' : '—';
      $('strip-vram-text').textContent = '—';
      $('strip-vram-bar').style.width = '0%';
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
    } else {
      $('strip-disk-text').textContent = 'Unavailable';
      $('strip-disk-free').textContent = '—';
      $('strip-cache-text').textContent = '—';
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
      return `<div class="job-row">
        <div><strong>${esc(j.title)}</strong> <span class="mono-meta">${esc(j.kind)} · ${esc(j.id)}</span></div>
        <div class="btn-row">
          <span class="pill ${cls}">${esc(j.status)}</span>
          <button type="button" class="btn q xs" data-job-watch="${esc(j.id)}">Logs</button>
          ${j.status === 'running' ? `<button type="button" class="btn danger xs" data-job-cancel="${esc(j.id)}">Cancel</button>` : ''}
        </div>
      </div>`;
    }).join('');
  }

  function stopJobStream() {
    if (state.jobAbort) { state.jobAbort.abort(); state.jobAbort = null; }
    state.activeJobId = null;
  }

  async function watchJob(id) {
    stopJobStream();
    state.activeJobId = id;
    const ac = new AbortController();
    state.jobAbort = ac;
    $('job-stream-wrap').hidden = false;
    $('job-log').textContent = '';
    $('job-stream-title').textContent = `Job ${id} · streaming…`;
    $('btn-job-cancel').hidden = false;
    try {
      await streamSSE(`jobs/${encodeURIComponent(id)}/events`, (ev) => {
        if (ev.type === 'line' && ev.line) {
          const box = $('job-log');
          box.textContent += ev.line + '\n';
          box.scrollTop = box.scrollHeight;
        } else if (ev.type === 'state' && ev.snapshot) {
          const s = ev.snapshot;
          $('job-stream-title').textContent = `${s.title} · ${s.status}`;
          $('btn-job-cancel').hidden = s.status !== 'running';
          if (s.status !== 'running') refreshOverview();
        }
      }, ac.signal);
    } catch (err) {
      if (err.name !== 'AbortError') {
        $('job-log').textContent += `[stream ended: ${err.message}]\n`;
      }
    }
  }

  function stopLogStream() {
    if (state.logAbort) { state.logAbort.abort(); state.logAbort = null; }
    const btn = $('btn-log-toggle');
    if (btn) btn.textContent = 'Connect';
  }

  function renderLogLines() {
    const box = $('engine-log');
    const filtered = state.logFilter === 'warn'
      ? state.logLines.filter((l) => /warn|error|fail|crit|traceback|exception/i.test(l))
      : state.logLines;
    box.textContent = filtered.join('\n');
    box.scrollTop = box.scrollHeight;
  }

  async function toggleLogStream() {
    if (state.logAbort) {
      stopLogStream();
      return;
    }
    const ac = new AbortController();
    state.logAbort = ac;
    state.logLines = [];
    $('btn-log-toggle').textContent = 'Disconnect';
    $('engine-log').textContent = 'Connecting to engine logs…\n';
    try {
      await streamSSE('logs/stream?tail=150', (ev) => {
        if (ev.line) {
          state.logLines.push(ev.line);
          if (state.logLines.length > 1500) state.logLines.shift();
          renderLogLines();
        } else if (ev.error) {
          state.logLines.push('[error] ' + ev.error);
          renderLogLines();
        }
      }, ac.signal);
    } catch (err) {
      if (err.name !== 'AbortError') {
        state.logLines.push('[disconnected: ' + err.message + ']');
        renderLogLines();
      }
    } finally {
      if (state.logAbort === ac) {
        state.logAbort = null;
        $('btn-log-toggle').textContent = 'Connect';
      }
    }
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
    if (name === 'engine') window.BCViews?.loadReleases();
  }

  // Event wiring
  $('toggle-pw').addEventListener('click', () => {
    const inp = $('login-password');
    const showing = inp.type === 'text';
    inp.type = showing ? 'password' : 'text';
    $('toggle-pw').setAttribute('aria-pressed', String(!showing));
    $('toggle-pw').textContent = showing ? 'Show' : 'Hide';
  });

  $('login-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    $('login-error').textContent = '';
    $('login-submit').disabled = true;
    try {
      const fd = new FormData(e.target);
      await api('login', { method: 'POST', body: new URLSearchParams(fd) });
      e.target.reset();
      setSignedIn(true);
      await refreshAll();
    } catch (err) {
      $('login-error').textContent = err.message;
    } finally {
      $('login-submit').disabled = false;
    }
  });

  $('btn-logout').addEventListener('click', async () => {
    try { await api('logout', { method: 'POST' }); } catch { /* ignore */ }
    setSignedIn(false);
  });

  $('btn-refresh').addEventListener('click', () => refreshAll());

  document.querySelectorAll('.nav-tab').forEach((btn) => {
    btn.addEventListener('click', () => switchView(btn.dataset.view));
  });

  document.querySelectorAll('[data-engine-op]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const action = btn.dataset.engineOp;
      try {
        const res = await api('engine/action', { method: 'POST', body: { action } });
        if (res && res.token) {
          const done = await executePreview(res);
          if (!done) return;
        }
        await refreshOverview();
      } catch (err) {
        showNotice(err.message, true);
      }
    });
  });

  $('jobs-list').addEventListener('click', async (e) => {
    const watch = e.target.closest('[data-job-watch]');
    if (watch) { watchJob(watch.dataset.jobWatch); return; }
    const cancel = e.target.closest('[data-job-cancel]');
    if (cancel) {
      try {
        await api(`jobs/${encodeURIComponent(cancel.dataset.jobCancel)}/cancel`, { method: 'POST' });
        await refreshOverview();
      } catch (err) { showNotice(err.message, true); }
    }
  });

  $('btn-job-cancel').addEventListener('click', async () => {
    if (!state.activeJobId) return;
    try {
      await api(`jobs/${encodeURIComponent(state.activeJobId)}/cancel`, { method: 'POST' });
      await refreshOverview();
    } catch (err) { showNotice(err.message, true); }
  });
  $('btn-job-close').addEventListener('click', () => {
    stopJobStream();
    $('job-stream-wrap').hidden = true;
  });

  $('btn-log-toggle').addEventListener('click', () => toggleLogStream());
  $('btn-log-clear').addEventListener('click', () => { state.logLines = []; renderLogLines(); });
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

  // Boot check
  refreshAll().catch(() => setSignedIn(false));

  return { $, esc, fmtBytes, fmtTokens, state, api, showNotice, executePreview, refreshAll, refreshOverview, refreshHardware, watchJob };
})();
