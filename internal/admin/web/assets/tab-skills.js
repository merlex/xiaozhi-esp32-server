import { apiFetch, esc } from './api.js';
import { t } from './i18n/index.js';

const TYPE_META = {
  news: { labelKey: 'skills.type.news', badge: 'badge-info', descKey: 'skills.type.newsDesc' },
  radio: { labelKey: 'skills.type.radio', badge: 'badge-ok', descKey: 'skills.type.radioDesc' },
  weather: { labelKey: 'skills.type.weather', badge: 'badge-info', descKey: 'skills.type.weatherDesc' },
  search: { labelKey: 'skills.type.search', badge: 'badge-warn', descKey: 'skills.type.searchDesc' },
  mcp: { labelKey: 'skills.type.mcp', badge: 'badge-muted', descKey: 'skills.type.mcpDesc' },
};

const uiState = {
  search: '',
  typeFilter: 'all',
  statusFilter: 'all',
};

function sameJSON(a, b) {
  return JSON.stringify(a ?? null) === JSON.stringify(b ?? null);
}

function sameArray(a, b) {
  return sameJSON(a || [], b || []);
}

function cloneStation(st) {
  return {
    id: st?.id || '',
    name: st?.name || '',
    url: st?.url || '',
    aliases: [...(st?.aliases || [])],
    enabled: Boolean(st?.enabled),
  };
}

function makeFieldError(field, message) {
  const err = new Error(message);
  err.status = 400;
  err.data = { field_errors: { [field]: message } };
  return err;
}

function planError(field, message) {
  return { error: makeFieldError(field, message) };
}

function pushNote(notes, key) {
  if (key && !notes.includes(key)) notes.push(key);
}

function toolAllowed(allowlist, name) {
  if (!allowlist || allowlist.length === 0) return true;
  return allowlist.some((pat) => {
    const p = String(pat || '').trim();
    if (!p) return false;
    if (p.endsWith('*')) return name.startsWith(p.slice(0, -1));
    return name === p;
  });
}

function buildItems(settings, mcpStatuses) {
  const items = [];
  const mcp = settings.mcp || {};
  const tools = settings.tools || {};
  const media = settings.media || {};
  const allow = mcp.allowed_tools || [];
  const statusMap = {};
  (mcpStatuses || []).forEach((s) => { statusMap[s.name] = s; });

  // 1. News feeds (no per-feed enabled toggle in schema).
  const newsToolOn = mcp.enabled && toolAllowed(allow, 'builtin__news');
  (tools.news?.feeds || []).forEach((url, idx) => {
    items.push({
      id: `news:${idx}`,
      type: 'news',
      title: t('skills.feedTitle', { num: idx + 1 }),
      subtitle: url,
      url,
      statusKey: newsToolOn ? 'active' : 'disabled',
      statusLabel: newsToolOn ? t('skills.feedActive') : t('skills.toolDisabled'),
      statusClass: newsToolOn ? 'badge-ok' : 'badge-muted',
      source: settings.provenance?.['tools.news.feeds']?.origin || 'yaml',
      raw: { url, idx },
    });
  });

  // 2. Radio stations (per-station enabled toggle supported).
  const radioToolOn = mcp.enabled && media.enabled && toolAllowed(allow, 'builtin__play_radio');
  (media.stations || []).forEach((st) => {
    const active = radioToolOn && st.enabled;
    let label = st.enabled ? t('skills.radioEnabled') : t('skills.radioDisabled');
    let cls = st.enabled ? 'badge-ok' : 'badge-muted';
    if (st.enabled && !radioToolOn) {
      label = !media.enabled ? 'media.enabled=false' : t('skills.toolDisabled');
      cls = 'badge-warn';
    }
    items.push({
      id: `radio:${st.id}`,
      type: 'radio',
      title: st.name,
      subtitle: `${st.id} · ${st.url}` + (st.aliases?.length ? ` · ${t('skills.aliases', { list: st.aliases.join(', ') })}` : ''),
      statusKey: active ? 'active' : 'disabled',
      statusLabel: label,
      statusClass: cls,
      source: settings.provenance?.['media.stations']?.origin || 'yaml',
      raw: st,
    });
  });

  // 3. Weather singleton.
  const weatherOn = mcp.enabled && toolAllowed(allow, 'builtin__weather');
  items.push({
    id: 'weather:singleton',
    type: 'weather',
    title: t('skills.weatherTitle'),
    subtitle: t('skills.weatherCitySub', { city: tools.weather?.default_city || t('skills.notSet') }),
    statusKey: weatherOn ? 'active' : 'disabled',
    statusLabel: weatherOn ? t('skills.active') : t('skills.disabledByPolicy'),
    statusClass: weatherOn ? 'badge-ok' : 'badge-muted',
    source: settings.provenance?.['tools.weather.default_city']?.origin || 'default',
    raw: tools.weather || {},
  });

  // 4. Search singleton.
  const sCfg = tools.search || {};
  const sConfigured = sCfg.provider === 'tavily'
    ? Boolean(sCfg.api_key_set)
    : sCfg.provider === 'yandex'
      ? Boolean(sCfg.api_key_set && sCfg.folder_id)
      : false;
  const searchOn = mcp.enabled && sConfigured && toolAllowed(allow, 'builtin__search');
  let searchLabel = t('skills.notConfigured');
  let searchClass = 'badge-muted';
  if (sCfg.provider && !sConfigured) {
    searchLabel = t('skills.missingKeys');
    searchClass = 'badge-warn';
  } else if (sConfigured && !searchOn) {
    searchLabel = t('skills.disabledByPolicy');
    searchClass = 'badge-warn';
  } else if (searchOn) {
    searchLabel = t('skills.activeProvider', { provider: sCfg.provider });
    searchClass = 'badge-ok';
  }
  items.push({
    id: 'search:singleton',
    type: 'search',
    title: t('skills.searchTitle'),
    subtitle: sCfg.provider ? `${t('skills.searchProviderSub', { provider: sCfg.provider })}` + (sCfg.base_url ? ` · ${sCfg.base_url}` : '') : t('skills.searchNoProvider'),
    statusKey: searchOn ? 'active' : (sCfg.provider && !sConfigured ? 'error' : 'disabled'),
    statusLabel: searchLabel,
    statusClass: searchClass,
    source: settings.provenance?.['tools.search.provider']?.origin || 'default',
    raw: sCfg,
  });

  // 5. MCP servers.
  (mcp.servers || []).forEach((srv) => {
    const rt = statusMap[srv.name] || {};
    const st = rt.status || (srv.enabled ? 'pending' : 'disabled');
    let cls = 'badge-muted';
    if (st === 'connected') cls = 'badge-ok';
    else if (st === 'error') cls = 'badge-err';
    else if (st === 'pending' || st === 'reconnecting') cls = 'badge-warn';
    const sub = srv.transport === 'stdio'
      ? `stdio · ${srv.command || ''} ${(srv.args || []).join(' ')}`
      : `http · ${srv.url || ''}`;
    items.push({
      id: `mcp:${srv.name}`,
      type: 'mcp',
      title: srv.name,
      subtitle: sub + (rt.tool_count ? ` · ${t('skills.toolsCount', { count: rt.tool_count })}` : '') + (rt.error ? ` · ${rt.error}` : ''),
      statusKey: st === 'connected' ? 'active' : (st === 'error' || st === 'reconnecting' ? 'error' : 'disabled'),
      statusLabel: st,
      statusClass: cls,
      source: srv.source || 'yaml',
      readOnly: Boolean(srv.read_only),
      raw: srv,
    });
  });

  return items;
}

