import { apiFetch, esc, fmtDurationSec, fmtTime } from './api.js';
import { t } from './i18n/index.js';

const stState = {
  hours: 24,
  device_id: '',
};

export async function renderStats(ctx) {
  if (ctx.params?.deviceId !== undefined && !ctx.isBackground) {
    stState.device_id = ctx.params.deviceId || '';
    ctx.params.deviceId = undefined;
  }

  const to = new Date();
  const from = new Date(to.getTime() - stState.hours * 3600 * 1000);
  const qs = new URLSearchParams({
    from: from.toISOString(),
    to: to.toISOString(),
    bucket: '1h',
  });
  if (stState.device_id) qs.set('device_id', stState.device_id);

  const [stats, devices] = await Promise.all([
    apiFetch('/admin/api/statistics?' + qs.toString()),
    apiFetch('/admin/api/devices'),
  ]);
  if (ctx.isStale()) return;

  const devList = Array.isArray(devices) ? devices : [];
  const sum = stats.summary || {};
  const buckets = stats.buckets || [];
  const maxTurns = Math.max(1, ...buckets.map((b) => (b.turns_ok || 0) + (b.turns_aborted || 0) + (b.turns_error || 0) + (b.turns_timeout || 0)));

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <select id="st-dev" aria-label="${esc(t('stats.deviceAria'))}">
          <option value="">${esc(t('stats.allDevices'))}</option>
          ${devList.map((d) => `<option value="${esc(d.device_id)}" ${stState.device_id === d.device_id ? 'selected' : ''}>${esc(d.device_id)}</option>`).join('')}
        </select>
        <div class="pill-group">
          ${[[6, t('stats.preset6h')], [24, t('stats.preset24h')], [168, t('stats.preset7d')]].map(([h, l]) =>
            `<button type="button" class="pill ${stState.hours === h ? 'active' : ''}" data-st-h="${h}">${esc(l)}</button>`
          ).join('')}
        </div>
      </div>
      <div class="toolbar-group">
        <button id="st-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <div class="notice notice-info" style="margin:0 0 12px">
      ${t('stats.boundsInfo', {
        reqFrom: esc(fmtTime(stats.requested_from)),
        reqTo: esc(fmtTime(stats.requested_to)),
        effFrom: esc(stats.effective_from),
        effTo: esc(stats.effective_to),
      })}
      ${stats.partial_current_bucket ? `<strong>${esc(t('stats.partialHour'))}</strong>` : ''}
    </div>

    ${stats.incomplete || stats.dropped_aggregates > 0 ? `
      <div class="notice notice-warn" style="margin:0 0 12px">
        ${t('stats.incomplete', { count: esc(stats.dropped_aggregates || 0) })}
      </div>
    ` : ''}

    <div class="kpi-grid">
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('stats.connections'))}</div>
        <div class="kpi-value">${esc(sum.connections || 0)}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('stats.turnsOk'))}</div>
        <div class="kpi-value" style="color:var(--ok)">${esc(sum.turns_ok || 0)}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('stats.errorsTimeouts'))}</div>
        <div class="kpi-value" style="color:var(--err)">${esc((sum.turns_error || 0) + (sum.turns_timeout || 0))}</div>
        <div class="kpi-sub">error: ${esc(sum.turns_error || 0)} · timeout: ${esc(sum.turns_timeout || 0)}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('stats.turnsAborted'))}</div>
        <div class="kpi-value" style="color:var(--warn)">${esc(sum.turns_aborted || 0)}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('stats.radio'))}</div>
        <div class="kpi-value">${esc(fmtDurationSec((sum.radio_ms || 0) / 1000))}</div>
        <div class="kpi-sub">${esc(t('stats.radioSub', { streams: sum.radio_streams || 0, errors: sum.radio_errors || 0 }))}</div>
      </div>
    </div>

    <section class="card">
      <div class="card-header">
        <h2>${esc(t('stats.chartTitle'))}</h2>
        <div class="toolbar-group muted">
          <span class="badge badge-ok">${esc(t('stats.legendOk'))}</span>
          <span class="badge badge-warn">${esc(t('stats.legendAbort'))}</span>
          <span class="badge badge-err">${esc(t('stats.legendErr'))}</span>
        </div>
      </div>
      <div class="bar-chart">
        ${buckets.map((b) => {
          const ok = b.turns_ok || 0;
          const ab = b.turns_aborted || 0;
          const er = (b.turns_error || 0) + (b.turns_timeout || 0);
          const total = ok + ab + er;
          const scale = (n) => Math.round((n / maxTurns) * 115);
          const hr = (b.bucket_start || '').slice(11, 13);
          return `
            <div class="bar-col" title="${esc(b.bucket_start)}: ok=${ok}, abort=${ab}, err=${er}${b.partial ? esc(t('stats.partialTooltip')) : ''}">
              <div class="bar-stack ${b.partial ? 'bar-partial' : ''}" style="height:${Math.max(total > 0 ? 4 : 0, scale(total))}px">
                ${ok > 0 ? `<div class="bar-ok" style="height:${scale(ok)}px"></div>` : ''}
                ${ab > 0 ? `<div class="bar-aborted" style="height:${scale(ab)}px"></div>` : ''}
                ${er > 0 ? `<div class="bar-error" style="height:${scale(er)}px"></div>` : ''}
              </div>
              <div class="bar-label">${esc(hr)}</div>
            </div>
          `;
        }).join('')}
      </div>
    </section>

    <div class="two-col">
      <section class="card">
        <div class="card-header"><h2>${esc(t('stats.latenciesTitle'))}</h2></div>
        <div class="table-wrap">
          <table>
            <thead><tr><th>${esc(t('stats.colStage'))}</th><th class="num">${esc(t('stats.colCount'))}</th><th class="num">${esc(t('stats.colAvgMs'))}</th><th class="num">${esc(t('stats.colMaxMs'))}</th></tr></thead>
            <tbody>
              ${Object.entries(sum.latencies || {}).length === 0
                ? `<tr><td colspan="4" class="muted">${esc(t('stats.noLatencies'))}</td></tr>`
                : Object.entries(sum.latencies || {}).map(([k, v]) => `
                  <tr>
                    <td class="mono">${esc(k)}</td>
                    <td class="num">${esc(v.count)}</td>
                    <td class="num">${esc(Number(v.avg_ms || 0).toFixed(1))}</td>
                    <td class="num">${esc(Number(v.max_ms || 0).toFixed(1))}</td>
                  </tr>
                `).join('')}
            </tbody>
          </table>
        </div>
      </section>

      <section class="card">
        <div class="card-header"><h2>${esc(t('stats.toolsTitle'))}</h2></div>
        <div class="table-wrap">
          <table>
            <thead><tr><th>${esc(t('stats.colTool'))}</th><th class="num">${esc(t('stats.colCalls'))}</th><th class="num">${esc(t('stats.colErrors'))}</th></tr></thead>
            <tbody>
              ${Object.entries(sum.tools || {}).length === 0
                ? `<tr><td colspan="3" class="muted">${esc(t('stats.noTools'))}</td></tr>`
                : Object.entries(sum.tools || {}).map(([k, v]) => `
                  <tr>
                    <td class="mono">${esc(k)}</td>
                    <td class="num">${esc(v.calls)}</td>
                    <td class="num">${esc(v.errors)}</td>
                  </tr>
                `).join('')}
            </tbody>
          </table>
        </div>
        ${Object.keys(sum.stage_errors || {}).length > 0 ? `
          <div style="margin-top:12px">
            ${Object.entries(sum.stage_errors).map(([k, v]) => `<span class="badge badge-err" style="margin-right:5px">${esc(k)}: ${esc(v)}</span>`).join('')}
          </div>
        ` : ''}
      </section>
    </div>
  `;

  ctx.container.querySelector('#st-refresh')?.addEventListener('click', () => ctx.refresh());
  ctx.container.querySelector('#st-dev')?.addEventListener('change', (e) => {
    stState.device_id = e.target.value;
    ctx.refresh();
  });
  ctx.container.querySelectorAll('[data-st-h]').forEach((b) =>
    b.addEventListener('click', () => {
      stState.hours = Number(b.dataset.stH);
      ctx.refresh();
    })
  );
}
