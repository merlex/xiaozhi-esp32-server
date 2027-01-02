import { apiFetch, esc, fmtTime } from './api.js';
import { t } from './i18n/index.js';

export async function renderDevices(ctx) {
  const devices = await apiFetch('/admin/api/devices');
  if (ctx.isStale()) return;

  const list = Array.isArray(devices) ? devices : [];
  const onlineCount = list.filter((d) => d.online).length;

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <span class="badge badge-ok">${esc(t('devices.online', { count: onlineCount }))}</span>
        <span class="badge badge-muted">${esc(t('devices.total', { count: list.length }))}</span>
      </div>
      <div class="toolbar-group">
        <button id="dev-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <section class="card">
      ${list.length === 0 ? `<p class="muted">${esc(t('devices.empty'))}</p>` : `
        <div class="table-wrap">
          <table>
            <thead>
              <tr>
                <th>${esc(t('devices.colStatus'))}</th>
                <th>${esc(t('devices.colId'))}</th>
                <th>${esc(t('devices.colModel'))}</th>
                <th>${esc(t('devices.colFirmware'))}</th>
                <th>${esc(t('devices.colTransport'))}</th>
                <th class="num">${esc(t('devices.colSessions'))}</th>
                <th>${esc(t('devices.colLastSeen'))}</th>
                <th>${esc(t('devices.colAddr'))}</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              ${list.map((d) => `
                <tr class="${d.online ? 'row-online' : ''}">
                  <td>${d.online ? `<span class="badge badge-ok">online (${esc(d.active_sessions)})</span>` : '<span class="badge badge-muted">offline</span>'}</td>
                  <td class="mono">${esc(d.device_id)}</td>
                  <td>${esc(d.board_model || t('common.notProvided'))}</td>
                  <td class="mono">${esc(d.firmware_version || t('common.notProvided'))}</td>
                  <td>${esc(d.last_transport || t('common.notProvided'))}</td>
                  <td class="num">${esc(d.sessions)}</td>
                  <td>${esc(fmtTime(d.last_seen))}</td>
                  <td class="mono muted">${esc(d.last_addr || t('common.notProvided'))}</td>
                  <td><button class="btn btn-sm btn-secondary" data-open-dev="${esc(d.device_id)}">${esc(t('devices.cardBtn'))}</button></td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      `}
    </section>
  `;

  ctx.container.querySelector('#dev-refresh')?.addEventListener('click', () => ctx.refresh());
  ctx.container.querySelectorAll('[data-open-dev]').forEach((b) =>
    b.addEventListener('click', () => openDeviceModal(ctx, b.dataset.openDev))
  );

  if (ctx.params?.deviceId && !ctx.isBackground) {
    const id = ctx.params.deviceId;
    ctx.params.deviceId = null;
    openDeviceModal(ctx, id);
  }
}

async function openDeviceModal(ctx, deviceId) {
  let detail;
  try {
    detail = await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId));
  } catch (e) {
    if (ctx.isStale()) return;
    ctx.showNotice(t('devices.detailErr', { err: e.message }), 'err');
    return;
  }
  if (ctx.isStale()) return;
  const d = detail.device || {};
  const sessions = detail.active_sessions || [];
  const audio = d.audio_params;
  const caps = d.capabilities;
  const np = t('common.notProvided');
  const yes = t('common.yes');
  const no = t('common.no');

  const html = `
    <div style="margin-bottom:10px;display:flex;gap:8px;flex-wrap:wrap;align-items:center">
      ${detail.online ? `<span class="badge badge-ok">${esc(t('devices.statusOnline'))}</span>` : `<span class="badge badge-muted">${esc(t('devices.statusOffline'))}</span>`}
      <span class="mono muted">${esc(t('devices.sessionsTotal', { count: d.sessions ?? 0 }))}</span>
      <button type="button" class="btn btn-sm btn-secondary" id="dd-events">${esc(t('devices.goEvents'))}</button>
      <button type="button" class="btn btn-sm btn-secondary" id="dd-stats">${esc(t('devices.goStats'))}</button>
    </div>

    <table class="kv-table" style="margin-bottom:14px">
      <tbody>
        <tr><td>device_id</td><td class="mono">${esc(d.device_id)}</td></tr>
        <tr><td>board_model</td><td>${esc(d.board_model || np)}</td></tr>
        <tr><td>firmware_version</td><td class="mono">${esc(d.firmware_version || np)}</td></tr>
        <tr><td>ota_source / updated</td><td>${d.ota_updated_at ? `${esc(d.ota_source || 'ota')} · ${esc(fmtTime(d.ota_updated_at))}` : esc(np)}</td></tr>
        <tr><td>last_transport</td><td>${esc(d.last_transport || np)}</td></tr>
        <tr><td>ws_protocol_version</td><td>${d.ws_protocol_version ? `v${esc(d.ws_protocol_version)}` : esc(np)}</td></tr>
        <tr><td>last_revision</td><td class="mono">${esc(d.last_revision || np)}</td></tr>
        <tr><td>last_seen</td><td>${esc(fmtTime(d.last_seen))}</td></tr>
        <tr><td>last_addr</td><td class="mono">${esc(d.last_addr || np)}</td></tr>
        <tr><td>audio_params</td><td class="mono">${audio ? `${esc(audio.format)} ${esc(audio.sample_rate)}Hz ${esc(audio.channels)}ch ${esc(audio.frame_duration)}ms` : esc(np)}</td></tr>
        <tr><td>capabilities</td><td>${caps ? `AEC: ${esc(caps.aec ? yes : no)} · MCP: ${esc(caps.mcp ? yes : no)} · UDP probe: ${esc(caps.udp_probe ? yes : no)}` : esc(np)}</td></tr>
        <tr><td>hello_updated_at</td><td>${d.hello_updated_at ? esc(fmtTime(d.hello_updated_at)) : esc(np)}</td></tr>
      </tbody>
    </table>

    <h3>${esc(t('devices.activeSessionsTitle', { count: sessions.length }))}</h3>
    ${sessions.length === 0 ? `<p class="muted">${esc(t('devices.noActiveSessions'))}</p>` : `
      <div class="table-wrap">
        <table>
          <thead><tr><th>${esc(t('devices.colSessionId'))}</th><th>${esc(t('devices.colTransport'))}</th><th>${esc(t('devices.colState'))}</th><th class="num">${esc(t('devices.colTurns'))}</th><th>${esc(t('devices.colRevision'))}</th><th>${esc(t('devices.colSince'))}</th><th></th></tr></thead>
          <tbody>
            ${sessions.map((s) => `
              <tr>
                <td class="mono muted">${esc(s.session_id.slice(0, 12))}…</td>
                <td>${esc(s.transport)}</td>
                <td><span class="badge badge-ok">${esc(s.state)}</span></td>
                <td class="num">${esc(s.turns)}</td>
                <td class="mono">${esc(s.config_revision || '—')}</td>
                <td>${esc(fmtTime(s.since))}</td>
                <td><button type="button" class="btn btn-sm" data-disc-sid="${esc(s.session_id)}">${esc(t('devices.reconnectSession'))}</button></td>
              </tr>
            `).join('')}
          </tbody>
        </table>
      </div>
    `}
    <div class="modal-footer">
      <button type="button" class="btn" id="dd-close">${esc(t('common.close'))}</button>
    </div>
  `;
  const modalId = ctx.openModal(t('devices.detailTitle', { id: deviceId }), html);
  document.getElementById('dd-close').onclick = () => ctx.closeModal(modalId);
  document.getElementById('dd-events').onclick = () => { ctx.closeModal(modalId); ctx.navigate('events', { deviceId }); };
  document.getElementById('dd-stats').onclick = () => { ctx.closeModal(modalId); ctx.navigate('stats', { deviceId }); };
  document.querySelectorAll('[data-disc-sid]').forEach((btn) => {
    btn.onclick = async () => {
      const sid = btn.dataset.discSid;
      try {
        await apiFetch('/admin/api/sessions/' + encodeURIComponent(sid) + '/disconnect', { method: 'POST' });
        if (ctx.isStale()) return;
        ctx.showNotice(t('devices.sessionReconnected'), 'ok');
        ctx.closeModal(modalId);
        ctx.refresh();
      } catch (e) {
        if (!ctx.isStale()) ctx.showNotice(e.message, 'err');
      }
    };
  });
}