export async function renderSkills(ctx) {
  const [settings, mcpStatuses, mcpTools] = await Promise.all([
    apiFetch('/admin/api/settings'),
    apiFetch('/admin/api/mcp/servers'),
    apiFetch('/admin/api/mcp/tools'),
  ]);
  if (ctx.isStale()) return;

  let currentSettings = settings;
  const items = buildItems(settings, mcpStatuses);
  const q = uiState.search.trim().toLowerCase();
  const filtered = items.filter((it) => {
    if (uiState.typeFilter !== 'all' && it.type !== uiState.typeFilter) return false;
    if (uiState.statusFilter !== 'all' && it.statusKey !== uiState.statusFilter) return false;
    if (q && !(it.title + ' ' + it.subtitle).toLowerCase().includes(q)) return false;
    return true;
  });

  const types = [
    ['all', t('common.all')],
    ['news', t('skills.type.news')],
    ['radio', t('skills.type.radio')],
    ['weather', t('skills.type.weather')],
    ['search', t('skills.type.search')],
    ['mcp', t('skills.type.mcp')],
  ];

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <button id="sk-add" class="btn btn-primary">${esc(t('skills.addItem'))}</button>
        <button id="sk-global" class="btn btn-secondary">${esc(t('skills.globalSettings'))}</button>
        <button id="sk-catalog" class="btn btn-secondary">${esc(t('skills.toolCatalog', { count: (mcpTools || []).length }))}</button>
      </div>
      <div class="toolbar-group">
        <span class="badge badge-muted mono">rev: ${esc(settings.revision)}</span>
        <button id="sk-reconnect" class="btn btn-secondary">${esc(t('skills.reconnectSessions'))}</button>
        <button id="sk-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <div class="notice notice-info" style="margin:0 0 14px">
      ${t('skills.notice', { file: esc(settings.settings_file) })}
    </div>

    <div class="toolbar" style="margin-bottom:12px">
      <div class="pill-group">
        ${types.map(([k, l]) => `<button type="button" class="pill ${uiState.typeFilter === k ? 'active' : ''}" data-type="${k}">${esc(l)}</button>`).join('')}
      </div>
      <div class="toolbar-group">
        <input id="sk-search" type="text" placeholder="${esc(t('skills.searchPlaceholder'))}" value="${esc(uiState.search)}" style="min-width:210px">
        <select id="sk-status" aria-label="${esc(t('skills.statusFilterAria'))}">
          <option value="all" ${uiState.statusFilter === 'all' ? 'selected' : ''}>${esc(t('skills.statusAll'))}</option>
          <option value="active" ${uiState.statusFilter === 'active' ? 'selected' : ''}>${esc(t('skills.statusActive'))}</option>
          <option value="disabled" ${uiState.statusFilter === 'disabled' ? 'selected' : ''}>${esc(t('skills.statusDisabled'))}</option>
          <option value="error" ${uiState.statusFilter === 'error' ? 'selected' : ''}>${esc(t('skills.statusError'))}</option>
        </select>
      </div>
    </div>

    ${filtered.length === 0 ? `<div class="empty-state"><p>${esc(t('skills.empty'))}</p></div>` : `
      <div class="skill-grid">
        ${filtered.map((it) => renderItemCard(it)).join('')}
      </div>
    `}
  `;

  async function savePatch(buildPatch, successMsg, onConflict, modalId) {
    const stillThisModal = () => (modalId === undefined ? true : ctx.isModalOpen(modalId));
    const send = async (baseSettings) => {
      let plan;
      try {
        plan = await buildPatch(baseSettings);
      } catch (err) {
        return { ok: false, err };
      }
      if (!plan) plan = { patch: {} };
      if (plan.error) return { ok: false, err: plan.error, plan };
      if (plan.noop) return { ok: true, plan, noop: true };
      try {
        const res = await apiFetch('/admin/api/settings', {
          method: 'PATCH',
          body: { expected_revision: baseSettings.revision, ...plan.patch },
        });
        if (res.settings) currentSettings = res.settings;
        return { ok: true, res, plan };
      } catch (err) {
        return { ok: false, err, plan };
      }
    };
    const finish = (result, rebased) => {
      if (modalId !== undefined && ctx.isModalOpen(modalId)) {
        ctx.setDirty(false);
        ctx.closeModal(modalId);
      }
      let msg = result.plan?.message || successMsg || t('skills.savedDefault');
      if (rebased) {
        msg += ' ' + t('skills.conflictRebased');
        if (result.plan?.notes?.length) {
          msg += ' ' + t('skills.conflictAlsoChanged', { fields: result.plan.notes.join(', ') });
        }
      }
      if (!ctx.isStale()) {
        ctx.showNotice(msg, rebased ? 'warn' : 'ok');
        if (!ctx.isModalOpen() && !ctx.isDirty()) ctx.refresh();
      }
      return result;
    };

    const first = await send(currentSettings);
    if (first.ok) return finish(first, false);
    if (first.err?.status !== 409) return first;

    let fresh;
    try {
      fresh = await apiFetch('/admin/api/settings');
    } catch (err) {
      return { ok: false, err };
    }
    currentSettings = fresh;
    const second = await send(fresh);
    if (second.ok) return finish(second, true);
    if (second.err) {
      const suffix = second.plan?.notes?.length
        ? ' ' + t('skills.conflictAlsoChanged', { fields: second.plan.notes.join(', ') })
        : '';
      if (second.err.status === 409) {
        second.err.message = t('skills.conflictRetry') + suffix;
      } else {
        second.err.message = `${second.err.message}${suffix}`;
      }
    }
    if (onConflict && stillThisModal() && !ctx.isStale()) onConflict(second.err);
    return second;
  }

  ctx.container.querySelector('#sk-refresh')?.addEventListener('click', () => ctx.refresh());
  ctx.container.querySelector('#sk-reconnect')?.addEventListener('click', async () => {
    if (!confirm(t('skills.reconnectConfirm'))) return;
    try {
      const r = await apiFetch('/admin/api/sessions/disconnect', { method: 'POST' });
      if (!ctx.isStale()) ctx.showNotice(t('skills.reconnectedNotice', { count: r.disconnected || 0 }), 'ok');
    } catch (e) {
      if (!ctx.isStale()) ctx.showNotice(e.message, 'err');
    }
  });
  ctx.container.querySelector('#sk-add')?.addEventListener('click', () => openTypePicker(ctx, currentSettings, savePatch));
  ctx.container.querySelector('#sk-global')?.addEventListener('click', () => openGlobalSettings(ctx, currentSettings, savePatch));
  ctx.container.querySelector('#sk-catalog')?.addEventListener('click', () => openCatalogModal(ctx, mcpTools || []));

  ctx.container.querySelectorAll('[data-type]').forEach((btn) =>
    btn.addEventListener('click', () => {
      uiState.typeFilter = btn.dataset.type;
      ctx.refresh();
    })
  );
  ctx.container.querySelector('#sk-status')?.addEventListener('change', (e) => {
    uiState.statusFilter = e.target.value;
    ctx.refresh();
  });
  let searchTimer;
  ctx.container.querySelector('#sk-search')?.addEventListener('input', (e) => {
    uiState.search = e.target.value;
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => ctx.refresh(), 180);
  });

  ctx.container.querySelectorAll('[data-act]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const act = btn.dataset.act;
      const id = btn.dataset.id;
      const item = items.find((x) => x.id === id);
      if (!item) return;
      if (act === 'edit') {
        if (item.type === 'news') openNewsForm(ctx, currentSettings, item.raw, savePatch);
        if (item.type === 'radio') openRadioForm(ctx, currentSettings, item.raw, savePatch);
        if (item.type === 'weather') openWeatherForm(ctx, currentSettings, savePatch);
        if (item.type === 'search') openSearchForm(ctx, currentSettings, savePatch);
        if (item.type === 'mcp') openMCPForm(ctx, currentSettings, item.raw, savePatch);
      } else if (act === 'test') {
        openQuickTest(ctx, item);
      } else if (act === 'toggle-radio') {
        const orig = cloneStation(item.raw);
        const build = (fresh) => {
          const fr = (fresh.media?.stations || []).find((s) => s.id === orig.id);
          if (!fr) return planError(`media.stations.${orig.id}`, t('skills.conflict.stationMissing', { id: orig.id }));
          const notes = [];
          if (!sameJSON(fr, orig)) pushNote(notes, `media.stations.${orig.id}`);
          const desired = !orig.enabled;
          if (Boolean(fr.enabled) === desired) return { noop: true, notes };
          return {
            patch: { media: { station_ops: [{ op: 'update', id: orig.id, enabled: desired }] } },
            notes,
          };
        };
        const r = await savePatch(build, t('skills.stationUpdated', { name: item.raw.name }));
        if (!r.ok) ctx.showNotice(r.err.message, 'err');
      } else if (act === 'toggle-mcp') {
        const orig = JSON.parse(JSON.stringify(item.raw));
        const build = (fresh) => {
          const fr = (fresh.mcp?.servers || []).find((s) => s.name === orig.name);
          if (!fr) return planError(`mcp.servers.${orig.name}`, t('skills.conflict.mcpMissing', { name: orig.name }));
          const notes = [];
          if (!sameJSON(fr, orig)) pushNote(notes, `mcp.servers.${orig.name}`);
          const desired = !orig.enabled;
          if (Boolean(fr.enabled) === desired) return { noop: true, notes };
          return {
            patch: { mcp: { servers: [{ op: 'patch', name: orig.name, enabled: desired }] } },
            notes,
          };
        };
        const r = await savePatch(build, t('skills.mcpUpdated', { name: item.raw.name }));
        if (!r.ok) ctx.showNotice(r.err.message, 'err');
      } else if (act === 'delete') {
        if (!confirm(t('skills.confirmDelete', { title: item.title }))) return;
        let build = null;
        if (item.type === 'news') {
          const origUrl = item.raw.url;
          const originalFeeds = [...(settings.tools?.news?.feeds || [])];
          build = (fresh) => {
            const freshFeeds = [...(fresh.tools?.news?.feeds || [])];
            const notes = [];
            if (!sameArray(originalFeeds, freshFeeds)) pushNote(notes, 'tools.news.feeds');
            if (!freshFeeds.includes(origUrl)) return { noop: true, notes };
            return {
              patch: { tools: { news: { feed_ops: [{ op: 'remove', url: origUrl }] } } },
              notes,
            };
          };
        } else if (item.type === 'radio') {
          const orig = cloneStation(item.raw);
          const originalStations = settings.media?.stations || [];
          build = (fresh) => {
            const freshStations = fresh.media?.stations || [];
            const notes = [];
            if (!sameJSON(originalStations, freshStations)) pushNote(notes, 'media.stations');
            const fr = freshStations.find((s) => s.id === orig.id);
            if (!fr) return { noop: true, notes };
            if (!sameJSON(fr, orig)) pushNote(notes, `media.stations.${orig.id}`);
            return {
              patch: { media: { station_ops: [{ op: 'delete', id: orig.id }] } },
              notes,
            };
          };
        } else if (item.type === 'mcp') {
          const orig = JSON.parse(JSON.stringify(item.raw));
          build = (fresh) => {
            const notes = [];
            const fr = (fresh.mcp?.servers || []).find((s) => s.name === orig.name);
            if (!fr) return { noop: true, notes };
            if (!sameJSON(fr, orig)) pushNote(notes, `mcp.servers.${orig.name}`);
            return {
              patch: { mcp: { servers: [{ op: 'delete', name: orig.name }] } },
              notes,
            };
          };
        }
        if (build) {
          const r = await savePatch(build, t('skills.deleted', { title: item.title }));
          if (!r.ok) ctx.showNotice(r.err.message, 'err');
        }
      }
    });
  });
}

function renderItemCard(it) {
  const tm = TYPE_META[it.type];
  const actions = [];
  if (it.type === 'mcp' && it.readOnly) {
    actions.push(`<span class="badge badge-muted">${esc(t('common.readOnlyYaml'))}</span>`);
  } else {
    actions.push(`<button class="btn btn-sm btn-secondary" data-act="edit" data-id="${esc(it.id)}">${esc(t('common.edit'))}</button>`);
    if (it.type === 'news' || it.type === 'radio' || it.type === 'weather' || it.type === 'search' || (it.type === 'mcp' && !it.readOnly)) {
      actions.push(`<button class="btn btn-sm" data-act="test" data-id="${esc(it.id)}">${esc(t('common.test'))}</button>`);
    }
    if (it.type === 'radio') {
      actions.push(`<button class="btn btn-sm" data-act="toggle-radio" data-id="${esc(it.id)}">${esc(it.raw.enabled ? t('common.disable') : t('common.enable'))}</button>`);
    }
    if (it.type === 'mcp' && !it.readOnly) {
      actions.push(`<button class="btn btn-sm" data-act="toggle-mcp" data-id="${esc(it.id)}">${esc(it.raw.enabled ? t('common.disable') : t('common.enable'))}</button>`);
    }
    if (it.type === 'news' || it.type === 'radio' || (it.type === 'mcp' && !it.readOnly)) {
      actions.push(`<button class="btn btn-sm btn-danger" data-act="delete" data-id="${esc(it.id)}">${esc(t('common.delete'))}</button>`);
    }
  }

  return `
    <article class="skill-card">
      <div class="skill-top">
        <div>
          <div class="skill-badges" style="margin-bottom:5px">
            <span class="badge ${tm.badge}">${esc(t(tm.labelKey))}</span>
            <span class="badge ${it.statusClass}">${esc(it.statusLabel)}</span>
            <span class="badge badge-muted">${esc(it.source)}</span>
          </div>
          <div class="skill-title">${esc(it.title)}</div>
        </div>
      </div>
      <div class="skill-meta">${esc(it.subtitle)}</div>
      <div class="skill-actions">${actions.join('')}</div>
    </article>
  `;
}

function openTypePicker(ctx, settings, savePatch) {
  const html = `
    <div class="type-picker">
      ${Object.entries(TYPE_META).map(([k, m]) => `
        <button type="button" class="type-tile" data-pick="${k}">
          <strong>${esc(t(m.labelKey))}</strong>
          <span>${esc(t(m.descKey))}</span>
        </button>
      `).join('')}
    </div>
    <div class="modal-footer">
      <button type="button" class="btn" id="tp-cancel">${esc(t('common.cancel'))}</button>
    </div>
  `;
  ctx.openModal(t('skills.addModalTitle'), html);
  document.getElementById('tp-cancel').onclick = ctx.closeModal;
  document.querySelectorAll('[data-pick]').forEach((b) => {
    b.onclick = () => {
      const k = b.dataset.pick;
      if (k === 'news') openNewsForm(ctx, settings, null, savePatch);
      if (k === 'radio') openRadioForm(ctx, settings, null, savePatch);
      if (k === 'weather') openWeatherForm(ctx, settings, savePatch);
      if (k === 'search') openSearchForm(ctx, settings, savePatch);
      if (k === 'mcp') openMCPForm(ctx, settings, null, savePatch);
    };
  });
}

function attachDirty(ctx, form) {
  form.querySelectorAll('input, select, textarea').forEach((el) => {
    el.addEventListener('input', () => ctx.setDirty(true));
    el.addEventListener('change', () => ctx.setDirty(true));
  });
}

function showFormErr(el, err) {
  if (!el) return;
  if (err?.data?.field_errors) {
    el.innerHTML = Object.entries(err.data.field_errors)
      .map(([k, v]) => `<div><code>${esc(k)}</code>: ${esc(v)}</div>`)
      .join('');
  } else {
    el.textContent = err?.message || String(err);
  }
  el.classList.remove('hidden');
}

function showConflictBanner(bannerEl, err, ctx) {
  if (!bannerEl) return;
  bannerEl.classList.remove('hidden');
  bannerEl.textContent = err?.message || t('skills.conflictBanner');
}

function originBadge(settings, fieldKey) {
  const meta = settings?.provenance?.[fieldKey];
  if (!meta) return '';
  const originClass = {
    default: 'badge-muted',
    yaml: 'badge-info',
    overlay: 'badge-ok',
    env: 'badge-warn',
  };
  const label = t(`config.origin.${meta.origin}`) || meta.origin;
  const cls = originClass[meta.origin] || 'badge-muted';
  return `<span class="badge ${cls}" title="${esc(t('skills.originLabel'))}: ${esc(fieldKey)}">${esc(label)}</span>`;
}

function resettableFields(settings, keys) {
  const prov = settings?.provenance || {};
  return (keys || []).filter((k) => {
    const m = prov[k];
    return Boolean(m && m.origin === 'overlay' && !m.env_locked);
  });
}

function resetBtnHTML(id, fields) {
  if (!fields || fields.length === 0) return '';
  return `<button type="button" class="btn btn-danger" id="${esc(id)}">${esc(t('skills.resetToYaml'))}</button>`;
}

function wireResetBtn(id, fields, errEl, confEl, savePatch, ctx, modalId) {
  const btn = document.getElementById(id);
  if (!btn || !fields || fields.length === 0) return;
  btn.onclick = async () => {
    if (!confirm(t('skills.resetConfirm'))) return;
    if (errEl) errEl.classList.add('hidden');
    const build = (fresh) => {
      const still = resettableFields(fresh, fields);
      if (still.length === 0) return { noop: true };
      return { patch: { reset_fields: still }, message: t('skills.resetDone') };
    };
    const r = await savePatch(build, t('skills.resetDone'), (err) => showConflictBanner(confEl, err), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openNewsForm(ctx, settings, existing, savePatch) {
  const isEdit = Boolean(existing);
  const originalFeeds = [...(settings.tools?.news?.feeds || [])];
  const originalUrl = existing?.url || '';
  const resetKeys = resettableFields(settings, ['tools.news.feeds']);
  const html = `
    <div id="nf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="nf-form" class="form-grid">
      <div class="form-row">
        <label for="nf-url">${esc(t('skills.news.urlLabel'))} ${originBadge(settings, 'tools.news.feeds')}</label>
        <input id="nf-url" type="url" required placeholder="https://example.com/rss.xml" value="${esc(existing?.url || '')}">
        <span class="field-hint">${esc(t('skills.news.hint'))}</span>
      </div>
      <div id="nf-test-out" class="muted"></div>
      <div id="nf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('nf-reset', resetKeys)}
        <button type="button" class="btn btn-secondary" id="nf-test">${esc(t('skills.news.testBtn'))}</button>
        <button type="button" class="btn" id="nf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(isEdit ? t('skills.news.editTitle') : t('skills.news.addTitle'), html, () => ctx.setDirty(false));
  const form = document.getElementById('nf-form');
  const errEl = document.getElementById('nf-err');
  const testOut = document.getElementById('nf-test-out');
  const confEl = document.getElementById('nf-conflict');
  attachDirty(ctx, form);
  wireResetBtn('nf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);
  document.getElementById('nf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };

  document.getElementById('nf-test').onclick = async () => {
    const url = document.getElementById('nf-url').value.trim();
    testOut.textContent = t('skills.news.testing');
    try {
      const r = await apiFetch('/admin/api/settings/test', { method: 'POST', body: { type: 'news', url } });
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = r.ok
        ? `<span class="badge badge-ok">OK</span> ${esc(r.feed_title || '')} · ${esc(t('skills.news.itemsCount', { count: r.item_count }))} · ${esc(Number(r.latency_ms || 0).toFixed(0))} ${esc(t('common.ms'))}`
        : `<span class="field-err">${esc(t('skills.diag.error', { err: r.error }))}</span>`;
    } catch (e) {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  };

  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const url = document.getElementById('nf-url').value.trim();
    const build = (fresh) => {
      const freshFeeds = [...(fresh.tools?.news?.feeds || [])];
      const notes = [];
      if (!sameArray(originalFeeds, freshFeeds)) pushNote(notes, 'tools.news.feeds');
      if (!isEdit) {
        if (freshFeeds.includes(url)) {
          return planError('tools.news.feeds', t('skills.conflict.feedExists'));
        }
        return {
          patch: { tools: { news: { feed_ops: [{ op: 'add', url }] } } },
          notes,
        };
      }
      if (url === originalUrl) return { noop: true, notes };
      if (!freshFeeds.includes(originalUrl)) {
        return planError('tools.news.feeds', t('skills.conflict.feedMissing'));
      }
      if (freshFeeds.includes(url)) {
        return planError('tools.news.feeds', t('skills.conflict.feedExists'));
      }
      return {
        patch: {
          tools: {
            news: {
              feed_ops: [
                { op: 'remove', url: originalUrl },
                { op: 'add', url },
              ],
            },
          },
        },
        notes,
      };
    };
    const r = await savePatch(build, t('skills.news.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openRadioForm(ctx, settings, existing, savePatch) {
  const isEdit = Boolean(existing);
  const originalStation = isEdit ? cloneStation(existing) : null;
  const originalStations = settings.media?.stations || [];
  const resetKeys = resettableFields(settings, ['media.stations']);
  const html = `
    <div id="rf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="rf-form" class="form-grid">
      <div class="form-row">
        <label for="rf-id">${esc(t('skills.radio.idLabel'))} ${originBadge(settings, 'media.stations')}</label>
        <input id="rf-id" type="text" required ${isEdit ? 'disabled' : ''} placeholder="jazz-fm" value="${esc(existing?.id || '')}">
      </div>
      <div class="form-row">
        <label for="rf-name">${esc(t('skills.radio.nameLabel'))}</label>
        <input id="rf-name" type="text" required placeholder="Jazz FM" value="${esc(existing?.name || '')}">
      </div>
      <div class="form-row">
        <label for="rf-url">${esc(t('skills.radio.urlLabel'))}</label>
        <input id="rf-url" type="url" required placeholder="https://example.com/stream.mp3" value="${esc(existing?.url || '')}">
        <span class="field-hint">${esc(t('skills.radio.urlHint'))}</span>
      </div>
      <div class="form-row">
        <label for="rf-aliases">${esc(t('skills.radio.aliasesLabel'))}</label>
        <input id="rf-aliases" type="text" placeholder="${esc(t('skills.radio.aliasesPlaceholder'))}" value="${esc((existing?.aliases || []).join(', '))}">
      </div>
      <label class="form-inline"><input id="rf-enabled" type="checkbox" ${existing ? (existing.enabled ? 'checked' : '') : 'checked'}> ${esc(t('skills.radio.enabledLabel'))}</label>
      <div id="rf-test-out" class="muted"></div>
      <div id="rf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('rf-reset', resetKeys)}
        <button type="button" class="btn btn-secondary" id="rf-test">${esc(t('skills.radio.testBtn'))}</button>
        <button type="button" class="btn" id="rf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(isEdit ? t('skills.radio.editTitle') : t('skills.radio.addTitle'), html, () => ctx.setDirty(false));
  const form = document.getElementById('rf-form');
  const errEl = document.getElementById('rf-err');
  const testOut = document.getElementById('rf-test-out');
  const confEl = document.getElementById('rf-conflict');
  attachDirty(ctx, form);
  wireResetBtn('rf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);
  document.getElementById('rf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };

  document.getElementById('rf-test').onclick = async () => {
    const url = document.getElementById('rf-url').value.trim();
    testOut.textContent = t('skills.radio.testing');
    try {
      const r = await apiFetch('/admin/api/settings/test', { method: 'POST', body: { type: 'radio', url } });
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = r.ok
        ? `<span class="badge badge-ok">MP3 OK</span> ${esc(Number(r.latency_ms || 0).toFixed(0))} ${esc(t('common.ms'))}`
        : `<span class="field-err">${esc(t('skills.diag.error', { err: r.error }))}</span>`;
    } catch (e) {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  };

  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const st = {
      id: document.getElementById('rf-id').value.trim(),
      name: document.getElementById('rf-name').value.trim(),
      url: document.getElementById('rf-url').value.trim(),
      aliases: document.getElementById('rf-aliases').value.split(',').map((s) => s.trim()).filter(Boolean),
      enabled: document.getElementById('rf-enabled').checked,
    };
    const build = (fresh) => {
      const freshStations = fresh.media?.stations || [];
      const notes = [];
      if (!sameJSON(originalStations, freshStations)) pushNote(notes, 'media.stations');
      if (!isEdit) {
        if (freshStations.some((s) => s.id === st.id)) {
          return planError(`media.stations.${st.id}.id`, t('skills.conflict.stationExists'));
        }
        return {
          patch: {
            media: {
              station_ops: [{
                op: 'create',
                id: st.id,
                name: st.name,
                url: st.url,
                aliases: st.aliases,
                enabled: st.enabled,
              }],
            },
          },
          notes,
        };
      }
      const fr = freshStations.find((s) => s.id === originalStation.id);
      if (!fr) {
        return planError(`media.stations.${originalStation.id}`, t('skills.conflict.stationMissing'));
      }
      const op = { op: 'update', id: originalStation.id };
      if (st.name !== originalStation.name) op.name = st.name;
      if (st.url !== originalStation.url) op.url = st.url;
      if (!sameArray(st.aliases, originalStation.aliases)) op.aliases = st.aliases;
      if (st.enabled !== originalStation.enabled) op.enabled = st.enabled;
      const changedKeys = Object.keys(op).filter((k) => k !== 'op' && k !== 'id');
      if (changedKeys.length === 0) return { noop: true, notes };
      changedKeys.forEach((k) => {
        if (!sameJSON(fr[k], originalStation[k])) pushNote(notes, `media.stations.${originalStation.id}.${k}`);
      });
      return { patch: { media: { station_ops: [op] } }, notes };
    };
    const r = await savePatch(build, t('skills.radio.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openWeatherForm(ctx, settings, savePatch) {
  const originalCity = settings.tools?.weather?.default_city || '';
  const resetKeys = resettableFields(settings, ['tools.weather.default_city']);
  const html = `
    <div id="wf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="wf-form" class="form-grid">
      <div class="notice notice-info" style="margin:0">${t('skills.weather.info')}</div>
      <div class="form-row">
        <label for="wf-city">${esc(t('skills.weather.cityLabel'))} ${originBadge(settings, 'tools.weather.default_city')}</label>
        <input id="wf-city" type="text" value="${esc(settings.tools.weather.default_city || '')}" placeholder="${esc(t('skills.weather.cityPlaceholder'))}">
      </div>
      <div id="wf-test-out" class="muted"></div>
      <div id="wf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('wf-reset', resetKeys)}
        <button type="button" class="btn btn-secondary" id="wf-test">${esc(t('skills.weather.testBtn'))}</button>
        <button type="button" class="btn" id="wf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(t('skills.weather.title'), html, () => ctx.setDirty(false));
  const form = document.getElementById('wf-form');
  const errEl = document.getElementById('wf-err');
  const testOut = document.getElementById('wf-test-out');
  const confEl = document.getElementById('wf-conflict');
  attachDirty(ctx, form);
  wireResetBtn('wf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);
  document.getElementById('wf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };
  document.getElementById('wf-test').onclick = async () => {
    const city = document.getElementById('wf-city').value.trim();
    testOut.textContent = t('skills.weather.testing');
    try {
      const r = await apiFetch('/admin/api/settings/test', { method: 'POST', body: { type: 'weather', city } });
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = r.ok
        ? `<span class="badge badge-ok">OK</span> ${esc(r.summary || r.resolved_place)}`
        : `<span class="field-err">${esc(t('skills.diag.error', { err: r.error }))}</span>`;
    } catch (e) {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  };
  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const city = document.getElementById('wf-city').value.trim();
    const build = (fresh) => {
      const freshCity = fresh.tools?.weather?.default_city || '';
      const notes = [];
      if (freshCity !== originalCity) pushNote(notes, 'tools.weather.default_city');
      if (city === originalCity) return { noop: true, notes };
      return { patch: { tools: { weather: { default_city: city } } }, notes };
    };
    const r = await savePatch(build, t('skills.weather.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openSearchForm(ctx, settings, savePatch) {
  const s = settings.tools.search || {};
  const originalSearch = {
    provider: s.provider || '',
    folder_id: s.folder_id || '',
    base_url: s.base_url || '',
    api_key_set: Boolean(s.api_key_set),
  };
  const keyLocked = Boolean(settings.provenance?.['tools.search.api_key']?.env_locked);
  const folderLocked = Boolean(settings.provenance?.['tools.search.folder_id']?.env_locked);
  const resetKeys = resettableFields(settings, [
    'tools.search.provider',
    'tools.search.api_key',
    'tools.search.folder_id',
    'tools.search.base_url',
  ]);
  const html = `
    <div id="sf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="sf-form" class="form-grid">
      <div class="notice notice-info" style="margin:0">${esc(t('skills.search.info'))}</div>
      <div class="form-row">
        <label for="sf-provider">${esc(t('skills.search.providerLabel'))} ${originBadge(settings, 'tools.search.provider')}</label>
        <select id="sf-provider">
          <option value="" ${!s.provider ? 'selected' : ''}>${esc(t('skills.search.providerOff'))}</option>
          <option value="tavily" ${s.provider === 'tavily' ? 'selected' : ''}>Tavily</option>
          <option value="yandex" ${s.provider === 'yandex' ? 'selected' : ''}>Yandex Search API v2</option>
        </select>
      </div>
      <div class="form-row">
        <label for="sf-key-act">${esc(t('skills.search.apiKeyLabel'))} ${esc(s.api_key_set ? t('skills.search.apiKeySet') : t('skills.search.apiKeyUnset'))} ${originBadge(settings, 'tools.search.api_key')}</label>
        <div class="secret-row">
          <select id="sf-key-act" ${keyLocked ? 'disabled' : ''}>
            <option value="keep">${esc(t('skills.secret.keep'))}</option>
            <option value="set">${esc(t('skills.secret.set'))}</option>
            <option value="delete">${esc(t('skills.secret.delete'))}</option>
          </select>
          <input id="sf-key-val" type="password" placeholder="${esc(t('skills.search.newKeyPlaceholder'))}" disabled autocomplete="off">
        </div>
        ${keyLocked ? `<span class="field-hint">${esc(t('skills.search.keyEnvHint'))}</span>` : ''}
      </div>
      <div class="form-row">
        <label for="sf-folder">${esc(t('skills.search.folderLabel'))} ${originBadge(settings, 'tools.search.folder_id')}</label>
        <input id="sf-folder" type="text" ${folderLocked ? 'disabled' : ''} value="${esc(s.folder_id || '')}">
        ${folderLocked ? `<span class="field-hint">${esc(t('skills.search.folderEnvHint'))}</span>` : ''}
      </div>
      <div class="form-row">
        <label for="sf-base">${esc(t('skills.search.baseUrlLabel'))} ${originBadge(settings, 'tools.search.base_url')}</label>
        <input id="sf-base" type="url" placeholder="https://api.tavily.com" value="${esc(s.base_url || '')}">
      </div>
      <div id="sf-test-out" class="muted"></div>
      <div id="sf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('sf-reset', resetKeys)}
        <button type="button" class="btn btn-secondary" id="sf-test">${esc(t('skills.search.testBtn'))}</button>
        <button type="button" class="btn" id="sf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(t('skills.search.title'), html, () => ctx.setDirty(false));
  const form = document.getElementById('sf-form');
  const errEl = document.getElementById('sf-err');
  const testOut = document.getElementById('sf-test-out');
  const confEl = document.getElementById('sf-conflict');
  const keyAct = document.getElementById('sf-key-act');
  const keyVal = document.getElementById('sf-key-val');
  keyAct.onchange = () => { keyVal.disabled = keyLocked || keyAct.value !== 'set'; };
  attachDirty(ctx, form);
  wireResetBtn('sf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);
  document.getElementById('sf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };

  const readSecret = () => {
    if (keyLocked || keyAct.value === 'keep') return { action: 'keep' };
    if (keyAct.value === 'delete') return { action: 'delete' };
    return { action: 'set', value: keyVal.value };
  };

  document.getElementById('sf-test').onclick = async () => {
    testOut.textContent = t('skills.search.testing');
    try {
      const r = await apiFetch('/admin/api/settings/test', {
        method: 'POST',
        body: {
          type: 'search',
          provider: document.getElementById('sf-provider').value,
          folder_id: document.getElementById('sf-folder').value.trim(),
          base_url: document.getElementById('sf-base').value.trim(),
          api_key: readSecret(),
          query: 'xiaozhi',
        },
      });
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = r.ok
        ? `<span class="badge badge-ok">OK</span> ${esc(t('skills.search.resultsCount', { count: r.result_count }))} · ${esc(Number(r.latency_ms || 0).toFixed(0))} ${esc(t('common.ms'))}`
        : `<span class="field-err">${esc(t('skills.diag.error', { err: r.error }))}</span>`;
    } catch (e) {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  };

  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const draft = {
      provider: document.getElementById('sf-provider').value,
      folder_id: folderLocked ? originalSearch.folder_id : document.getElementById('sf-folder').value.trim(),
      base_url: document.getElementById('sf-base').value.trim(),
      key_action: keyLocked ? 'keep' : keyAct.value,
      key_secret: readSecret(),
    };
    const build = (fresh) => {
      const fs = fresh.tools?.search || {};
      const notes = [];
      if ((fs.provider || '') !== originalSearch.provider) pushNote(notes, 'tools.search.provider');
      if ((fs.folder_id || '') !== originalSearch.folder_id) pushNote(notes, 'tools.search.folder_id');
      if ((fs.base_url || '') !== originalSearch.base_url) pushNote(notes, 'tools.search.base_url');
      if (Boolean(fs.api_key_set) !== originalSearch.api_key_set) pushNote(notes, 'tools.search.api_key');
      const searchPatch = {};
      if (draft.provider !== originalSearch.provider) searchPatch.provider = draft.provider;
      if (!folderLocked && draft.folder_id !== originalSearch.folder_id) searchPatch.folder_id = draft.folder_id;
      if (draft.base_url !== originalSearch.base_url) searchPatch.base_url = draft.base_url;
      if (!keyLocked && draft.key_action !== 'keep') searchPatch.api_key = draft.key_secret;
      if (Object.keys(searchPatch).length === 0) return { noop: true, notes };
      return { patch: { tools: { search: searchPatch } }, notes };
    };
    const r = await savePatch(build, t('skills.search.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openMCPForm(ctx, settings, existing, savePatch) {
  const isEdit = Boolean(existing);
  const originalServer = isEdit ? {
    name: existing.name,
    url: existing.url || '',
    enabled: Boolean(existing.enabled),
    confirm_tools: [...(existing.confirm_tools || [])],
  } : null;
  const originalServers = settings.mcp?.servers || [];
  const existingHdrs = existing?.header_keys || [];
  const resetKeys = isEdit && existing.source === 'overlay'
    ? [`mcp.servers.${existing.name}`]
    : [];
  const html = `
    <div id="mf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="mf-form" class="form-grid">
      <div class="form-row">
        <label for="mf-name">${esc(t('skills.mcp.nameLabel'))} ${isEdit ? originBadge(settings, `mcp.servers.${existing.name}`) : ''}</label>
        <input id="mf-name" type="text" required ${isEdit ? 'disabled' : ''} placeholder="my-mcp" value="${esc(existing?.name || '')}">
        <span class="field-hint">${esc(t('skills.mcp.nameHint'))}</span>
      </div>
      <div class="form-row">
        <label for="mf-url">${esc(t('skills.mcp.urlLabel'))}</label>
        <input id="mf-url" type="url" required placeholder="https://mcp.example.com/mcp" value="${esc(existing?.url || '')}">
      </div>
      <label class="form-inline"><input id="mf-enabled" type="checkbox" ${existing ? (existing.enabled ? 'checked' : '') : 'checked'}> ${esc(t('skills.mcp.enabledLabel'))}</label>
      <div class="form-row">
        <label for="mf-confirm">${esc(t('skills.mcp.confirmLabel'))}</label>
        <input id="mf-confirm" type="text" value="${esc((existing?.confirm_tools || []).join(', '))}">
      </div>
      <div class="form-row">
        <label>${esc(t('skills.mcp.headersLabel'))}</label>
        <div id="mf-hdrs">
          ${existingHdrs.map((k) => `
            <div class="hdr-row" data-hdr-row>
              <input type="text" value="${esc(k)}" disabled data-hk>
              <select data-ha>
                <option value="keep">${esc(t('skills.secret.keepShort'))}</option>
                <option value="set">${esc(t('skills.secret.set'))}</option>
                <option value="delete">${esc(t('skills.secret.delete'))}</option>
              </select>
              <input type="password" placeholder="${esc(t('skills.mcp.newHeaderPlaceholder'))}" disabled data-hv autocomplete="off">
              <span class="muted">${esc(t('skills.secret.isSet'))}</span>
            </div>
          `).join('')}
        </div>
        <button type="button" class="btn btn-sm btn-secondary" id="mf-add-hdr">${esc(t('skills.mcp.addHeader'))}</button>
      </div>
      <div id="mf-test-out" class="muted"></div>
      <div id="mf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('mf-reset', resetKeys)}
        <button type="button" class="btn btn-secondary" id="mf-test">${esc(t('skills.mcp.testBtn'))}</button>
        <button type="button" class="btn" id="mf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(isEdit ? t('skills.mcp.editTitle', { name: existing.name }) : t('skills.mcp.addTitle'), html, () => ctx.setDirty(false));
  const form = document.getElementById('mf-form');
  const errEl = document.getElementById('mf-err');
  const testOut = document.getElementById('mf-test-out');
  const confEl = document.getElementById('mf-conflict');
  const hdrWrap = document.getElementById('mf-hdrs');
  wireResetBtn('mf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);

  const wireHdrRow = (row) => {
    const sel = row.querySelector('[data-ha]');
    const val = row.querySelector('[data-hv]');
    if (sel && val) sel.onchange = () => { val.disabled = sel.value !== 'set'; ctx.setDirty(true); };
    row.querySelector('[data-rm]')?.addEventListener('click', () => { row.remove(); ctx.setDirty(true); });
  };
  hdrWrap.querySelectorAll('[data-hdr-row]').forEach(wireHdrRow);

  document.getElementById('mf-add-hdr').onclick = () => {
    const div = document.createElement('div');
    div.className = 'hdr-row';
    div.setAttribute('data-hdr-row', '');
    div.innerHTML = `
      <input type="text" placeholder="Authorization" data-hk>
      <select data-ha><option value="set">${esc(t('skills.secret.setNew'))}</option></select>
      <input type="password" placeholder="Bearer ..." data-hv autocomplete="off">
      <button type="button" class="btn btn-sm btn-danger" data-rm>&times;</button>
    `;
    hdrWrap.appendChild(div);
    wireHdrRow(div);
    ctx.setDirty(true);
  };

  const collectHeaders = () => {
    const headers = {};
    hdrWrap.querySelectorAll('[data-hdr-row]').forEach((row) => {
      const k = row.querySelector('[data-hk]').value.trim();
      const act = row.querySelector('[data-ha]').value;
      const v = row.querySelector('[data-hv]').value;
      if (!k) return;
      if (act === 'set') headers[k] = { action: 'set', value: v };
      else if (act === 'delete') headers[k] = { action: 'delete' };
      else headers[k] = { action: 'keep' };
    });
    return headers;
  };

  attachDirty(ctx, form);
  document.getElementById('mf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };

  document.getElementById('mf-test').onclick = async () => {
    testOut.textContent = t('skills.mcp.testing');
    try {
      const r = await apiFetch('/admin/api/settings/test', {
        method: 'POST',
        body: {
          type: 'mcp',
          name: isEdit ? existing.name : '',
          transport: 'http',
          url: document.getElementById('mf-url').value.trim(),
          headers: collectHeaders(),
        },
      });
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = r.ok
        ? `<span class="badge badge-ok">OK</span> ${esc(t('skills.toolsCount', { count: r.tool_count }))} (${esc((r.sample_tools || []).join(', '))})`
        : `<span class="field-err">${esc(t('skills.diag.error', { err: r.error }))}</span>`;
    } catch (e) {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      testOut.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  };

  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const draft = {
      name: document.getElementById('mf-name').value.trim(),
      url: document.getElementById('mf-url').value.trim(),
      enabled: document.getElementById('mf-enabled').checked,
      confirm_tools: document.getElementById('mf-confirm').value.split(',').map((s) => s.trim()).filter(Boolean),
      headers: collectHeaders(),
    };
    const build = (fresh) => {
      const freshServers = fresh.mcp?.servers || [];
      const notes = [];
      if (!isEdit) {
        if (!sameJSON(originalServers, freshServers)) pushNote(notes, 'mcp.servers');
        if (freshServers.some((s) => s.name === draft.name)) {
          return planError(`mcp.servers.${draft.name}.name`, t('skills.conflict.mcpExists'));
        }
        const headers = {};
        Object.entries(draft.headers).forEach(([k, v]) => {
          if (v.action === 'set') headers[k] = v;
        });
        const op = {
          op: 'create',
          name: draft.name,
          transport: 'http',
          url: draft.url,
          enabled: draft.enabled,
          confirm_tools: draft.confirm_tools,
        };
        if (Object.keys(headers).length > 0) op.headers = headers;
        return { patch: { mcp: { servers: [op] } }, notes };
      }
      const fr = freshServers.find((s) => s.name === originalServer.name);
      if (!fr) {
        return planError(`mcp.servers.${originalServer.name}`, t('skills.conflict.mcpMissing', { name: originalServer.name }));
      }
      const op = { op: 'patch', name: originalServer.name, transport: 'http' };
      const changedKeys = [];
      if (draft.url !== originalServer.url) {
        op.url = draft.url;
        changedKeys.push('url');
      }
      if (draft.enabled !== originalServer.enabled) {
        op.enabled = draft.enabled;
        changedKeys.push('enabled');
      }
      if (!sameArray(draft.confirm_tools, originalServer.confirm_tools)) {
        op.confirm_tools = draft.confirm_tools;
        changedKeys.push('confirm_tools');
      }
      const headers = {};
      Object.entries(draft.headers).forEach(([k, v]) => {
        if (v.action !== 'keep') headers[k] = v;
      });
      if (Object.keys(headers).length > 0) {
        op.headers = headers;
        changedKeys.push('headers');
      }
      if (changedKeys.length === 0) {
        const originalView = existing;
        if (!sameJSON(fr, originalView)) pushNote(notes, `mcp.servers.${originalServer.name}`);
        return { noop: true, notes };
      }
      changedKeys.forEach((k) => {
        if (!sameJSON(fr[k], originalServer[k])) {
          pushNote(notes, `mcp.servers.${originalServer.name}.${k}`);
        }
      });
      if (changedKeys.includes('headers') && !sameArray(fr.header_keys, existing?.header_keys)) {
        pushNote(notes, `mcp.servers.${originalServer.name}.headers`);
      }
      if (!sameJSON(fr, existing)) pushNote(notes, `mcp.servers.${originalServer.name}`);
      return { patch: { mcp: { servers: [op] } }, notes };
    };
    const r = await savePatch(build, t('skills.mcp.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openGlobalSettings(ctx, settings, savePatch) {
  const m = settings.mcp || {};
  const n = settings.tools?.news || {};
  const md = settings.media || {};
  const original = {
    mcpEnabled: Boolean(m.enabled),
    maxRounds: Number(m.max_rounds),
    toolTimeout: m.tool_timeout || '',
    confirmTimeout: m.confirm_timeout || '',
    allowedTools: [...(m.allowed_tools || [])],
    confirmTools: [...(m.confirm_tools || [])],
    newsMaxItems: Number(n.max_items),
    mediaEnabled: Boolean(md.enabled),
    rbEnabled: Boolean(md.radio_browser_enabled),
    maxMinutes: Number(md.max_minutes),
    streamTimeout: md.stream_timeout || '',
  };
  const resetKeys = resettableFields(settings, [
    'mcp.enabled',
    'mcp.max_rounds',
    'mcp.tool_timeout',
    'mcp.confirm_timeout',
    'mcp.allowed_tools',
    'mcp.confirm_tools',
    'tools.news.max_items',
    'media.enabled',
    'media.radio_browser_enabled',
    'media.max_minutes',
    'media.stream_timeout',
  ]);
  const html = `
    <div id="gf-conflict" class="notice notice-warn hidden" style="margin:0 0 10px"></div>
    <form id="gf-form" class="form-grid">
      <h3>${esc(t('skills.global.mcpSection'))}</h3>
      <label class="form-inline"><input id="gf-mcp-en" type="checkbox" ${m.enabled ? 'checked' : ''}> ${esc(t('skills.global.mcpEnable'))} ${originBadge(settings, 'mcp.enabled')}</label>
      <div class="form-inline">
        <div class="form-row" style="flex:1"><label for="gf-rounds">${esc(t('skills.global.maxRounds'))} ${originBadge(settings, 'mcp.max_rounds')}</label><input id="gf-rounds" type="number" min="1" max="32" value="${esc(m.max_rounds)}"></div>
        <div class="form-row" style="flex:1"><label for="gf-tt">${esc(t('skills.global.toolTimeout'))} ${originBadge(settings, 'mcp.tool_timeout')}</label><input id="gf-tt" type="text" value="${esc(m.tool_timeout)}"></div>
        <div class="form-row" style="flex:1"><label for="gf-ct">${esc(t('skills.global.confirmTimeout'))} ${originBadge(settings, 'mcp.confirm_timeout')}</label><input id="gf-ct" type="text" value="${esc(m.confirm_timeout)}"></div>
      </div>
      <div class="form-row">
        <label for="gf-allow">${esc(t('skills.global.allowedTools'))} ${originBadge(settings, 'mcp.allowed_tools')}</label>
        <textarea id="gf-allow">${esc((m.allowed_tools || []).join('\n'))}</textarea>
      </div>
      <div class="form-row">
        <label for="gf-conf">${esc(t('skills.global.confirmTools'))} ${originBadge(settings, 'mcp.confirm_tools')}</label>
        <textarea id="gf-conf">${esc((m.confirm_tools || []).join('\n'))}</textarea>
      </div>
      <h3>${esc(t('skills.global.newsSection'))}</h3>
      <div class="form-row"><label for="gf-nmax">${esc(t('skills.global.newsMaxItems'))} ${originBadge(settings, 'tools.news.max_items')}</label><input id="gf-nmax" type="number" min="1" max="50" value="${esc(n.max_items)}"></div>
      <h3>${esc(t('skills.global.mediaSection'))}</h3>
      <label class="form-inline"><input id="gf-md-en" type="checkbox" ${md.enabled ? 'checked' : ''}> ${esc(t('skills.global.mediaEnable'))} ${originBadge(settings, 'media.enabled')}</label>
      <label class="form-inline"><input id="gf-rb-en" type="checkbox" ${md.radio_browser_enabled ? 'checked' : ''}> ${esc(t('skills.global.rbEnable'))} ${originBadge(settings, 'media.radio_browser_enabled')}</label>
      <div class="form-inline">
        <div class="form-row" style="flex:1"><label for="gf-mmin">${esc(t('skills.global.maxMinutes'))} ${originBadge(settings, 'media.max_minutes')}</label><input id="gf-mmin" type="number" min="0" max="1440" value="${esc(md.max_minutes)}"></div>
        <div class="form-row" style="flex:1"><label for="gf-mto">${esc(t('skills.global.streamTimeout'))} ${originBadge(settings, 'media.stream_timeout')}</label><input id="gf-mto" type="text" value="${esc(md.stream_timeout)}"></div>
      </div>
      <div id="gf-err" class="notice notice-err hidden" style="margin:0"></div>
      <div class="modal-footer">
        ${resetBtnHTML('gf-reset', resetKeys)}
        <button type="button" class="btn" id="gf-cancel">${esc(t('common.cancel'))}</button>
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </div>
    </form>
  `;
  const modalId = ctx.openModal(t('skills.global.title'), html, () => ctx.setDirty(false));
  const form = document.getElementById('gf-form');
  const errEl = document.getElementById('gf-err');
  const confEl = document.getElementById('gf-conflict');
  attachDirty(ctx, form);
  wireResetBtn('gf-reset', resetKeys, errEl, confEl, savePatch, ctx, modalId);
  document.getElementById('gf-cancel').onclick = () => { ctx.setDirty(false); ctx.closeModal(modalId); };
  form.onsubmit = async (e) => {
    e.preventDefault();
    errEl.classList.add('hidden');
    const lines = (id) => document.getElementById(id).value.split('\n').map((s) => s.trim()).filter(Boolean);
    const draft = {
      mcpEnabled: document.getElementById('gf-mcp-en').checked,
      maxRounds: Number(document.getElementById('gf-rounds').value),
      toolTimeout: document.getElementById('gf-tt').value.trim(),
      confirmTimeout: document.getElementById('gf-ct').value.trim(),
      allowedTools: lines('gf-allow'),
      confirmTools: lines('gf-conf'),
      newsMaxItems: Number(document.getElementById('gf-nmax').value),
      mediaEnabled: document.getElementById('gf-md-en').checked,
      rbEnabled: document.getElementById('gf-rb-en').checked,
      maxMinutes: Number(document.getElementById('gf-mmin').value),
      streamTimeout: document.getElementById('gf-mto').value.trim(),
    };
    const build = (fresh) => {
      const fm = fresh.mcp || {};
      const fn = fresh.tools?.news || {};
      const fmd = fresh.media || {};
      const freshValues = {
        mcpEnabled: Boolean(fm.enabled),
        maxRounds: Number(fm.max_rounds),
        toolTimeout: fm.tool_timeout || '',
        confirmTimeout: fm.confirm_timeout || '',
        allowedTools: [...(fm.allowed_tools || [])],
        confirmTools: [...(fm.confirm_tools || [])],
        newsMaxItems: Number(fn.max_items),
        mediaEnabled: Boolean(fmd.enabled),
        rbEnabled: Boolean(fmd.radio_browser_enabled),
        maxMinutes: Number(fmd.max_minutes),
        streamTimeout: fmd.stream_timeout || '',
      };
      const fieldKeys = {
        mcpEnabled: 'mcp.enabled',
        maxRounds: 'mcp.max_rounds',
        toolTimeout: 'mcp.tool_timeout',
        confirmTimeout: 'mcp.confirm_timeout',
        allowedTools: 'mcp.allowed_tools',
        confirmTools: 'mcp.confirm_tools',
        newsMaxItems: 'tools.news.max_items',
        mediaEnabled: 'media.enabled',
        rbEnabled: 'media.radio_browser_enabled',
        maxMinutes: 'media.max_minutes',
        streamTimeout: 'media.stream_timeout',
      };
      const notes = [];
      Object.keys(fieldKeys).forEach((k) => {
        if (!sameJSON(freshValues[k], original[k])) pushNote(notes, fieldKeys[k]);
      });
      const mcpPatch = {};
      if (draft.mcpEnabled !== original.mcpEnabled) mcpPatch.enabled = draft.mcpEnabled;
      if (!sameJSON(draft.maxRounds, original.maxRounds)) mcpPatch.max_rounds = draft.maxRounds;
      if (draft.toolTimeout !== original.toolTimeout) mcpPatch.tool_timeout = draft.toolTimeout;
      if (draft.confirmTimeout !== original.confirmTimeout) mcpPatch.confirm_timeout = draft.confirmTimeout;
      if (!sameJSON(draft.allowedTools, original.allowedTools)) mcpPatch.allowed_tools = draft.allowedTools;
      if (!sameJSON(draft.confirmTools, original.confirmTools)) mcpPatch.confirm_tools = draft.confirmTools;
      const mediaPatch = {};
      if (draft.mediaEnabled !== original.mediaEnabled) mediaPatch.enabled = draft.mediaEnabled;
      if (draft.rbEnabled !== original.rbEnabled) mediaPatch.radio_browser_enabled = draft.rbEnabled;
      if (!sameJSON(draft.maxMinutes, original.maxMinutes)) mediaPatch.max_minutes = draft.maxMinutes;
      if (draft.streamTimeout !== original.streamTimeout) mediaPatch.stream_timeout = draft.streamTimeout;
      const patch = {};
      if (Object.keys(mcpPatch).length > 0) patch.mcp = mcpPatch;
      if (!sameJSON(draft.newsMaxItems, original.newsMaxItems)) {
        patch.tools = { news: { max_items: draft.newsMaxItems } };
      }
      if (Object.keys(mediaPatch).length > 0) patch.media = mediaPatch;
      if (Object.keys(patch).length === 0) return { noop: true, notes };
      return { patch, notes };
    };
    const r = await savePatch(build, t('skills.global.saved'), (err) => showConflictBanner(confEl, err, ctx), modalId);
    if (!r.ok && r.err.status !== 409 && ctx.isModalOpen(modalId) && !ctx.isStale()) showFormErr(errEl, r.err);
  };
}

function openQuickTest(ctx, item) {
  let payload = { type: item.type };
  if (item.type === 'news') payload.url = item.raw.url;
  if (item.type === 'radio') payload.url = item.raw.url;
  if (item.type === 'weather') payload.city = item.raw.default_city || '';
  if (item.type === 'search') payload = { type: 'search', query: 'xiaozhi' };
  if (item.type === 'mcp') payload = { type: 'mcp', name: item.raw.name, transport: 'http', url: item.raw.url };

  const modalId = ctx.openModal(t('skills.diag.title', { title: item.title }), `<div id="qt-out" class="muted">${esc(t('skills.diag.running'))}</div><div class="modal-footer"><button type="button" class="btn" id="qt-close">${esc(t('common.close'))}</button></div>`);
  document.getElementById('qt-close').onclick = () => ctx.closeModal(modalId);
  apiFetch('/admin/api/settings/test', { method: 'POST', body: payload })
    .then((r) => {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      const el = document.getElementById('qt-out');
      if (el) el.innerHTML = `<span class="badge ${r.ok ? 'badge-ok' : 'badge-err'}">${esc(r.ok ? 'OK' : t('common.error'))}</span><pre class="box">${esc(JSON.stringify(r, null, 2))}</pre>`;
    })
    .catch((e) => {
      if (!ctx.isModalOpen(modalId) || ctx.isStale()) return;
      const el = document.getElementById('qt-out');
      if (el) el.innerHTML = `<div class="notice notice-err" style="margin:0">${esc(e.message)}</div>`;
    });
}

function openCatalogModal(ctx, tools) {
  const yes = t('common.yes');
  const no = t('common.no');
  const html = `
    <div class="table-wrap" style="max-height:300px;overflow:auto;margin-bottom:12px">
      <table>
        <thead><tr><th>${esc(t('skills.catalog.colName'))}</th><th>${esc(t('skills.catalog.colSource'))}</th><th>${esc(t('skills.catalog.colConfirm'))}</th><th>${esc(t('skills.catalog.colSession'))}</th></tr></thead>
        <tbody>
          ${tools.length === 0 ? `<tr><td colspan="4" class="muted">${esc(t('skills.catalog.empty'))}</td></tr>` : tools.map((tl) => `
            <tr>
              <td class="mono">${esc(tl.name)}</td>
              <td>${esc(tl.provider)}</td>
              <td>${esc(tl.confirm ? yes : no)}</td>
              <td>${esc(tl.session_only ? yes : no)}</td>
            </tr>
          `).join('')}
        </tbody>
      </table>
    </div>
    <form id="cat-form" class="form-grid">
      <h3>${esc(t('skills.catalog.testHeading'))}</h3>
      <div class="form-inline">
        <input id="cat-name" type="text" placeholder="builtin__weather" style="flex:1">
        <input id="cat-args" type="text" value="{}" style="flex:1">
        <label><input id="cat-conf" type="checkbox"> confirm</label>
        <button type="submit" class="btn btn-secondary">${esc(t('skills.catalog.runBtn'))}</button>
      </div>
      <pre id="cat-out" class="box">—</pre>
    </form>
  `;
  ctx.openModal(t('skills.catalog.title'), html);
  document.getElementById('cat-form').onsubmit = async (e) => {
    e.preventDefault();
    const out = document.getElementById('cat-out');
    out.textContent = t('skills.catalog.running');
    try {
      const args = JSON.parse(document.getElementById('cat-args').value || '{}');
      const r = await apiFetch('/admin/api/mcp/test', {
        method: 'POST',
        body: { name: document.getElementById('cat-name').value.trim(), arguments: args, confirm: document.getElementById('cat-conf').checked },
      });
      out.textContent = JSON.stringify(r, null, 2);
    } catch (err) {
      out.textContent = err.message;
    }
  };
}
