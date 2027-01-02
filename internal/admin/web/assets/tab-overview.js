import { apiFetch, esc, fmtDurationSec, fmtBytes } from './api.js';
import { t } from './i18n/index.js';

export async function renderOverview(ctx) {
  const [status, devices, sessions] = await Promise.all([
    apiFetch('/admin/api/status'),
    apiFetch('/admin/api/devices'),
    apiFetch('/admin/api/sessions'),
  ]);
  if (ctx.isStale()) return;

  const devList = Array.isArray(devices) ? devices : [];
  const sessList = Array.isArray(sessions) ? sessions : [];
  const onlineCount = status.online_devices ?? devList.filter((d) => d.online).length;
  const knownCount = status.known_devices ?? devList.length;

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <span class="badge badge-info">${esc(t('overview.version', { version: status.version || '—' }))}</span>
        <span class="badge badge-muted mono">rev: ${esc(status.config_revision || '—')}</span>
        <span class="badge ${status.dropped_events > 0 ? 'badge-warn' : 'badge-ok'}">
          ${esc(t('overview.droppedEvents', { count: status.dropped_events || 0 }))}
        </span>
      </div>
      <div class="toolbar-group">
        <button id="ov-test-prov" class="btn btn-secondary">${esc(t('overview.testProviders'))}</button>
        <button id="ov-reload" class="btn btn-secondary">${esc(t('common.reloadYaml'))}</button>
        <button id="ov-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <div class="kpi-grid">
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.uptime'))}</div>
        <div class="kpi-value">${esc(fmtDurationSec(status.uptime_sec))}</div>
        <div class="kpi-sub">${esc(t('overview.goroutines', { count: status.goroutines ?? '—' }))}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.devicesOnline'))}</div>
        <div class="kpi-value">${esc(onlineCount)} <span class="muted">/ ${esc(knownCount)}</span></div>
        <div class="kpi-sub">${esc(t('overview.activeSessionsSub', { count: status.active_sessions ?? sessList.length }))}${status.mqttudp_enabled || (status.mqtt_connected_devices || 0) > 0 ? ` · MQTT: ${esc(status.mqtt_connected_devices || 0)}` : ''}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.turnsSinceStart'))}</div>
        <div class="kpi-value">${esc(status.turns ?? 0)}</div>
        <div class="kpi-sub">${esc(t('overview.errorsAndRadio', { errors: status.errors ?? 0, radio: status.media_streams ?? 0 }))}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.processMemory'))}</div>
        <div class="kpi-value">${esc(fmtBytes(status.rss_bytes))}</div>
        <div class="kpi-sub">heap: ${esc(fmtBytes(status.heap_alloc))}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.providers'))}</div>
        <div class="kpi-value" style="font-size:15px">${esc(status.asr_provider)} / ${esc(status.llm_provider)} / ${esc(status.tts_provider)}</div>
        <div class="kpi-sub">MQTT+UDP: ${esc(status.mqttudp_enabled ? t('common.on') : t('common.off'))}</div>
      </div>
      <div class="kpi-card">
        <div class="kpi-label">${esc(t('overview.otaKpi'))}</div>
        <div class="kpi-value" style="font-size:16px">${esc(status.ota_activation_enabled ? (status.ota_activation_mode || 'code') : t('common.off'))}</div>
        <div class="kpi-sub">${esc(t('overview.otaKpiSub', { pending: status.ota_pending_activations ?? 0, activated: status.ota_activated_devices ?? 0, fw: status.ota_firmware_count ?? 0, assets: status.ota_assets_count ?? 0 }))}</div>
      </div>
    </div>

    <div class="two-col">
      <section class="card">
        <div class="card-header">
          <h2>${esc(t('overview.activeSessions'))}</h2>
          <button class="btn btn-sm btn-secondary" data-go="devices">${esc(t('overview.allDevices'))}</button>
        </div>
        ${sessList.length === 0 ? `<p class="muted">${esc(t('overview.noActiveSessions'))}</p>` : `
          <div class="table-wrap">
            <table>
              <thead><tr><th>${esc(t('overview.colDevice'))}</th><th>${esc(t('overview.colTransport'))}</th><th>${esc(t('overview.colState'))}</th><th class="num">${esc(t('overview.colTurns'))}</th><th>${esc(t('overview.colRevision'))}</th></tr></thead>
              <tbody>
                ${sessList.map((s) => `
                  <tr>
                    <td><button class="btn btn-sm btn-secondary mono" data-dev="${esc(s.device_id)}">${esc(s.device_id)}</button></td>
                    <td>${esc(s.transport)}</td>
                    <td><span class="badge badge-ok">${esc(s.state)}</span></td>
                    <td class="num">${esc(s.turns)}</td>
                    <td class="mono muted">${esc(s.config_revision || '—')}</td>
                  </tr>
                `).join('')}
              </tbody>
            </table>
          </div>
        `}
      </section>

      <section class="card">
        <div class="card-header">
          <h2>${esc(t('overview.providerCheck'))}</h2>
        </div>
        <div id="ov-providers-out" class="muted">${esc(t('overview.providerCheckHint'))}</div>
      </section>
    </div>

    <section class="card">
      <div class="card-header"><h2>${esc(t('overview.stageLatencies'))}</h2></div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>${esc(t('overview.colStage'))}</th><th class="num">${esc(t('overview.colCalls'))}</th><th class="num">${esc(t('overview.colAvgMs'))}</th><th class="num">${esc(t('overview.colMaxMs'))}</th></tr></thead>
          <tbody>
            ${Object.entries(status.stages || {}).length === 0
              ? `<tr><td colspan="4" class="muted">${esc(t('overview.noStageData'))}</td></tr>`
              : Object.entries(status.stages || {}).map(([k, v]) => `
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
  `;

  ctx.container.querySelector('#ov-refresh')?.addEventListener('click', () => ctx.refresh());
  ctx.container.querySelector('#ov-reload')?.addEventListener('click', async () => {
    try {
      await apiFetch('/admin/api/reload', { method: 'POST' });
      ctx.showNotice(t('common.reloadOk'), 'ok');
      ctx.refresh();
    } catch (e) {
      ctx.showNotice(t('common.reloadErr', { err: e.message }), 'err');
    }
  });
  ctx.container.querySelector('#ov-test-prov')?.addEventListener('click', async () => {
    const out = ctx.container.querySelector('#ov-providers-out');
    out.innerHTML = esc(t('overview.providerChecking'));
    try {
      const r = await apiFetch('/admin/api/providers/test', { method: 'POST' });
      out.innerHTML = Object.entries(r || {}).map(([k, v]) => `
        <div style="margin-bottom:6px">
          <span class="badge ${v.ok ? 'badge-ok' : 'badge-err'}">${esc(k.toUpperCase())}: ${esc(v.ok ? 'OK' : t('common.error'))}</span>
          <span class="muted"> ${esc(Number(v.latency_ms || 0).toFixed(1))} ${esc(t('common.ms'))}</span>
          ${v.error ? `<div class="field-err">${esc(v.error)}</div>` : ''}
        </div>
      `).join('');
    } catch (e) {
      out.innerHTML = `<span class="field-err">${esc(e.message)}</span>`;
    }
  });
  ctx.container.querySelectorAll('[data-go]').forEach((b) =>
    b.addEventListener('click', () => ctx.navigate(b.dataset.go))
  );
  ctx.container.querySelectorAll('[data-dev]').forEach((b) =>
    b.addEventListener('click', () => ctx.navigate('devices', { deviceId: b.dataset.dev }))
  );
}
