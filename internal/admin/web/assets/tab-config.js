import { apiFetch, esc } from './api.js';
import { t } from './i18n/index.js';

const SECTION_KEYS = [
  'server', 'admin', 'chat', 'audio', 'vad', 'asr', 'llm', 'tts', 'vision',
  'mqttudp', 'mcp', 'tools', 'media', 'notify', 'glyph_push', 'ota', 'observability', 'log',
];

function flatten(obj, prefix = '') {
  const rows = [];
  if (obj === null || obj === undefined) return rows;
  if (typeof obj !== 'object' || Array.isArray(obj)) {
    rows.push([prefix, Array.isArray(obj) ? JSON.stringify(obj) : String(obj)]);
    return rows;
  }
  for (const [k, v] of Object.entries(obj)) {
    const key = prefix ? `${prefix}.${k}` : k;
    if (v && typeof v === 'object' && !Array.isArray(v)) {
      rows.push(...flatten(v, key));
    } else if (Array.isArray(v)) {
      rows.push([key, v.length === 0 ? '[]' : JSON.stringify(v)]);
    } else {
      rows.push([key, v === '' ? '""' : String(v)]);
    }
  }
  return rows;
}

function badgesFor(meta) {
  if (!meta) return '';
  const originClass = {
    default: 'badge-muted',
    yaml: 'badge-info',
    overlay: 'badge-ok',
    env: 'badge-warn',
  };
  const appClass = {
    new_sessions: 'badge-info',
    immediate_global: 'badge-ok',
    restart_required: 'badge-warn',
  };
  const ol = t(`config.origin.${meta.origin}`) || meta.origin;
  const al = t(`config.app.${meta.applicability}`) || meta.applicability;
  const oc = originClass[meta.origin] || 'badge-muted';
  const ac = appClass[meta.applicability] || 'badge-muted';
  return `<span class="badge ${oc}">${esc(ol)}</span> <span class="badge ${ac}">${esc(al)}</span>`;
}

export async function renderConfig(ctx) {
  const [cfg, settings] = await Promise.all([
    apiFetch('/admin/api/config'),
    apiFetch('/admin/api/settings'),
  ]);
  if (ctx.isStale()) return;

  const prov = settings.provenance || {};
  const startup = settings.startup_snapshot || {};

  const sections = SECTION_KEYS
    .filter((k) => cfg && Object.prototype.hasOwnProperty.call(cfg, k))
    .map((sec) => {
      const rows = flatten(cfg[sec], sec);
      return `
        <section class="card">
          <div class="card-header">
            <h2>${esc(t(`config.sec.${sec}`))}</h2>
            ${['mcp', 'tools', 'media'].includes(sec)
              ? `<button class="btn btn-sm btn-secondary" data-go="skills">${esc(t('config.editInSkills'))}</button>`
              : `<span class="badge badge-muted">${esc(t('common.readOnly'))}</span>`}
          </div>
          <div class="table-wrap">
            <table class="kv-table">
              <tbody>
                ${rows.map(([k, v]) => `
                  <tr>
                    <td>${esc(k)}</td>
                    <td class="mono" style="word-break:break-word">${esc(v)}</td>
                    <td style="width:230px;text-align:right">${badgesFor(prov[k])}</td>
                  </tr>
                `).join('')}
              </tbody>
            </table>
          </div>
        </section>
      `;
    }).join('');

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <span class="badge badge-muted mono">revision: ${esc(settings.revision)}</span>
        <span class="muted">${esc(t('config.overlayFile'))} <code>${esc(settings.settings_file)}</code></span>
      </div>
      <div class="toolbar-group">
        <button id="cfg-reload" class="btn btn-secondary">${esc(t('common.reloadYaml'))}</button>
        <button id="cfg-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <section class="card">
      <div class="card-header">
        <h2>${esc(t('config.startupTitle'))}</h2>
        <span class="badge badge-warn">${esc(t('config.startupBadge'))}</span>
      </div>
      <div class="table-wrap">
        <table class="kv-table">
          <tbody>
            ${Object.entries(startup).map(([k, v]) => `
              <tr><td>${esc(k)}</td><td class="mono">${esc(String(v))}</td></tr>
            `).join('')}
          </tbody>
        </table>
      </div>
    </section>

    ${sections}
  `;

  ctx.container.querySelector('#cfg-refresh')?.addEventListener('click', () => ctx.refresh());
  ctx.container.querySelector('#cfg-reload')?.addEventListener('click', async () => {
    try {
      await apiFetch('/admin/api/reload', { method: 'POST' });
      ctx.showNotice(t('config.reloadedNotice'), 'ok');
      ctx.refresh();
    } catch (e) {
      ctx.showNotice(t('common.reloadErr', { err: e.message }), 'err');
    }
  });
  ctx.container.querySelectorAll('[data-go]').forEach((b) =>
    b.addEventListener('click', () => ctx.navigate(b.dataset.go))
  );
}
