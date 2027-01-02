import { apiFetch, esc, fmtTime } from './api.js';
import { t } from './i18n/index.js';

const CANONICAL_EMOTIONS = [
  ['neutral', '😶'], ['happy', '🙂'], ['laughing', '😆'], ['funny', '😂'],
  ['sad', '😔'], ['angry', '😠'], ['crying', '😭'], ['loving', '😍'],
  ['embarrassed', '😳'], ['surprised', '😯'], ['shocked', '😱'], ['thinking', '🤔'],
  ['winking', '😉'], ['cool', '😎'], ['relaxed', '😌'], ['delicious', '🤤'],
  ['kissy', '😘'], ['confident', '😏'], ['sleepy', '😴'], ['silly', '😜'],
  ['confused', '🙄'],
];

function emotionOptionsHtml(selected = 'happy') {
  return CANONICAL_EMOTIONS.map(
    ([name, emoji]) => `<option value="${esc(name)}" ${name === selected ? 'selected' : ''}>${emoji} ${esc(name)}</option>`
  ).join('');
}

export async function renderDevices(ctx) {
  const devices = await apiFetch('/admin/api/devices');
  if (ctx.isStale()) return;

  const list = Array.isArray(devices) ? devices : [];
  const onlineCount = list.filter((d) => d.online).length;
  const mqttCount = list.filter((d) => d.mqtt_connected).length;

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <span class="badge badge-ok">${esc(t('devices.online', { count: onlineCount }))}</span>
        <span class="badge badge-info">${esc(t('devices.mqttCount', { count: mqttCount }))}</span>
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
                <tr class="${d.online || d.mqtt_connected ? 'row-online' : ''}">
                  <td>${d.online ? `<span class="badge badge-ok">online (${esc(d.active_sessions)})</span>` : '<span class="badge badge-muted">offline</span>'}${d.mqtt_connected ? ` <span class="badge badge-info">${esc(t('devices.mqttConnected'))}</span>` : ''}</td>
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
  const tf = d.text_font;
  const np = t('common.notProvided');
  const yes = t('common.yes');
  const no = t('common.no');

  const html = `
    <div style="margin-bottom:10px;display:flex;gap:8px;flex-wrap:wrap;align-items:center">
      ${detail.online ? `<span class="badge badge-ok">${esc(t('devices.statusOnline'))}</span>` : `<span class="badge badge-muted">${esc(t('devices.statusOffline'))}</span>`}
      ${detail.mqtt_connected ? `<span class="badge badge-info">${esc(t('devices.mqttConnected'))}</span>` : ''}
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
        <tr><td>capabilities</td><td>${caps ? `AEC: ${esc(caps.aec ? yes : no)} · MCP: ${esc(caps.mcp ? yes : no)} · UDP probe: ${esc(caps.udp_probe ? yes : no)} · glyph_push: ${esc(caps.glyph_push ? yes : no)}` : esc(np)}</td></tr>
        <tr><td>text_font</td><td class="mono">${tf ? `${esc(tf.bundle)} / ${esc(tf.charset)} / ${esc(tf.size)}px / ${esc(tf.bpp)}bpp` : esc(np)}</td></tr>
        <tr><td>hello_updated_at</td><td>${d.hello_updated_at ? esc(fmtTime(d.hello_updated_at)) : esc(np)}</td></tr>
      </tbody>
    </table>

    <h3>${esc(t('devices.actionsTitle'))}</h3>
    <div style="margin-bottom:8px;display:flex;gap:8px;flex-wrap:wrap">
      <button type="button" class="btn btn-sm btn-secondary" data-cmd-open="notify">${esc(t('devices.actionNotify'))}</button>
      <button type="button" class="btn btn-sm btn-secondary" data-cmd-open="alert">${esc(t('devices.actionAlert'))}</button>
      <button type="button" class="btn btn-sm btn-secondary" data-cmd-open="emotion">${esc(t('devices.actionEmotion'))}</button>
      <button type="button" class="btn btn-sm btn-secondary" data-cmd-open="custom">${esc(t('devices.actionCustom'))}</button>
      <button type="button" class="btn btn-sm" id="dd-cmd-reboot">${esc(t('devices.actionReboot'))}</button>
    </div>
    <div id="dd-cmd-form" class="card hidden" style="margin:8px 0;padding:10px"></div>
    <div id="dd-cmd-status" class="notice hidden" role="status" aria-live="polite" style="margin:8px 0 12px"></div>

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
  const statusEl = document.getElementById('dd-cmd-status');
  const formEl = document.getElementById('dd-cmd-form');
  const isCurrentModal = () => !ctx.isStale() && statusEl && document.contains(statusEl);
  const showModalStatus = (msg, kind = 'info') => {
    if (!isCurrentModal()) return;
    if (!msg) {
      statusEl.className = 'notice hidden';
      statusEl.textContent = '';
      return;
    }
    statusEl.className = `notice notice-${kind}`;
    statusEl.textContent = msg;
  };
  document.getElementById('dd-close').onclick = () => ctx.closeModal(modalId);
  document.getElementById('dd-events').onclick = () => { ctx.closeModal(modalId); ctx.navigate('events', { deviceId }); };
  document.getElementById('dd-stats').onclick = () => { ctx.closeModal(modalId); ctx.navigate('stats', { deviceId }); };
  const sendCmd = async (action, payload) => {
    try {
      showModalStatus(t('devices.cmdSending'), 'info');
      const res = await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId) + '/' + action, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!isCurrentModal()) return;
      const warn = res?.warning ? ` (${res.warning})` : '';
      showModalStatus(t('devices.cmdSent', { transport: res?.transport || 'ok' }) + warn, 'ok');
    } catch (e) {
      if (isCurrentModal()) showModalStatus(e.message || String(e), 'err');
    }
  };
  let activeForm = '';
  const renderForm = (kind) => {
    if (!formEl) return;
    if (activeForm === kind) {
      activeForm = '';
      formEl.className = 'card hidden';
      formEl.innerHTML = '';
      return;
    }
    activeForm = kind;
    showModalStatus('');
    formEl.className = 'card';
    if (kind === 'notify') {
      formEl.innerHTML = `
        <div style="display:flex;flex-direction:column;gap:8px">
          <div style="display:flex;gap:12px;align-items:center;flex-wrap:wrap">
            <label><input type="radio" name="dd-notify-mode" value="text" checked> ${esc(t('devices.notifyModeText'))}</label>
            <label><input type="radio" name="dd-notify-mode" value="audio_url"> ${esc(t('devices.notifyModeUrl'))}</label>
            <label style="margin-left:auto"><input type="checkbox" id="dd-notify-force"> ${esc(t('devices.notifyForce'))}</label>
          </div>
          <input type="text" id="dd-notify-value" placeholder="${esc(t('devices.promptNotifyText'))}">
          <div style="display:flex;gap:8px;justify-content:flex-end">
            <button type="button" class="btn btn-sm btn-primary" id="dd-notify-send">${esc(t('devices.sendBtn'))}</button>
          </div>
        </div>`;
      const valEl = document.getElementById('dd-notify-value');
      formEl.querySelectorAll('input[name="dd-notify-mode"]').forEach((r) => {
        r.onchange = () => {
          valEl.placeholder = r.value === 'audio_url' ? 'https://example.com/audio.ogg' : t('devices.promptNotifyText');
        };
      });
      document.getElementById('dd-notify-send').onclick = async () => {
        const mode = formEl.querySelector('input[name="dd-notify-mode"]:checked')?.value || 'text';
        const val = valEl.value.trim();
        const force = Boolean(document.getElementById('dd-notify-force')?.checked);
        if (!val) {
          showModalStatus(t('devices.valueRequired'), 'err');
          return;
        }
        const body = mode === 'audio_url' ? { audio_url: val, force } : { text: val, force };
        await sendCmd('notify', body);
      };
      valEl.focus();
    } else if (kind === 'alert') {
      formEl.innerHTML = `
        <div style="display:flex;flex-direction:column;gap:8px">
          <div style="display:flex;gap:8px;flex-wrap:wrap">
            <input type="text" id="dd-alert-status" value="warning" placeholder="${esc(t('devices.alertStatus'))}" style="flex:1;min-width:120px">
            <select id="dd-alert-emotion" aria-label="${esc(t('devices.actionEmotion'))}">${emotionOptionsHtml('surprised')}</select>
          </div>
          <input type="text" id="dd-alert-message" placeholder="${esc(t('devices.promptAlertMsg'))}">
          <div style="display:flex;gap:8px;justify-content:flex-end">
            <button type="button" class="btn btn-sm btn-primary" id="dd-alert-send">${esc(t('devices.sendBtn'))}</button>
          </div>
        </div>`;
      document.getElementById('dd-alert-send').onclick = async () => {
        const status = document.getElementById('dd-alert-status').value.trim();
        const message = document.getElementById('dd-alert-message').value.trim();
        const emotion = document.getElementById('dd-alert-emotion').value;
        if (!status || !message || !emotion) {
          showModalStatus(t('devices.valueRequired'), 'err');
          return;
        }
        await sendCmd('alert', { status, message, emotion });
      };
      document.getElementById('dd-alert-message').focus();
    } else if (kind === 'emotion') {
      formEl.innerHTML = `
        <div style="display:flex;gap:8px;align-items:center;flex-wrap:wrap">
          <select id="dd-em-select" aria-label="${esc(t('devices.actionEmotion'))}" style="flex:1">${emotionOptionsHtml('happy')}</select>
          <button type="button" class="btn btn-sm btn-primary" id="dd-em-send">${esc(t('devices.sendBtn'))}</button>
        </div>`;
      document.getElementById('dd-em-send').onclick = async () => {
        const emotion = document.getElementById('dd-em-select').value;
        await sendCmd('emotion', { emotion });
      };
      document.getElementById('dd-em-select').focus();
    } else if (kind === 'custom') {
      formEl.innerHTML = `
        <div style="display:flex;flex-direction:column;gap:8px">
          <textarea id="dd-custom-json" rows="4" class="mono" placeholder="${esc(t('devices.promptCustomJson'))}">{}</textarea>
          <div style="display:flex;gap:8px;justify-content:flex-end">
            <button type="button" class="btn btn-sm btn-primary" id="dd-custom-send">${esc(t('devices.sendBtn'))}</button>
          </div>
        </div>`;
      document.getElementById('dd-custom-send').onclick = async () => {
        const raw = document.getElementById('dd-custom-json').value;
        let obj;
        try { obj = JSON.parse(raw); } catch { obj = null; }
        if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
          showModalStatus(t('devices.invalidJson'), 'err');
          return;
        }
        await sendCmd('custom', { payload: obj });
      };
      document.getElementById('dd-custom-json').focus();
    }
  };
  document.querySelectorAll('[data-cmd-open]').forEach((btn) => {
    btn.onclick = () => renderForm(btn.dataset.cmdOpen);
  });
  document.getElementById('dd-cmd-reboot').onclick = async () => {
    if (!window.confirm(t('devices.confirmReboot', { id: deviceId }))) return;
    await sendCmd('system', { command: 'reboot' });
  };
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
