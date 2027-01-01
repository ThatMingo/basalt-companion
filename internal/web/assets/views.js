// Feature views: Models Library, Studio (HF + convert.py), Config v2 Editor, Engine & Self-Update.
window.BCViews = (() => {
  const { $, esc, fmtBytes, fmtTokens, state, api, showNotice, confirmAction, refreshOverview, refreshHardware, watchJob, scheduleNextPoll } = window.BC;

  let cfgMode = 'form';
  let cfgDoc = null;
  let lastDryRunOK = false;
  let hfExt = '.basalt';

  function stripJSONC(src) {
    let out = '';
    let inStr = false, escaped = false;
    for (let i = 0; i < src.length; i++) {
      const c = src[i];
      if (inStr) {
        out += c;
        if (escaped) escaped = false;
        else if (c === '\\') escaped = true;
        else if (c === '"') inStr = false;
        continue;
      }
      if (c === '"') { inStr = true; out += c; continue; }
      if (c === '/' && src[i + 1] === '/') {
        while (i < src.length && src[i] !== '\n') i++;
        if (i < src.length) out += '\n';
        continue;
      }
      out += c;
    }
    return out;
  }

  function renderAll() {
    renderModels();
    renderStudioMeta();
    renderCacheBreakdown();
    if (state.view === 'engine') renderReleases();
  }

  // ==================== MODELS & STORAGE LIBRARY ====================
  function renderModels() {
    const ov = state.overview;
    if (!ov) return;
    const tbody = $('models-tbody');
    const packs = ov.packs || [];
    const unmatched = ov.unmatched_live || [];
    const cacheByHash = {};
    for (const c of (state.hardware?.cache_breakdown || [])) {
      cacheByHash[c.key] = c.bytes;
    }

    const rows = [];
    for (const p of packs) {
      const live = p.live;
      const stVal = live?.status?.value || (p.configured ? 'offline' : 'unconfigured');
      const isLoaded = stVal === 'loaded' || stVal === 'loading' || live?.asleep;
      if (state.loadedOnly && !isLoaded) continue;

      const modelID = live?.id || (p.config_aliases && p.config_aliases[0]) || p.name;
      const ctx = live?.context_length || live?.meta?.n_ctx || 0;
      const kv = live?.basalt?.kv || '';
      const chips = [];
      if (p.arch) chips.push(`<span class="chip">${esc(p.arch)}</span>`);
      if (p.has_vision) chips.push(`<span class="chip">vision</span>`);
      if (p.drafter) chips.push(`<span class="chip">${esc(p.drafter)}</span>`);
      if (p.part_count > 1) chips.push(`<span class="chip">${p.part_count} parts</span>`);
      if (!p.valid) chips.push(`<span class="chip err">${esc(p.error || 'invalid')}</span>`);
      if (!p.configured) chips.push(`<span class="chip warn">not in config</span>`);

      let pillCls = '';
      let stateText = stVal;
      if (live?.asleep) { pillCls = 'warn'; stateText = 'asleep'; }
      else if (stVal === 'loaded') { pillCls = 'ok'; stateText = 'loaded'; }
      else if (stVal === 'loading' || stVal === 'starting') { pillCls = 'warn'; }
      else if (stVal === 'failed') { pillCls = 'err'; }
      if (live?.parked_mib) stateText += ` · parked ${live.parked_mib} MiB`;

      const btns = [];
      if (live) {
        if (stVal === 'loaded' && !live.asleep) {
          btns.push(`<button type="button" class="btn q xs" data-m-act="sleep" data-m-id="${esc(modelID)}">Sleep</button>`);
          btns.push(`<button type="button" class="btn q xs" data-m-act="unload" data-m-id="${esc(modelID)}">Unload</button>`);
        } else if (live.asleep) {
          btns.push(`<button type="button" class="btn xs" data-m-act="wake" data-m-id="${esc(modelID)}">Wake</button>`);
          btns.push(`<button type="button" class="btn q xs" data-m-act="unload" data-m-id="${esc(modelID)}">Unload</button>`);
        } else if (stVal === 'unloaded') {
          btns.push(`<button type="button" class="btn xs" data-m-act="load" data-m-id="${esc(modelID)}">Load</button>`);
        }
      } else if (!p.configured && p.valid) {
        btns.push(`<button type="button" class="btn xs" data-m-add="${esc(p.path)}">Add to Config</button>`);
      }
      btns.push(`<button type="button" class="btn danger xs" data-m-del="${esc(p.path)}">Delete</button>`);

      const cacheBytes = p.cache_hash ? cacheByHash[p.cache_hash] : 0;
      const cacheSz = cacheBytes ? `<div class="mono-meta">+ ${fmtBytes(cacheBytes)} cache</div>` : '';

      rows.push(`<tr class="${stVal === 'loaded' ? 'row-live' : ''}">
        <td>
          <div class="model-title">${esc(modelID)} ${chips.join(' ')}</div>
          <div class="model-path">${esc(p.path)}</div>
        </td>
        <td class="num">${fmtTokens(ctx)}${kv ? `<div class="mono-meta">${esc(kv)}</div>` : ''}</td>
        <td class="num">${fmtBytes(p.total_bytes)}${cacheSz}</td>
        <td><span class="pill ${pillCls}">${esc(stateText)}</span>${live?.status?.error ? `<div class="mono-meta">${esc(live.status.error)}</div>` : ''}</td>
        <td><div class="row-actions">${btns.join('')}</div></td>
      </tr>`);
    }

    for (const lm of unmatched) {
      const stVal = lm.status?.value || 'unknown';
      if (state.loadedOnly && stVal !== 'loaded' && !lm.asleep) continue;
      rows.push(`<tr>
        <td><div class="model-title">${esc(lm.id)} ${lm.parent ? `<span class="chip">adapter of ${esc(lm.parent)}</span>` : '<span class="chip">live</span>'}</div></td>
        <td class="num">${fmtTokens(lm.context_length || lm.meta?.n_ctx)}</td>
        <td class="num">—</td>
        <td><span class="pill ${stVal === 'loaded' ? 'ok' : ''}">${esc(stVal)}</span></td>
        <td><div class="row-actions">
          ${stVal === 'loaded' ? `<button type="button" class="btn q xs" data-m-act="unload" data-m-id="${esc(lm.id)}">Unload</button>` : `<button type="button" class="btn xs" data-m-act="load" data-m-id="${esc(lm.id)}">Load</button>`}
        </div></td>
      </tr>`);
    }

    tbody.innerHTML = rows.length
      ? rows.join('')
      : `<tr><td colspan="5" class="dim">No .basalt packs found in ${esc(ov.models_dir || 'models directory')}.</td></tr>`;
  }

  function renderCacheBreakdown() {
    const hw = state.hardware;
    const list = $('cache-list');
    if (!hw) return;
    const items = hw.cache_breakdown || [];
    $('cache-summary').textContent = `${fmtBytes(hw.cache_total_bytes || 0)} across ${items.length} folder(s)`;
    if (!items.length) {
      list.innerHTML = '<div class="dim">No NVMe conversation cache directories found.</div>';
      return;
    }
    list.innerHTML = items.map((c) => `
      <div class="cache-row">
        <div>
          <strong>${esc(c.pack_name || c.key)}</strong>
          ${c.orphaned ? '<span class="chip warn">orphaned</span>' : '<span class="chip">active pack</span>'}
          <div class="model-path">${esc(c.path)}</div>
        </div>
        <div class="btn-row">
          <span class="mono">${fmtBytes(c.bytes)}</span>
          ${c.deletable ? `<button type="button" class="btn danger xs" data-cache-del="${esc(c.key)}" data-cache-path="${esc(c.path)}">Clean</button>` : ''}
        </div>
      </div>`).join('');
  }

  async function addModelToConfig(path) {
    try {
      const res = await api('config/add-model', { method: 'POST', body: { path } });
      if (res.already_configured) {
        showNotice('Model is already in basalt_config.json.', false);
      } else {
        showNotice(res.service_active
          ? `Added ${path} to basalt_config.json (backed up to .bak). Restart Basalt-Ada to load it.`
          : `Added ${path} to basalt_config.json (backed up to .bak).`, false);
      }
      await refreshOverview(true);
    } catch (err) {
      showNotice(err.message, true);
    }
  }

  $('btn-filter-loaded').addEventListener('click', () => {
    state.loadedOnly = !state.loadedOnly;
    $('btn-filter-loaded').setAttribute('aria-pressed', String(state.loadedOnly));
    renderModels();
  });

  $('btn-trim').addEventListener('click', async () => {
    $('btn-trim').disabled = true;
    try {
      const res = await api('models/action', { method: 'POST', body: { action: 'trim' } });
      showNotice('Memory trimmed: ' + JSON.stringify(res.result || { ok: true }), false);
      await refreshHardware();
    } catch (err) { showNotice(err.message, true); }
    finally { $('btn-trim').disabled = false; }
  });

  $('models-tbody').addEventListener('click', async (e) => {
    const actBtn = e.target.closest('[data-m-act]');
    if (actBtn) {
      const action = actBtn.dataset.mAct;
      const model = actBtn.dataset.mId;
      actBtn.disabled = true;
      // While loading, start fast polling so the load progress bar updates live!
      let loadPoller = null;
      if (action === 'load' || action === 'wake') {
        showNotice(`${action === 'load' ? 'Loading' : 'Waking'} ${model}…`, false);
        loadPoller = setInterval(() => refreshOverview(true), 2000);
      }
      try {
        await api('models/action', { method: 'POST', body: { action, model } });
        await refreshOverview(false);
        refreshHardware();
        scheduleNextPoll();
      } catch (err) {
        showNotice(err.message, true);
      } finally {
        if (loadPoller) clearInterval(loadPoller);
        actBtn.disabled = false;
      }
      return;
    }
    const addBtn = e.target.closest('[data-m-add]');
    if (addBtn) {
      addBtn.disabled = true;
      await addModelToConfig(addBtn.dataset.mAdd);
      addBtn.disabled = false;
      return;
    }
    const delBtn = e.target.closest('[data-m-del]');
    if (delBtn) {
      const path = delBtn.dataset.mDel;
      const pack = (state.overview?.packs || []).find((p) => p.path === path);
      const warnings = [];
      if (pack?.configured) {
        warnings.push(`Referenced in basalt_config.json (${(pack.config_aliases || []).join(', ')}). Remove it from Config after deleting.`);
      }
      const cacheEntry = pack?.cache_hash
        ? (state.hardware?.cache_breakdown || []).find((c) => c.key === pack.cache_hash)
        : null;
      const confirmed = await confirmAction({
        title: `Delete ${pack?.name || path}?`,
        details: `Reclaims ${fmtBytes(pack?.total_bytes || 0)} across ${(pack?.parts || [path]).length} file(s). This cannot be undone.`,
        paths: pack?.parts || [path],
        warnings,
        okLabel: 'Delete',
        danger: true,
        extraCheck: cacheEntry ? { label: `Also delete NVMe conversation cache (${fmtBytes(cacheEntry.bytes)})`, defaultChecked: true } : null,
      });
      if (!confirmed) return;
      try {
        await api('models/delete', { method: 'POST', body: { path, include_cache: confirmed.extraChecked } });
        showNotice(`Deleted ${pack?.name || path}.`, false);
        await refreshOverview(true);
        refreshHardware();
      } catch (err) { showNotice(err.message, true); }
    }
  });

  $('cache-list').addEventListener('click', async (e) => {
    const btn = e.target.closest('[data-cache-del]');
    if (!btn) return;
    const confirmed = await confirmAction({
      title: `Remove orphaned cache ${btn.dataset.cacheDel}?`,
      details: 'No local .basalt pack matches this cache folder. Saved conversations inside will be removed permanently.',
      paths: [btn.dataset.cachePath],
      okLabel: 'Remove',
      danger: true,
    });
    if (!confirmed) return;
    try {
      await api('storage/cache/delete', { method: 'POST', body: { hash: btn.dataset.cacheDel } });
      showNotice(`Removed orphaned cache ${btn.dataset.cacheDel}.`, false);
      await refreshHardware();
    } catch (err) { showNotice(err.message, true); }
  });

  // ==================== DOWNLOAD & PACK STUDIO ====================
  function renderStudioMeta() {
    const ov = state.overview;
    if (!ov) return;
    const st = ov.studio || {};
    const parts = [];
    if (st.bundled_ready) parts.push('bundled convert.py ready');
    if (st.repo_available) parts.push(`repo @ ${st.repo_commit || 'ready'}`);
    $('studio-repo-status').textContent = parts.join(' · ') || 'converter not found';

    if (!$('conv-scan-dir').value && ov.models_dir) {
      $('conv-scan-dir').value = ov.models_dir;
    }

    const sel = $('conv-sections-from');
    const prev = sel.value;
    const packs = ov.packs || [];
    sel.innerHTML = packs.length
      ? packs.map((p) => `<option value="${esc(p.path)}">${esc(p.name)} (${fmtBytes(p.total_bytes)})</option>`).join('')
      : '<option value="">No local .basalt packs available</option>';
    if (prev && packs.some((p) => p.path === prev)) sel.value = prev;

    if (!st.bundled_ready && st.repo_available && $('conv-source').value === 'bundled') {
      $('conv-source').value = 'repo';
    }
  }

  function setHFExt(ext) {
    hfExt = ext;
    $('hf-ext-basalt').setAttribute('aria-pressed', String(ext === '.basalt'));
    $('hf-ext-gguf').setAttribute('aria-pressed', String(ext === '.gguf'));
    $('hf-manual-file').placeholder = ext === '.gguf' ? 'Model-Q4_K_M.gguf' : 'Model.basalt';
    $('hf-dest-hint').innerHTML = ext === '.gguf'
      ? 'Downloads <code>.gguf</code> files into <code>models/ggufs/</code> so you can pack them with <code>convert.py</code>.'
      : 'Downloads <code>.basalt</code> packs directly into your models folder via <code>uv tool run hf download</code>.';
    $('hf-files-box').hidden = true;
    $('hf-files-box').innerHTML = '';
    $('hf-msg').textContent = '';
  }

  $('hf-ext-basalt').addEventListener('click', () => setHFExt('.basalt'));
  $('hf-ext-gguf').addEventListener('click', () => setHFExt('.gguf'));

  $('btn-sync-repo').addEventListener('click', async () => {
    try {
      const job = await api('studio/repo/sync', { method: 'POST' });
      await refreshOverview(true);
      watchJob(job.id);
    } catch (err) { showNotice(err.message, true); }
  });

  $('btn-hf-list').addEventListener('click', async () => {
    const repo = $('hf-repo').value.trim();
    if (!repo) return;
    $('btn-hf-list').disabled = true;
    $('hf-msg').textContent = 'Listing…';
    try {
      const res = await api(`studio/hf/files?repo=${encodeURIComponent(repo)}&ext=${encodeURIComponent(hfExt)}`);
      const box = $('hf-files-box');
      const files = res.files || [];
      box.hidden = false;
      box.innerHTML = files.length
        ? files.map((f) => `
          <label class="check-row">
            <input type="checkbox" name="hf_file" value="${esc(f.path)}" data-size="${f.size}">
            <span class="mono">${esc(f.path)}</span>
            <span class="mono-meta">(${fmtBytes(f.size)})</span>
          </label>`).join('')
        : `<div class="dim">No ${esc(hfExt)} files found in this repo.</div>`;
      $('hf-msg').textContent = `${files.length} ${hfExt} file(s)`;
    } catch (err) {
      $('hf-msg').textContent = err.message;
    } finally {
      $('btn-hf-list').disabled = false;
    }
  });

  $('hf-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const repo = $('hf-repo').value.trim();
    const checked = [...document.querySelectorAll('#hf-files-box input[name="hf_file"]:checked')];
    const files = checked.map((c) => c.value);
    const expectedBytes = checked.reduce((acc, c) => acc + Number(c.dataset.size || 0), 0);
    const manual = $('hf-manual-file').value.split(',').map((s) => s.trim()).filter(Boolean);
    for (const m of manual) if (!files.includes(m)) files.push(m);
    if (!files.length) {
      $('hf-msg').textContent = `Select or enter at least one ${hfExt} filename.`;
      return;
    }
    try {
      const job = await api('studio/hf/download', { method: 'POST', body: { repo, files, expected_bytes: expectedBytes } });
      $('hf-msg').textContent = `Started job ${job.id}`;
      await refreshOverview(true);
      watchJob(job.id);
    } catch (err) { showNotice(err.message, true); }
  });

  $('conv-sections-mode').addEventListener('change', () => {
    const mode = $('conv-sections-mode').value;
    $('conv-sections-from-wrap').hidden = mode !== 'sections-from';
    $('conv-mmproj-wrap').hidden = mode !== 'mmproj';
    lastDryRunOK = false;
    $('btn-convert-start').disabled = true;
  });

  $('btn-scan-gguf').addEventListener('click', async () => {
    const dir = $('conv-scan-dir').value.trim();
    try {
      const res = await api(`studio/ggufs?dir=${encodeURIComponent(dir)}`);
      const files = res.files || [];
      $('gguf-list').innerHTML = files.filter((f) => f.kind !== 'mmproj')
        .map((f) => `<option value="${esc(f.path)}">${esc(f.name)} (${f.shard_count > 1 ? f.shard_count + ' shards, ' : ''}${fmtBytes(f.total_bytes)})</option>`).join('');
      $('mmproj-list').innerHTML = files.filter((f) => f.kind === 'mmproj')
        .map((f) => `<option value="${esc(f.path)}">${esc(f.name)} (${fmtBytes(f.total_bytes)})</option>`).join('');
      const firstModel = files.find((f) => f.kind === 'model');
      if (firstModel && !$('conv-primary').value) $('conv-primary').value = firstModel.path;
      const ngrams = files.filter((f) => f.kind === 'ngram').map((f) => f.path);
      if (ngrams.length && !$('conv-extra').value) $('conv-extra').value = ngrams.join('\n');
      showNotice(`Found ${files.length} GGUF group(s) in ${res.dir}`, false);
    } catch (err) { showNotice(err.message, true); }
  });

  function buildConvertPayload() {
    const mode = $('conv-sections-mode').value;
    const extras = $('conv-extra').value.split('\n').map((s) => s.trim()).filter(Boolean);
    return {
      source: $('conv-source').value,
      primary_gguf: $('conv-primary').value.trim(),
      extra_ggufs: extras,
      sections_from: mode === 'sections-from' ? $('conv-sections-from').value : '',
      mmproj: mode === 'mmproj' ? $('conv-mmproj').value.trim() : '',
      no_vision: mode === 'no-vision',
      compat_bf16: $('conv-bf16').checked,
      ple_q: $('conv-ple-q').value,
      name: $('conv-name').value.trim(),
      out_name: $('conv-out').value.trim(),
      force: $('conv-force').checked,
    };
  }

  $('convert-form').addEventListener('input', () => {
    lastDryRunOK = false;
    $('btn-convert-start').disabled = true;
  });

  $('btn-convert-dry').addEventListener('click', async () => {
    $('btn-convert-dry').disabled = true;
    const box = $('dry-run-box');
    box.hidden = false;
    box.textContent = 'Running convert.py --dry-run…';
    try {
      const rep = await api('studio/convert/dry-run', { method: 'POST', body: buildConvertPayload() });
      lastDryRunOK = !!rep.ok;
      $('btn-convert-start').disabled = !lastDryRunOK;
      const statusTag = rep.ok ? '<span class="pill ok">Dry-run passed</span>' : '<span class="pill err">Dry-run blocked</span>';
      box.innerHTML = `
        <div class="btn-row">${statusTag}
          <span class="mono-meta">Estimated: ${fmtBytes(rep.estimated_bytes || 0)} (${rep.sections || 0} sections) · Free: ${fmtBytes(rep.free_bytes || 0)}</span>
        </div>
        ${rep.will_overwrite ? '<div class="mono-meta">Target file already exists (--force required to overwrite).</div>' : ''}
        ${rep.error ? `<div class="msg-err">${esc(rep.error)}</div>` : ''}
        <pre class="path-list">${esc(rep.raw_output || '')}</pre>`;
    } catch (err) {
      lastDryRunOK = false;
      $('btn-convert-start').disabled = true;
      box.innerHTML = `<div class="msg-err">${esc(err.message)}</div>`;
    } finally {
      $('btn-convert-dry').disabled = false;
    }
  });

  $('convert-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    if (!lastDryRunOK) return;
    try {
      const job = await api('studio/convert/start', { method: 'POST', body: buildConvertPayload() });
      await refreshOverview(true);
      watchJob(job.id);
    } catch (err) { showNotice(err.message, true); }
  });

  // ==================== VISUAL CONFIG V2 EDITOR ====================
  async function loadConfig() {
    try {
      const data = await api('config');
      state.configData = data;
      $('btn-cfg-restore').hidden = !data.has_backup;
      $('cfg-raw-text').value = data.raw || JSON.stringify(data.doc || { version: 2, server: {}, engine: {}, models: [] }, null, 2);
      cfgDoc = data.doc ? structuredClone(data.doc) : { version: 2, server: {}, engine: {}, models: [] };
      populateConfigForm(cfgDoc);
      renderLossyBadge(data.lossy || []);
      $('cfg-preflight-box').hidden = true;
    } catch (err) {
      showNotice('Failed to load config: ' + err.message, true);
    }
  }

  function renderLossyBadge(lossy) {
    const badge = $('cfg-lossy-badge');
    const active = (lossy || []).filter((f) => f.level === 'lossy');
    if (!active.length) { badge.hidden = true; return; }
    badge.textContent = 'Lossy speed flags: ' + [...new Set(active.map((f) => f.key))].join(', ');
    badge.title = active.map((f) => `${f.scope}.${f.key}=${f.value}: ${f.summary}`).join('\n');
    badge.hidden = false;
  }

  function populateConfigForm(doc) {
    const srv = doc.server || {};
    const eng = doc.engine || {};
    $('cfg-host').value = srv.host ?? '';
    $('cfg-port').value = srv.port ?? '';
    $('cfg-max-loaded').value = srv['max-loaded-models'] ?? '';
    $('cfg-model-cache').value = srv['model-cache-mib'] ?? '';
    $('cfg-web-host').value = srv['web-host'] ?? '';
    $('cfg-web-port').value = srv['web-port'] ?? '';
    $('cfg-max-queue').value = srv['max-queue'] ?? '';
    $('cfg-queue-timeout').value = srv['queue-timeout'] ?? '';
    $('cfg-no-ui').checked = !!srv['no-ui'];
    $('cfg-lazy').checked = !!srv.lazy;
    $('cfg-force-call').checked = !!srv['force-call-on-reopen'];

    $('eng-kv').value = eng.kv ?? '';
    $('eng-max-ctx').value = eng['max-context'] ?? '';
    $('eng-kv-res').value = eng['kv-resident'] ?? '';
    $('eng-max-run').value = eng['max-running'] ?? '';
    $('eng-vram-res').value = eng['vram-reserve-mib'] ?? '';
    $('eng-ram-res').value = eng['ram-reserve-mib'] ?? '';
    $('eng-ple-io').value = eng['ple-io'] ?? '';
    $('eng-drafter').value = eng.drafter ?? '';
    $('eng-vision').value = eng.vision ?? '';
    $('eng-idle-sleep').value = eng['idle-sleep'] ?? '';
    $('eng-idle-unload').value = eng['idle-unload'] ?? '';
    $('eng-conv-disk').value = eng['conversation-cache-disk-mib'] ?? '';
    $('eng-conv-dir').value = eng['conversation-cache-dir'] ?? '';
    $('eng-answer-room').value = eng['answer-room'] ?? '';
    $('eng-relaxed').value = eng['relaxed-drafting'] ?? '';
    $('eng-tail-skip').value = eng['route-tail-skip'] ?? '';
    $('eng-fit-max').checked = !!eng['fit-max-tokens'];

    renderConfigModels(doc.models || []);
  }

  function renderConfigModels(models) {
    const packs = state.configData?.local_packs || [];
    const list = $('cfg-models-list');
    list.innerHTML = models.map((m, idx) => `
      <div class="model-cfg-card" data-m-idx="${idx}">
        <div class="model-cfg-head">
          <span class="k">MODEL #${idx + 1}${m.base ? ' (ADAPTER)' : ''}</span>
          <button type="button" class="btn danger xs" data-rm-model="${idx}">Remove</button>
        </div>
        <div class="field-grid-wide">
          <div class="field">
            <label>model (.basalt path)</label>
            <input type="text" data-k="model" list="local-packs-dl" value="${esc(m.model ?? '')}" spellcheck="false">
          </div>
          <div class="field">
            <label>alias (optional)</label>
            <input type="text" data-k="alias" value="${esc(m.alias ?? '')}" spellcheck="false">
          </div>
        </div>
        <div class="field-grid-4">
          <div class="field"><label>gpu</label><input type="text" data-k="gpu" value="${esc(m.gpu ?? '')}" placeholder="0 / all" spellcheck="false"></div>
          <div class="field"><label>gpu-mode</label><input type="text" data-k="gpu-mode" value="${esc(m['gpu-mode'] ?? '')}" placeholder="peer / split" spellcheck="false"></div>
          <div class="field"><label>kv</label><input type="text" data-k="kv" value="${esc(m.kv ?? '')}" placeholder="(inherit)" spellcheck="false"></div>
          <div class="field"><label>max-context</label><input type="text" data-k="max-context" value="${esc(m['max-context'] ?? '')}" placeholder="(inherit)"></div>
        </div>
        <div class="field-grid-wide">
          <div class="field"><label>expert-profile-save</label><input type="text" data-k="expert-profile-save" value="${esc(m['expert-profile-save'] ?? '')}" placeholder="(optional path)" spellcheck="false"></div>
          <div class="field"><label>vision</label><input type="text" data-k="vision" value="${esc(m.vision ?? '')}" placeholder="(inherit)" spellcheck="false"></div>
        </div>
      </div>`).join('') + `<datalist id="local-packs-dl">${packs.map((p) => `<option value="${esc(p)}">`).join('')}</datalist>`;
  }

  function setOrDelete(obj, key, val, parseNum = false) {
    const s = String(val ?? '').trim();
    if (s === '') { delete obj[key]; return; }
    if (parseNum && /^-?\d+$/.test(s)) { obj[key] = parseInt(s, 10); return; }
    if (parseNum && /^-?\d+\.\d+$/.test(s)) { obj[key] = parseFloat(s); return; }
    if (s === 'true') { obj[key] = true; return; }
    if (s === 'false') { obj[key] = false; return; }
    obj[key] = s;
  }

  function setBoolOrDelete(obj, key, checked) {
    if (checked) obj[key] = true;
    else delete obj[key];
  }

  function collectConfigFromForm() {
    const doc = cfgDoc ? structuredClone(cfgDoc) : { version: 2 };
    doc.version = 2;
    doc.server = doc.server || {};
    doc.engine = doc.engine || {};

    setOrDelete(doc.server, 'host', $('cfg-host').value, false);
    setOrDelete(doc.server, 'port', $('cfg-port').value, true);
    setOrDelete(doc.server, 'max-loaded-models', $('cfg-max-loaded').value, true);
    setOrDelete(doc.server, 'model-cache-mib', $('cfg-model-cache').value, true);
    setOrDelete(doc.server, 'web-host', $('cfg-web-host').value, false);
    setOrDelete(doc.server, 'web-port', $('cfg-web-port').value, true);
    setOrDelete(doc.server, 'max-queue', $('cfg-max-queue').value, true);
    setOrDelete(doc.server, 'queue-timeout', $('cfg-queue-timeout').value, true);
    setBoolOrDelete(doc.server, 'no-ui', $('cfg-no-ui').checked);
    setBoolOrDelete(doc.server, 'lazy', $('cfg-lazy').checked);
    setBoolOrDelete(doc.server, 'force-call-on-reopen', $('cfg-force-call').checked);

    setOrDelete(doc.engine, 'kv', $('eng-kv').value, false);
    setOrDelete(doc.engine, 'max-context', $('eng-max-ctx').value, true);
    setOrDelete(doc.engine, 'kv-resident', $('eng-kv-res').value, true);
    setOrDelete(doc.engine, 'max-running', $('eng-max-run').value, true);
    setOrDelete(doc.engine, 'vram-reserve-mib', $('eng-vram-res').value, true);
    setOrDelete(doc.engine, 'ram-reserve-mib', $('eng-ram-res').value, true);
    setOrDelete(doc.engine, 'ple-io', $('eng-ple-io').value, false);
    setOrDelete(doc.engine, 'drafter', $('eng-drafter').value, false);
    setOrDelete(doc.engine, 'vision', $('eng-vision').value, false);
    setOrDelete(doc.engine, 'idle-sleep', $('eng-idle-sleep').value, true);
    setOrDelete(doc.engine, 'idle-unload', $('eng-idle-unload').value, true);
    setOrDelete(doc.engine, 'conversation-cache-disk-mib', $('eng-conv-disk').value, true);
    setOrDelete(doc.engine, 'conversation-cache-dir', $('eng-conv-dir').value, false);
    setOrDelete(doc.engine, 'answer-room', $('eng-answer-room').value, true);
    setOrDelete(doc.engine, 'relaxed-drafting', $('eng-relaxed').value, true);
    setOrDelete(doc.engine, 'route-tail-skip', $('eng-tail-skip').value, true);
    setBoolOrDelete(doc.engine, 'fit-max-tokens', $('eng-fit-max').checked);

    const existing = doc.models || [];
    const cards = [...document.querySelectorAll('#cfg-models-list .model-cfg-card')];
    doc.models = cards.map((card, i) => {
      const base = existing[i] ? structuredClone(existing[i]) : {};
      card.querySelectorAll('[data-k]').forEach((inp) => {
        const key = inp.dataset.k;
        setOrDelete(base, key, inp.value, key === 'max-context');
      });
      return base;
    });
    return doc;
  }

  function currentConfigPayload() {
    if (cfgMode === 'raw') return { raw: $('cfg-raw-text').value };
    return { doc: collectConfigFromForm() };
  }

  function renderPreflight(res) {
    const box = $('cfg-preflight-box');
    box.hidden = false;
    renderLossyBadge(res.lossy_flags || []);
    const header = res.ok
      ? '<div class="btn-row"><span class="pill ok">Preflight passed</span><span class="mono-meta">config check + basalt doctor OK</span></div>'
      : '<div class="btn-row"><span class="pill err">Preflight failed</span><span class="mono-meta">Fix errors below before saving</span></div>';
    const errs = (res.config_errors || []).map((e) =>
      `<div class="check-item"><span class="tag-fail">[config]</span><span>${esc(e.path ? e.path + ': ' : '')}${esc(e.message)}</span></div>`
    ).join('');
    const checks = (res.doctor_checks || []).map((c) => {
      const cls = c.status === 'ok' ? 'tag-ok' : c.status === 'warn' ? 'tag-warn' : 'tag-fail';
      return `<div class="check-item"><span class="${cls}">[${esc(c.status)}]</span><span>${esc(c.id)}: ${esc(c.message)}</span></div>`;
    }).join('');
    box.innerHTML = header + errs + checks;
  }

  $('cfg-mode-form').addEventListener('click', () => {
    if (cfgMode === 'form') return;
    try {
      cfgDoc = JSON.parse(stripJSONC($('cfg-raw-text').value));
      populateConfigForm(cfgDoc);
    } catch (err) {
      showNotice('Fix JSON syntax in Raw view before switching to Form view: ' + err.message, true);
      return;
    }
    cfgMode = 'form';
    $('cfg-mode-form').setAttribute('aria-pressed', 'true');
    $('cfg-mode-raw').setAttribute('aria-pressed', 'false');
    $('cfg-form-pane').hidden = false;
    $('cfg-raw-pane').hidden = true;
  });

  $('cfg-mode-raw').addEventListener('click', () => {
    if (cfgMode === 'raw') return;
    cfgDoc = collectConfigFromForm();
    $('cfg-raw-text').value = JSON.stringify(cfgDoc, null, 2) + '\n';
    cfgMode = 'raw';
    $('cfg-mode-form').setAttribute('aria-pressed', 'false');
    $('cfg-mode-raw').setAttribute('aria-pressed', 'true');
    $('cfg-form-pane').hidden = true;
    $('cfg-raw-pane').hidden = false;
  });

  $('btn-add-model').addEventListener('click', () => {
    cfgDoc = collectConfigFromForm();
    cfgDoc.models = cfgDoc.models || [];
    cfgDoc.models.push({ model: '' });
    renderConfigModels(cfgDoc.models);
  });

  $('cfg-models-list').addEventListener('click', (e) => {
    const rm = e.target.closest('[data-rm-model]');
    if (!rm) return;
    cfgDoc = collectConfigFromForm();
    cfgDoc.models.splice(Number(rm.dataset.rmModel), 1);
    renderConfigModels(cfgDoc.models);
  });

  $('btn-cfg-validate').addEventListener('click', async () => {
    $('btn-cfg-validate').disabled = true;
    try {
      const res = await api('config/validate', { method: 'POST', body: currentConfigPayload() });
      renderPreflight(res);
    } catch (err) { showNotice(err.message, true); }
    finally { $('btn-cfg-validate').disabled = false; }
  });

  $('btn-cfg-save').addEventListener('click', async () => {
    $('btn-cfg-save').disabled = true;
    try {
      const res = await api('config/save', { method: 'POST', body: currentConfigPayload() });
      renderPreflight(res.preflight);
      $('btn-cfg-restore').hidden = !res.has_backup;
      showNotice(res.service_active
        ? 'Config saved (previous version backed up to .bak). Restart Basalt-Ada to apply changes.'
        : 'Config saved (previous version backed up to .bak).', false);
      await loadConfig();
      refreshOverview(true);
    } catch (err) {
      if (err.payload?.preflight) renderPreflight(err.payload.preflight);
      showNotice(err.message, true);
    } finally {
      $('btn-cfg-save').disabled = false;
    }
  });

  $('btn-cfg-restore').addEventListener('click', async () => {
    const confirmed = await confirmAction({
      title: 'Restore basalt_config.json from .bak?',
      details: 'Replaces the active config with the last saved backup (current file swaps into .bak).',
      okLabel: 'Restore',
    });
    if (!confirmed) return;
    try {
      await api('config/restore', { method: 'POST' });
      showNotice('Restored basalt_config.json from .bak. Restart Basalt-Ada if active.', false);
      await loadConfig();
      refreshOverview(true);
    } catch (err) { showNotice(err.message, true); }
  });

  // ==================== VERSION MANAGER & COMPANION SELF-UPDATE ====================
  async function loadReleases() {
    try {
      const [relData, compData] = await Promise.all([api('releases'), api('companion/update')]);
      state.releasesData = relData;
      state.companionData = compData;
      renderReleases();
    } catch (err) { showNotice(err.message, true); }
  }

  function renderReleases() {
    const data = state.releasesData || state.overview?.install;
    if (data) {
      $('install-meta').innerHTML = `
        <div>Root: <code>${esc(data.install_root || '—')}</code></div>
        <div>Active: <strong>${esc(data.current_tag || '—')}</strong> ${data.engine_version ? `<span class="mono-meta">(${esc(data.engine_version)})</span>` : ''}</div>`;

      const installed = data.installed || [];
      $('installed-list').innerHTML = installed.length
        ? installed.map((v) => `
            <div class="rel-row">
              <div>
                <strong>${esc(v.tag)}</strong>
                ${v.active ? '<span class="pill ok">current</span>' : ''}
                <div class="model-path">${esc(v.path)}</div>
              </div>
              ${v.active ? '' : `<div class="btn-row">
                <button type="button" class="btn q xs" data-rel-rollback="${esc(v.tag)}">Rollback</button>
                <button type="button" class="btn danger xs" data-rel-delete="${esc(v.tag)}" data-rel-path="${esc(v.path)}">Delete</button>
              </div>`}
            </div>`).join('')
        : '<div class="dim">No versioned Basalt-Ada folders found under install root.</div>';

      const rels = data.releases || [];
      if (data.checked_at) {
        $('releases-note').textContent = `Cached from GitHub at ${new Date(data.checked_at).toLocaleTimeString('en-GB')} (${rels.length} Linux x64 release(s)).`;
      }
      const installedTags = new Set(installed.map((v) => v.tag));
      $('releases-list').innerHTML = rels.length
        ? rels.map((r) => `
            <div class="rel-row">
              <div>
                <strong>${esc(r.tag)}</strong>
                <span class="mono-meta">${fmtBytes(r.asset_size)}</span>
                ${r.tag === data.current_tag ? '<span class="pill ok">active</span>' : installedTags.has(r.tag) ? '<span class="chip">on disk</span>' : ''}
              </div>
              <button type="button" class="btn xs" data-rel-install="${esc(r.tag)}">${installedTags.has(r.tag) ? 'Reinstall & Switch' : 'Install & Switch'}</button>
            </div>`).join('')
        : '<div class="dim">Click "Check Basalt-Ada Releases" to query GitHub.</div>';
    }

    const comp = state.companionData || state.overview?.companion;
    if (comp) {
      let meta = `Installed: ${comp.current_version || 'dev'}`;
      if (comp.latest) {
        meta += comp.update_ready
          ? ` · Update available: ${comp.latest.tag} (${fmtBytes(comp.latest.asset_size)})`
          : ` · Up to date (${comp.latest.tag})`;
      }
      $('companion-ver-meta').textContent = meta;
      $('btn-apply-companion').hidden = !comp.update_ready;
    }
  }

  $('btn-check-releases').addEventListener('click', async () => {
    $('btn-check-releases').disabled = true;
    try {
      state.releasesData = await api('releases/check', { method: 'POST' });
      renderReleases();
    } catch (err) { showNotice(err.message, true); }
    finally { $('btn-check-releases').disabled = false; }
  });

  $('releases-list').addEventListener('click', async (e) => {
    const btn = e.target.closest('[data-rel-install]');
    if (!btn) return;
    const tag = btn.dataset.relInstall;
    const restart = $('rel-restart-opt').checked;
    const confirmed = await confirmAction({
      title: `Install & switch to Basalt-Ada ${tag}?`,
      details: `Downloads ${tag}, runs uv sync --locked + basalt doctor, and flips the current symlink.${restart ? ' Active basalt.service will restart.' : ''}`,
      okLabel: 'Install & Switch',
    });
    if (!confirmed) return;
    try {
      const job = await api('releases/install', { method: 'POST', body: { tag, restart } });
      await refreshOverview(true);
      watchJob(job.id);
    } catch (err) { showNotice(err.message, true); }
  });

  $('installed-list').addEventListener('click', async (e) => {
    const rb = e.target.closest('[data-rel-rollback]');
    if (rb) {
      const tag = rb.dataset.relRollback;
      const restart = $('rel-restart-opt').checked;
      const confirmed = await confirmAction({
        title: `Rollback to Basalt-Ada ${tag}?`,
        details: `Runs basalt doctor on ${tag} and switches current symlink back.${restart ? ' Active basalt.service will restart.' : ''}`,
        okLabel: 'Rollback',
      });
      if (!confirmed) return;
      try {
        await api('releases/rollback', { method: 'POST', body: { tag, restart } });
        showNotice(`Rolled back current symlink to ${tag}.`, false);
        await loadReleases();
        await refreshOverview(true);
      } catch (err) { showNotice(err.message, true); }
      return;
    }
    const del = e.target.closest('[data-rel-delete]');
    if (del) {
      const tag = del.dataset.relDelete;
      const confirmed = await confirmAction({
        title: `Delete Basalt-Ada ${tag}?`,
        details: 'Permanently removes this non-active version folder (and any matching leftover .tar.gz). Active version is untouched.',
        paths: [del.dataset.relPath],
        okLabel: 'Delete',
        danger: true,
      });
      if (!confirmed) return;
      try {
        await api('releases/delete', { method: 'POST', body: { tag } });
        showNotice(`Deleted Basalt-Ada ${tag}.`, false);
        await loadReleases();
        await refreshOverview(true);
        refreshHardware();
      } catch (err) { showNotice(err.message, true); }
    }
  });

  $('btn-check-companion').addEventListener('click', async () => {
    $('btn-check-companion').disabled = true;
    try {
      state.companionData = await api('companion/update/check', { method: 'POST' });
      renderReleases();
    } catch (err) { showNotice(err.message, true); }
    finally { $('btn-check-companion').disabled = false; }
  });

  $('btn-apply-companion').addEventListener('click', async () => {
    const tag = state.companionData?.latest?.tag || 'latest';
    const confirmed = await confirmAction({
      title: `Update Basalt Companion to ${tag}?`,
      details: 'Downloads the prebuilt binary from GitHub Releases, verifies SHA-256, replaces the binary, and restarts basalt-companion.service.',
      okLabel: 'Update & Restart',
    });
    if (!confirmed) return;
    $('btn-apply-companion').disabled = true;
    try {
      await api('companion/update/apply', { method: 'POST' });
      showNotice(`Updated to ${tag}. Restarting Basalt Companion — page will reload in 3 seconds…`, false);
      setTimeout(() => window.location.reload(), 3000);
    } catch (err) {
      showNotice(err.message, true);
      $('btn-apply-companion').disabled = false;
    }
  });

  return { renderAll, renderCacheBreakdown, loadConfig, loadReleases, addModelToConfig };
})();
