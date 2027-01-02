import { apiFetch, esc, fmtTime } from './api.js';
import { t } from './i18n/index.js';

const filters = {
  hours: 24,
  device_id: '',
  session_id: '',
  level: '',
  kind: '',
};

let loadedItems = [];
let nextCursor = '';
let extraPagesLoaded = 0;

function hasPendingFilterEdits(container) {
  if (!container) return false;
  const active = document.activeElement;
  const ids = ['ev-hours', 'ev-dev', 'ev-sess', 'ev-level', 'ev-kind'];
  for (const id of ids) {
    const el = container.querySelector('#' + id);
    if (!el) continue;
    if (active === el) return true;
  }
  const h = container.querySelector('#ev-hours');
  const d = container.querySelector('#ev-dev');
  const s = container.querySelector('#ev-sess');
  const l = container.querySelector('#ev-level');
  const k = container.querySelector('#ev-kind');
  if (h && Number(h.value) !== filters.hours) return true;
  if (d && d.value.trim() !== filters.device_id) return true;
  if (s && s.value.trim() !== filters.session_id) return true;
  if (l && l.value !== filters.level) return true;
  if (k && k.value !== filters.kind) return true;
  return false;
}

function buildQuery(cursor = '') {
  const to = new Date();
  const from = new Date(to.getTime() - filters.hours * 3600 * 1000);
  const qs = new URLSearchParams({
    from: from.toISOString(),
    to: to.toISOString(),
    limit: '50',
  });
  if (filters.device_id) qs.set('device_id', filters.device_id);
  if (filters.session_id) qs.set('session_id', filters.session_id);
  if (filters.level) qs.set('level', filters.level);
  if (filters.kind) qs.set('kind', filters.kind);
  if (cursor) qs.set('cursor', cursor);
  return qs.toString();
}

