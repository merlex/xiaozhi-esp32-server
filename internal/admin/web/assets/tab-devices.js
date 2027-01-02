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
                <th>${esc(t('devices.colActivation'))}</th>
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
                  <td><span class="badge ${d.activation_status === 'activated' || d.activation_status === 'whitelisted' ? 'badge-ok' : (d.activation_status === 'pending' ? 'badge-warn' : 'badge-muted')}">${esc(d.activation_status ? t('ota.status.' + d.activation_status) : t('common.notProvided'))}</span></td>
                  <td class="mono">${esc(d.device_id)}</td>
                  <td>${esc(d.board_model || t('common.notProvided'))}</td>
                  <td class="mono">${esc(d.firmware_version || t('common.notProvided'))}${d.ota_target ? `<div><span class="badge badge-info">${esc(t('devices.otaTargetBadge', { version: d.ota_target.version }))}${d.ota_target.force ? ' · force' : ''}${d.ota_target.offered_at ? ' · offered' : ''}</span></div>` : ''}</td>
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
      ${detail.activation_status ? `<span class="badge ${detail.activation_status === 'activated' || detail.activation_status === 'whitelisted' ? 'badge-ok' : (detail.activation_status === 'pending' ? 'badge-warn' : 'badge-muted')}">${esc(t('devices.colActivation'))}: ${esc(t('ota.status.' + detail.activation_status))}</span>` : ''}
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
        <tr><td>ota_metadata</td><td class="mono">${esc(d.language || np)} · ${esc(d.chip_model || np)} · flash: ${d.flash_size ? esc(d.flash_size) : esc(np)} · client_id: ${esc(d.client_id || np)}</td></tr>
        <tr><td>partitions</td><td class="mono">running: ${esc(d.running_partition || np)} · ota: ${d.ota_partition_size ? esc(d.ota_partition_size) : esc(np)} · assets: ${d.assets_partition_size ? esc(d.assets_partition_size) : esc(np)}</td></tr>
        <tr><td>elf_sha256 / serial</td><td class="mono" title="${esc(d.elf_sha256 || '')}">${esc((d.elf_sha256 || '').slice(0, 16) || np)} · v${esc(d.activation_version || 1)} · ${esc(d.serial_number || np)}</td></tr>
        <tr><td>ota_mcp_20260728</td><td>${d.ota_has_mcp_20260728 ? esc(d.ota_mcp_20260728 ? yes : no) : esc(np)}</td></tr>
        <tr><td>ota_target</td><td class="mono">${detail.ota_target ? `${esc(detail.ota_target.version)} (${esc(detail.ota_target.firmware_id.slice(0, 8))})${detail.ota_target.force ? ' · force' : ''}${detail.ota_target.offered_at ? ' · offered' : ''}${detail.ota_target.updated_at ? ` · ${esc(fmtTime(detail.ota_target.updated_at))}` : ''}` : esc(np)}</td></tr>
        <tr><td>last_transport</td><td>${esc(d.last_transport || np)}</td></tr>
        <tr><td>ws_protocol_version</td><td>${d.ws_protocol_version ? `v${esc(d.ws_protocol_version)}` : esc(np)}</td></tr>
        <tr><td>last_revision</td><td class="mono">${esc(d.last_revision || np)}</td></tr>
        <tr><td>last_seen</td><td>${esc(fmtTime(d.last_seen))}</td></tr>
        <tr><td>last_addr</td><td class="mono">${esc(d.last_addr || np)}</td></tr>
        <tr><td>audio_params</td><td class="mono">${audio ? `${esc(audio.format)} ${esc(audio.sample_rate)}Hz ${esc(audio.channels)}ch ${esc(audio.frame_duration)}ms` : esc(np)}</td></tr>
        <tr><td>capabilities</td><td>${caps ? `AEC: ${esc(caps.aec ? yes : no)} · MCP: ${esc(caps.mcp ? yes : no)} · MCP 2026-07-28: ${esc(caps.mcp_20260728 ? yes : no)} · MCP protocol: ${esc(caps.mcp_protocol_version || np)} · Vision: ${esc(caps.vision_capable ? yes : no)} · UDP probe: ${esc(caps.udp_probe ? yes : no)} · glyph_push: ${esc(caps.glyph_push ? yes : no)}` : esc(np)}</td></tr>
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
      <button type="button" class="btn btn-sm btn-secondary" id="dd-ota-target-btn">${esc(t('devices.otaTargetBtn'))}</button>
      <button type="button" class="btn btn-sm btn-secondary" id="dd-ota-asset-btn">${esc(t('devices.otaPushAssetBtn'))}</button>
    </div>
    <div id="dd-cmd-form" class="card hidden" style="margin:8px 0;padding:10px"></div>
    <div id="dd-ota-form" class="card hidden" style="margin:8px 0;padding:10px"></div>
    <div id="dd-cmd-status" class="notice hidden" role="status" aria-live="polite" style="margin:8px 0 12px"></div>

    <h3>${esc(t('devices.mcpTitle'))}</h3>
    <div class="card" style="margin:8px 0 12px;padding:10px">
      <div id="dd-mcp-badges" style="display:flex;gap:6px;flex-wrap:wrap;margin-bottom:8px"></div>
      <div id="dd-mcp-result" class="notice hidden" role="status" aria-live="polite" style="margin:0 0 8px"></div>
      <div id="dd-mcp-form" class="card hidden" style="margin:0 0 8px;padding:10px"></div>
      <div id="dd-mcp-tools" class="table-wrap"></div>
      <div id="dd-mcp-image" style="margin-top:8px"></div>
    </div>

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
  const otaFormEl = document.getElementById('dd-ota-form');
  document.getElementById('dd-ota-target-btn').onclick = async () => {
    if (!otaFormEl) return;
    otaFormEl.className = 'card';
    otaFormEl.innerHTML = `<p class="muted">${esc(t('common.refresh'))}...</p>`;
    try {
      const fws = await apiFetch('/admin/api/ota/firmware');
      if (!isCurrentModal()) return;
      const list = Array.isArray(fws) ? fws : [];
      otaFormEl.innerHTML = `
        <div style="display:flex;gap:8px;flex-wrap:wrap;align-items:center">
          <select id="dd-target-fw">
            ${list.map((f) => `<option value="${esc(f.id)}">${esc(f.board_model)} v${esc(f.version)} (${esc(f.status)})</option>`).join('')}
          </select>
          <label><input type="checkbox" id="dd-target-force"> force</label>
          <button type="button" class="btn btn-sm btn-primary" id="dd-target-save">${esc(t('common.save'))}</button>
          <button type="button" class="btn btn-sm" id="dd-target-clear">${esc(t('ota.clearTargetBtn'))}</button>
        </div>`;
      document.getElementById('dd-target-save').onclick = async () => {
        const firmware_id = document.getElementById('dd-target-fw')?.value || '';
        const force = Boolean(document.getElementById('dd-target-force')?.checked);
        try {
          await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId) + '/ota/target', {
            method: 'POST',
            body: { firmware_id, force },
          });
          showModalStatus(t('ota.targetSaved'), 'ok');
        } catch (e) {
          showModalStatus(e.message || String(e), 'err');
        }
      };
      document.getElementById('dd-target-clear').onclick = async () => {
        try {
          await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId) + '/ota/target', {
            method: 'POST',
            body: { clear: true },
          });
          showModalStatus(t('ota.targetCleared'), 'ok');
        } catch (e) {
          showModalStatus(e.message || String(e), 'err');
        }
      };
    } catch (e) {
      if (isCurrentModal()) showModalStatus(e.message || String(e), 'err');
    }
  };
  document.getElementById('dd-ota-asset-btn').onclick = async () => {
    if (!otaFormEl) return;
    otaFormEl.className = 'card';
    otaFormEl.innerHTML = `<p class="muted">${esc(t('common.refresh'))}...</p>`;
    try {
      const assets = await apiFetch('/admin/api/ota/assets');
      if (!isCurrentModal()) return;
      const list = Array.isArray(assets) ? assets : [];
      otaFormEl.innerHTML = `
        <div style="display:flex;gap:8px;flex-wrap:wrap;align-items:center">
          <select id="dd-asset-sel">
            ${list.map((a) => `<option value="${esc(a.id)}">${esc(a.name)} (${esc(a.format)})</option>`).join('')}
          </select>
          <label><input type="checkbox" id="dd-asset-reboot" checked> ${esc(t('ota.rebootAfterPush'))}</label>
          <label><input type="checkbox" id="dd-asset-confirm"> ${esc(t('ota.confirmPush'))}</label>
          <button type="button" class="btn btn-sm btn-primary" id="dd-asset-send">${esc(t('devices.sendBtn'))}</button>
        </div>`;
      document.getElementById('dd-asset-send').onclick = async () => {
        const asset_id = document.getElementById('dd-asset-sel')?.value || '';
        const reboot = Boolean(document.getElementById('dd-asset-reboot')?.checked);
        const confirm = Boolean(document.getElementById('dd-asset-confirm')?.checked);
        try {
          const res = await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId) + '/ota/push-asset', {
            method: 'POST',
            body: { asset_id, reboot, confirm },
          });
          showModalStatus(t('ota.pushAssetOk') + (res?.warning ? ` (${res.warning})` : ''), 'ok');
        } catch (e) {
          showModalStatus(e.message || String(e), 'err');
        }
      };
    } catch (e) {
      if (isCurrentModal()) showModalStatus(e.message || String(e), 'err');
    }
  };
  const sendCmd = async (action, payload) => {
    try {
      showModalStatus(t('devices.cmdSending'), 'info');
      const res = await apiFetch('/admin/api/devices/' + encodeURIComponent(deviceId) + '/' + action, {
        method: 'POST',
        body: payload,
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

  const mcpPrefix = '/admin/api/devices/' + encodeURIComponent(deviceId) + '/mcp';
  const mcpBadgesEl = document.getElementById('dd-mcp-badges');
  const mcpResultEl = document.getElementById('dd-mcp-result');
  const mcpFormEl = document.getElementById('dd-mcp-form');
  const mcpToolsEl = document.getElementById('dd-mcp-tools');
  const mcpImageEl = document.getElementById('dd-mcp-image');
  let mcpToolsData = [];
  let mcpAllowFirmware = false;
  const mcpCurrent = () => !ctx.isStale() && mcpToolsEl && document.contains(mcpToolsEl);
  const showMCPStatus = (msg, kind = 'info') => {
    if (!mcpCurrent()) return;
    if (!msg) {
      mcpResultEl.className = 'notice hidden';
      mcpResultEl.textContent = '';
      return;
    }
    mcpResultEl.className = `notice notice-${kind}`;
    mcpResultEl.textContent = msg;
  };
  const resetMCPForm = () => {
    if (mcpFormEl) {
      mcpFormEl.className = 'card hidden';
      mcpFormEl.innerHTML = '';
    }
  };
  const clip = (s, n = 400) => {
    const str = String(s ?? '');
    return str.length > n ? str.slice(0, n) + '…' : str;
  };
  const toolSchemaText = (tool) => {
    const raw = tool?.input_schema;
    if (!raw) return '';
    if (typeof raw === 'string') return raw.trim();
    if (typeof raw === 'object') {
      try {
        return Object.keys(raw).length ? JSON.stringify(raw, null, 2) : '';
      } catch {
        return '';
      }
    }
    return '';
  };
  const callMCP = async (name, args = {}, confirm = false) => {
    showMCPStatus(t('devices.mcpCalling'), 'info');
    try {
      const res = await apiFetch(mcpPrefix + '/call', {
        method: 'POST',
        body: { name, arguments: args, confirm: !!confirm },
      });
      if (!mcpCurrent()) return;
      if (res && res.is_error) {
        showMCPStatus(t('devices.mcpCallToolErr', { content: clip(res.content || '') }), 'err');
      } else {
        showMCPStatus(t('devices.mcpCallOk', { content: clip(res?.content || 'ok') }), 'ok');
      }
    } catch (e) {
      if (mcpCurrent()) showMCPStatus(e.message || String(e), 'err');
    }
  };
  const renderSnapshotForm = () => {
    if (!mcpFormEl) return;
    resetMCPForm();
    mcpFormEl.className = 'card';
    mcpFormEl.innerHTML = `
      <div style="display:flex;flex-direction:column;gap:8px">
        <div style="font-weight:600">${esc(t('devices.mcpSnapshotTitle'))}</div>
        <label>${esc(t('devices.mcpQualityLabel'))}
          <input type="number" id="dd-mcp-quality" min="1" max="100" value="80" style="width:90px">
        </label>
        <div style="display:flex;gap:8px;justify-content:flex-end">
          <button type="button" class="btn btn-sm btn-primary" id="dd-mcp-snapshot-btn">${esc(t('devices.mcpSnapshotBtn'))}</button>
        </div>
      </div>`;
    document.getElementById('dd-mcp-snapshot-btn').onclick = async () => {
      const quality = Number(document.getElementById('dd-mcp-quality').value || 80);
      if (!Number.isInteger(quality) || quality < 1 || quality > 100) {
        showMCPStatus(t('devices.mcpQualityInvalid'), 'err');
        return;
      }
      showMCPStatus(t('devices.mcpCalling'), 'info');
      try {
        const res = await apiFetch(mcpPrefix + '/snapshot', { method: 'POST', body: { quality } });
        if (!mcpCurrent()) return;
        showMCPStatus(t('devices.mcpSnapshotOk', { bytes: res?.bytes ?? 0 }), 'ok');
        if (res?.data_base64 && mcpImageEl) {
          const img = document.createElement('img');
          img.alt = t('devices.mcpImageAlt');
          img.style.maxWidth = '100%';
          img.style.borderRadius = '6px';
          img.src = 'data:image/jpeg;base64,' + res.data_base64;
          mcpImageEl.innerHTML = '';
          mcpImageEl.appendChild(img);
        }
      } catch (e) {
        if (mcpCurrent()) showMCPStatus(e.message || String(e), 'err');
      }
    };
  };
  const renderPreviewForm = () => {
    if (!mcpFormEl) return;
    resetMCPForm();
    mcpFormEl.className = 'card';
    mcpFormEl.innerHTML = `
      <div style="display:flex;flex-direction:column;gap:8px">
        <div style="font-weight:600">${esc(t('devices.mcpPreviewTitle'))}</div>
        <label>${esc(t('devices.mcpPreviewFileLabel'))}
          <input type="file" id="dd-mcp-preview-file" accept="image/*">
        </label>
        <label>${esc(t('devices.mcpPreviewUrlLabel'))}
          <input type="text" id="dd-mcp-preview-url" placeholder="https://example.com/image.png">
        </label>
        <p class="muted" style="margin:0">${esc(t('devices.mcpPreviewHint'))}</p>
        <div style="display:flex;gap:8px;justify-content:flex-end">
          <button type="button" class="btn btn-sm btn-primary" id="dd-mcp-preview-btn">${esc(t('devices.mcpPreviewBtn'))}</button>
        </div>
      </div>`;
    document.getElementById('dd-mcp-preview-btn').onclick = async () => {
      const fileInput = document.getElementById('dd-mcp-preview-file');
      const urlInput = document.getElementById('dd-mcp-preview-url');
      const file = fileInput?.files && fileInput.files[0];
      const url = (urlInput?.value || '').trim();
      if (!file && !url) {
        showMCPStatus(t('devices.valueRequired'), 'err');
        return;
      }
      showMCPStatus(t('devices.mcpCalling'), 'info');
      try {
        let res;
        if (file) {
          const fd = new FormData();
          fd.append('file', file);
          res = await apiFetch(mcpPrefix + '/preview', { method: 'POST', body: fd });
        } else {
          res = await apiFetch(mcpPrefix + '/preview', { method: 'POST', body: { url } });
        }
        if (!mcpCurrent()) return;
        showMCPStatus(t('devices.mcpPreviewOk', { bytes: res?.bytes ?? 0 }), 'ok');
      } catch (e) {
        if (mcpCurrent()) showMCPStatus(e.message || String(e), 'err');
      }
    };
  };
  const renderFirmwareForm = (tool) => {
    if (!mcpFormEl) return;
    resetMCPForm();
    if (mcpAllowFirmware !== true) {
      showMCPStatus(t('devices.mcpFirmwareDisabledHint'), 'err');
      return;
    }
    mcpFormEl.className = 'card';
    mcpFormEl.innerHTML = `
      <div style="display:flex;flex-direction:column;gap:8px">
        <div style="font-weight:600">${esc(tool.name)}</div>
        <label>${esc(t('devices.mcpFirmwareUrlLabel'))}
          <input type="text" id="dd-mcp-fw-url" placeholder="https://example.com/firmware.bin">
        </label>
        <div style="display:flex;gap:8px;justify-content:flex-end">
          <button type="button" class="btn btn-sm btn-primary" id="dd-mcp-fw-btn">${esc(t('devices.mcpFirmwareBtn'))}</button>
        </div>
      </div>`;
    document.getElementById('dd-mcp-fw-btn').onclick = async () => {
      const url = (document.getElementById('dd-mcp-fw-url')?.value || '').trim();
      if (!url) {
        showMCPStatus(t('devices.valueRequired'), 'err');
        return;
      }
      if (!window.confirm(t('devices.mcpConfirmFirmware', { name: tool.name, url }))) return;
      await callMCP(tool.name, { url }, true);
    };
  };
  const renderGenericForm = (tool) => {
    if (!mcpFormEl) return;
    resetMCPForm();
    mcpFormEl.className = 'card';
    const needConfirm = (tool.risk || 'safe') !== 'safe';
    const confirmHtml = needConfirm
      ? `<label><input type="checkbox" id="dd-mcp-generic-confirm"> ${esc(t('devices.mcpGenericConfirmLabel'))}</label>`
      : '';
    const schema = toolSchemaText(tool);
    const schemaHtml = schema
      ? `<details><summary>${esc(t('devices.mcpSchemaLabel'))}</summary><pre class="mono" style="white-space:pre-wrap;margin:4px 0 0;font-size:12px">${esc(schema)}</pre></details>`
      : '';
    mcpFormEl.innerHTML = `
      <div style="display:flex;flex-direction:column;gap:8px">
        <div class="mono" style="font-weight:600">${esc(tool.name)}</div>
        ${schemaHtml}
        <label>${esc(t('devices.mcpGenericArgsLabel'))}
          <textarea id="dd-mcp-generic-args" rows="3" class="mono">{}</textarea>
        </label>
        ${confirmHtml}
        <div style="display:flex;gap:8px;justify-content:flex-end">
          <button type="button" class="btn btn-sm btn-primary" id="dd-mcp-generic-btn">${esc(t('devices.mcpGenericBtn'))}</button>
        </div>
      </div>`;
    document.getElementById('dd-mcp-generic-btn').onclick = async () => {
      let args;
      try { args = JSON.parse(document.getElementById('dd-mcp-generic-args').value || '{}'); } catch { args = null; }
      if (!args || typeof args !== 'object' || Array.isArray(args)) {
        showMCPStatus(t('devices.invalidJson'), 'err');
        return;
      }
      const confirmed = Boolean(document.getElementById('dd-mcp-generic-confirm')?.checked);
      if (needConfirm && !confirmed) {
        showMCPStatus(t('devices.mcpConfirmRequired'), 'err');
        return;
      }
      await callMCP(tool.name, args, confirmed);
    };
  };
  const renderMCP = (data) => {
    if (!mcpCurrent()) return;
    mcpAllowFirmware = Boolean(data?.allow_firmware_tools);
    mcpToolsData = Array.isArray(data?.tools) ? data.tools : [];
    if (mcpBadgesEl) {
      const proto = data?.protocol_version || t('common.notProvided');
      const transport = data?.transport || t('common.notProvided');
      mcpBadgesEl.innerHTML = `
        <span class="badge badge-muted">${esc(t('devices.mcpTransport', { value: transport }))}</span>
        <span class="badge badge-info">${esc(t('devices.mcpProtocol', { version: proto }))}</span>
        <span class="badge ${data?.vision_capable ? 'badge-ok' : 'badge-muted'}">${esc(t('devices.mcpVision', { value: data?.vision_capable ? t('common.yes') : t('common.no') }))}</span>
        <span class="badge ${mcpAllowFirmware ? 'badge-warn' : 'badge-muted'}">${esc(t('devices.mcpFirmwareTools', { value: mcpAllowFirmware ? t('common.on') : t('common.off') }))}</span>
      `;
    }
    if (!mcpToolsEl) return;
    if (mcpToolsData.length === 0) {
      mcpToolsEl.innerHTML = `<p class="muted">${esc(t('devices.mcpNoTools'))}</p>`;
      return;
    }
    const rows = mcpToolsData.map((tool) => {
      const name = tool.name || '';
      const risk = tool.risk || 'safe';
      const riskLabel = risk === 'firmware' ? t('devices.mcpRiskFirmware') : (risk === 'confirm' ? t('devices.mcpRiskConfirm') : t('devices.mcpRiskSafe'));
      const riskClass = risk === 'safe' ? 'badge-ok' : (risk === 'firmware' ? 'badge-warn' : 'badge-info');
      let action = 'generic';
      let actionLabel = t('devices.mcpCall');
      if (name === 'self.get_system_info' || name === 'self.screen.get_info') {
        action = 'run'; actionLabel = t('devices.mcpRun');
      } else if (name === 'self.screen.snapshot') {
        action = 'snapshot'; actionLabel = t('devices.mcpSnapshot');
      } else if (name === 'self.screen.preview_image') {
        action = 'preview'; actionLabel = t('devices.mcpPreview');
      } else if (name === 'self.reboot') {
        action = 'reboot'; actionLabel = t('devices.mcpReboot');
      } else if (name === 'self.upgrade_firmware' || name === 'self.assets.set_download_url') {
        action = 'firmware'; actionLabel = t('devices.mcpFirmwareUrl');
      }
      const disabled = tool.enabled === false ? 'disabled' : '';
      const schema = toolSchemaText(tool);
      const schemaHtml = schema
        ? `<details style="margin-top:4px"><summary>${esc(t('devices.mcpSchemaLabel'))}</summary><pre class="mono" style="white-space:pre-wrap;margin:4px 0 0;font-size:11px">${esc(schema)}</pre></details>`
        : '';
      return `
        <tr>
          <td class="mono">${esc(name)}</td>
          <td>
            <span class="badge ${tool.user_only ? 'badge-info' : 'badge-muted'}">${esc(tool.user_only ? t('devices.mcpUserOnly') : t('devices.mcpModelFacing'))}</span>
            <span class="badge ${riskClass}">${esc(riskLabel)}</span>
            ${tool.enabled === false ? `<span class="badge badge-warn">${esc(t('devices.mcpToolDisabled'))}</span>` : ''}
          </td>
          <td class="muted" style="max-width:340px;word-break:break-word">${esc(tool.description || '')}${schemaHtml}</td>
          <td><button type="button" class="btn btn-sm btn-secondary" data-mcp-action="${action}" data-mcp-tool="${esc(name)}" ${disabled}>${esc(actionLabel)}</button></td>
        </tr>`;
    }).join('');
    mcpToolsEl.innerHTML = `
      <table>
        <thead><tr>
          <th>${esc(t('devices.mcpColTool'))}</th>
          <th>${esc(t('devices.mcpColBadges'))}</th>
          <th>${esc(t('devices.mcpColDescription'))}</th>
          <th></th>
        </tr></thead>
        <tbody>${rows}</tbody>
      </table>${mcpAllowFirmware ? '' : `<p class="muted" style="margin:8px 0 0">${esc(t('devices.mcpFirmwareDisabledHint'))}</p>`}`;
    mcpToolsEl.querySelectorAll('button[data-mcp-action]').forEach((btn) => {
      btn.onclick = async () => {
        const name = btn.dataset.mcpTool;
        const action = btn.dataset.mcpAction;
        const tool = mcpToolsData.find((x) => x.name === name) || { name, risk: 'confirm' };
        resetMCPForm();
        showMCPStatus('');
        if (action === 'run') {
          await callMCP(name, {}, false);
        } else if (action === 'reboot') {
          if (!window.confirm(t('devices.mcpConfirmReboot', { id: deviceId }))) return;
          await callMCP(name, {}, true);
        } else if (action === 'snapshot') {
          renderSnapshotForm();
        } else if (action === 'preview') {
          renderPreviewForm();
        } else if (action === 'firmware') {
          renderFirmwareForm(tool);
        } else {
          renderGenericForm(tool);
        }
      };
    });
  };
  const loadMCP = async () => {
    try {
      const data = await apiFetch(mcpPrefix + '/tools');
      if (!mcpCurrent()) return;
      renderMCP(data);
    } catch (e) {
      if (!mcpCurrent()) return;
      if (mcpBadgesEl) mcpBadgesEl.innerHTML = '';
      if (mcpToolsEl) mcpToolsEl.innerHTML = `<p class="muted">${esc(t('devices.mcpUnavailable', { err: e.message || String(e) }))}</p>`;
    }
  };
  loadMCP();
}