export async function renderEvents(ctx) {
  if (ctx.isBackground && (extraPagesLoaded > 0 || hasPendingFilterEdits(ctx.container))) {
    return;
  }
  if (ctx.params?.deviceId !== undefined && !ctx.isBackground) {
    filters.device_id = ctx.params.deviceId || '';
    ctx.params.deviceId = undefined;
    extraPagesLoaded = 0;
  }

  const page = await apiFetch('/admin/api/events?' + buildQuery(''));
  if (ctx.isStale()) return;
  if (ctx.isBackground && (extraPagesLoaded > 0 || hasPendingFilterEdits(ctx.container))) {
    return;
  }

  loadedItems = page.items || [];
  nextCursor = page.next_cursor || '';

  const levelBadge = (l) => {
    if (l === 'error') return '<span class="badge badge-err">error</span>';
    if (l === 'warn') return '<span class="badge badge-warn">warn</span>';
    return '<span class="badge badge-info">info</span>';
  };

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <select id="ev-hours" aria-label="${esc(t('events.periodAria'))}">
          <option value="6" ${filters.hours === 6 ? 'selected' : ''}>${esc(t('events.hours6'))}</option>
          <option value="24" ${filters.hours === 24 ? 'selected' : ''}>${esc(t('events.hours24'))}</option>
          <option value="168" ${filters.hours === 168 ? 'selected' : ''}>${esc(t('events.days7'))}</option>
        </select>
        <input id="ev-dev" type="text" placeholder="device_id" value="${esc(filters.device_id)}" style="width:150px">
        <input id="ev-sess" type="text" placeholder="session_id" value="${esc(filters.session_id)}" style="width:130px">
        <select id="ev-level" aria-label="${esc(t('events.levelAria'))}">
          <option value="">${esc(t('events.allLevels'))}</option>
          <option value="info" ${filters.level === 'info' ? 'selected' : ''}>info</option>
          <option value="warn" ${filters.level === 'warn' ? 'selected' : ''}>warn</option>
          <option value="error" ${filters.level === 'error' ? 'selected' : ''}>error</option>
        </select>
        <select id="ev-kind" aria-label="${esc(t('events.kindAria'))}">
          <option value="">${esc(t('events.allKinds'))}</option>
          ${['session_connect','session_disconnect','turn_start','turn_finish','turn_abort','stage_error','tool_call','vision_explain','radio_start','radio_stop','radio_error','config_change','device_command','wake_word','ota_check','ota_activate'].map((k) =>
            `<option value="${k}" ${filters.kind === k ? 'selected' : ''}>${k}</option>`
          ).join('')}
        </select>
        <button id="ev-apply" class="btn btn-primary">${esc(t('common.apply'))}</button>
      </div>
      <div class="toolbar-group">
        <button id="ev-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    ${page.incomplete || page.dropped_events > 0 ? `
      <div class="notice notice-warn" style="margin:0 0 12px">
        ${t('events.incomplete', { count: esc(page.dropped_events || 0) })}
      </div>
    ` : ''}

    <div class="muted" style="margin-bottom:8px">
      ${esc(t('events.note'))}
      ${page.available_from ? esc(t('events.availRange', { from: fmtTime(page.available_from), to: fmtTime(page.available_to) })) : ''}
    </div>

    <section class="card">
      ${loadedItems.length === 0 ? `<p class="muted">${esc(t('events.empty'))}</p>` : `
        <div class="table-wrap">
          <table>
            <thead>
              <tr><th>${esc(t('events.colTime'))}</th><th>${esc(t('events.colLevel'))}</th><th>${esc(t('events.colKind'))}</th><th>${esc(t('events.colDevice'))}</th><th>${esc(t('events.colStageOutcome'))}</th><th class="num">${esc(t('events.colMs'))}</th><th>${esc(t('events.colMessage'))}</th></tr>
            </thead>
            <tbody id="ev-tbody">
              ${loadedItems.map((ev) => `
                <tr>
                  <td class="mono muted" style="white-space:nowrap">${esc(fmtTime(ev.ts))}</td>
                  <td>${levelBadge(ev.level)}</td>
                  <td class="mono">${esc(ev.kind)}</td>
                  <td class="mono">${esc(ev.device_id || '—')}</td>
                  <td>${esc([ev.stage, ev.tool_name, ev.outcome, ev.error_code].filter(Boolean).join(' · ') || '—')}</td>
                  <td class="num">${ev.duration_ms ? esc(Number(ev.duration_ms).toFixed(1)) : '—'}</td>
                  <td style="word-break:break-word">${esc(ev.message || '')}</td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      `}
      ${nextCursor ? `<div style="margin-top:12px;text-align:center"><button id="ev-more" class="btn btn-secondary">${esc(t('events.loadMore'))}</button></div>` : ''}
    </section>
  `;

  const apply = () => {
    filters.hours = Number(document.getElementById('ev-hours').value) || 24;
    filters.device_id = document.getElementById('ev-dev').value.trim();
    filters.session_id = document.getElementById('ev-sess').value.trim();
    filters.level = document.getElementById('ev-level').value;
    filters.kind = document.getElementById('ev-kind').value;
    extraPagesLoaded = 0;
    ctx.refresh();
  };
  ctx.container.querySelector('#ev-apply')?.addEventListener('click', apply);
  ctx.container.querySelector('#ev-refresh')?.addEventListener('click', () => {
    extraPagesLoaded = 0;
    ctx.refresh();
  });
  ctx.container.querySelector('#ev-more')?.addEventListener('click', async () => {
    const more = await apiFetch('/admin/api/events?' + buildQuery(nextCursor));
    if (ctx.isStale()) return;
    const tbody = document.getElementById('ev-tbody');
    if (tbody && more.items?.length) {
      extraPagesLoaded++;
      tbody.insertAdjacentHTML('beforeend', more.items.map((ev) => `
        <tr>
          <td class="mono muted" style="white-space:nowrap">${esc(fmtTime(ev.ts))}</td>
          <td>${levelBadge(ev.level)}</td>
          <td class="mono">${esc(ev.kind)}</td>
          <td class="mono">${esc(ev.device_id || '—')}</td>
          <td>${esc([ev.stage, ev.tool_name, ev.outcome, ev.error_code].filter(Boolean).join(' · ') || '—')}</td>
          <td class="num">${ev.duration_ms ? esc(Number(ev.duration_ms).toFixed(1)) : '—'}</td>
          <td style="word-break:break-word">${esc(ev.message || '')}</td>
        </tr>
      `).join(''));
    }
    nextCursor = more.next_cursor || '';
    if (!nextCursor) ctx.container.querySelector('#ev-more')?.remove();
  });
}
