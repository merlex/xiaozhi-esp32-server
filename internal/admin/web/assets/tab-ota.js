import { apiFetch, esc, fmtBytes, fmtTime } from './api.js';
import { t } from './i18n/index.js';

function hasPendingOTAInput(container) {
  if (!container) return false;
  const active = document.activeElement;
  if (active && container.contains(active) && (active.tagName === 'INPUT' || active.tagName === 'TEXTAREA' || active.tagName === 'SELECT')) {
    return true;
  }
  const forms = container.querySelectorAll('#ota-bind-form, #ota-v2-form, #ota-fw-form, #ota-asset-form');
  for (const form of forms) {
    for (const el of form.querySelectorAll('input, textarea, select')) {
      if (el.type === 'file') {
        if (el.files && el.files.length > 0) return true;
      } else if (typeof el.value === 'string' && el.value.trim() !== '') {
        return true;
      }
    }
  }
  return false;
}

export async function renderOTA(ctx) {
  if (ctx.isBackground && hasPendingOTAInput(ctx.container)) return;
  const [act, keys, fwList, assetList] = await Promise.all([
    apiFetch('/admin/api/ota/activations'),
    apiFetch('/admin/api/ota/v2-keys'),
    apiFetch('/admin/api/ota/firmware'),
    apiFetch('/admin/api/ota/assets'),
  ]);
  if (ctx.isStale()) return;
  if (ctx.isBackground && hasPendingOTAInput(ctx.container)) return;

  const pending = Array.isArray(act.pending) ? act.pending : [];
  const activated = Array.isArray(act.activated) ? act.activated : [];
  const v2Keys = Array.isArray(keys) ? keys : [];
  const firmwares = Array.isArray(fwList) ? fwList : [];
  const assets = Array.isArray(assetList) ? assetList : [];

  ctx.container.innerHTML = `
    <div class="toolbar">
      <div class="toolbar-group">
        <span class="badge ${act.enabled ? 'badge-ok' : 'badge-muted'}">${esc(t('ota.activationBadge'))}: ${esc(act.enabled ? (act.mode || 'code') : t('common.off'))}</span>
        <span class="badge ${act.enforce_transport ? 'badge-info' : 'badge-muted'}">${esc(t('ota.enforceBadge'))}: ${esc(act.enforce_transport ? t('common.on') : t('common.off'))}</span>
        <span class="badge ${act.has_master_key ? 'badge-ok' : 'badge-muted'}">${esc(t('ota.masterKeyBadge'))}: ${esc(act.has_master_key ? t('common.yes') : t('common.no'))}</span>
      </div>
      <div class="toolbar-group">
        <button id="ota-refresh" class="btn">${esc(t('common.refresh'))}</button>
      </div>
    </div>

    <div id="ota-notice" class="notice hidden" role="status" aria-live="polite" style="margin-bottom:12px"></div>

    <section class="card" style="margin-bottom:14px">
      <div class="card-header">
        <h2>${esc(t('ota.bindTitle'))}</h2>
      </div>
      <form id="ota-bind-form" style="display:flex;gap:8px;flex-wrap:wrap;align-items:center">
        <input id="ota-bind-code" type="text" maxlength="6" placeholder="${esc(t('ota.bindCodePlaceholder'))}" style="width:180px">
        <button type="submit" class="btn btn-primary">${esc(t('ota.bindBtn'))}</button>
      </form>
    </section>

    <div class="two-col" style="margin-bottom:14px">
      <section class="card">
        <div class="card-header"><h2>${esc(t('ota.pendingTitle', { count: pending.length }))}</h2></div>
        ${pending.length === 0 ? `<p class="muted">${esc(t('ota.pendingEmpty'))}</p>` : `
          <div class="table-wrap">
            <table>
              <thead><tr>
                <th>${esc(t('devices.colId'))}</th>
                <th>${esc(t('ota.colCode'))}</th>
                <th>${esc(t('ota.colVersion'))}</th>
                <th>${esc(t('ota.colSerial'))}</th>
                <th>${esc(t('ota.colExpires'))}</th>
                <th></th>
              </tr></thead>
              <tbody>
                ${pending.map((p) => `
                  <tr>
                    <td class="mono">${esc(p.device_id)}</td>
                    <td class="mono">${esc(p.code || '—')}</td>
                    <td>v${esc(p.activation_version || 1)}${p.v2_verified ? ' <span class="badge badge-ok">HMAC</span>' : ''}${p.language ? ` <span class="muted">${esc(p.language)}</span>` : ''}</td>
                    <td class="mono muted">${esc(p.serial_number || '—')}</td>
                    <td>${esc(fmtTime(p.expires_at))}</td>
                    <td><button type="button" class="btn btn-sm btn-primary" data-bind-dev="${esc(p.device_id)}">${esc(t('ota.approveBtn'))}</button></td>
                  </tr>
                `).join('')}
              </tbody>
            </table>
          </div>
        `}
      </section>

      <section class="card">
        <div class="card-header"><h2>${esc(t('ota.activatedTitle', { count: activated.length }))}</h2></div>
        ${activated.length === 0 ? `<p class="muted">${esc(t('ota.activatedEmpty'))}</p>` : `
          <div class="table-wrap">
            <table>
              <thead><tr>
                <th>${esc(t('devices.colId'))}</th>
                <th>${esc(t('ota.colMethod'))}</th>
                <th>${esc(t('ota.colSerial'))}</th>
                <th>${esc(t('ota.colActivatedAt'))}</th>
                <th></th>
              </tr></thead>
              <tbody>
                ${activated.map((a) => `
                  <tr>
                    <td class="mono">${esc(a.device_id)}</td>
                    <td><span class="badge badge-ok">${esc(a.method || 'code')}</span>${a.activation_version ? ` <span class="muted">v${esc(a.activation_version)}</span>` : ''}${a.v2_verified ? ' <span class="badge badge-info">HMAC</span>' : ''}</td>
                    <td class="mono muted">${esc(a.serial_number || '—')}</td>
                    <td>${esc(fmtTime(a.activated_at))}</td>
                    <td><button type="button" class="btn btn-sm" data-revoke-dev="${esc(a.device_id)}">${esc(t('ota.revokeBtn'))}</button></td>
                  </tr>
                `).join('')}
              </tbody>
            </table>
          </div>
        `}
      </section>
    </div>

    <section class="card" style="margin-bottom:14px">
      <div class="card-header"><h2>${esc(t('ota.v2KeysTitle'))}</h2></div>
      <form id="ota-v2-form" style="display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-bottom:10px">
        <input id="ota-v2-serial" type="text" placeholder="${esc(t('ota.serialPlaceholder'))}" style="width:200px">
        <input id="ota-v2-hex" type="password" placeholder="${esc(t('ota.keyHexPlaceholder'))}" style="width:320px" autocomplete="off">
        <button type="submit" class="btn btn-primary">${esc(t('common.save'))}</button>
      </form>
      <p class="muted" style="margin:0 0 8px">${esc(t('ota.v2KeysNote'))}</p>
      ${v2Keys.length === 0 ? `<p class="muted">${esc(t('ota.v2KeysEmpty'))}</p>` : `
        <div class="table-wrap">
          <table>
            <thead><tr><th>${esc(t('ota.colSerial'))}</th><th>${esc(t('ota.colUpdated'))}</th><th></th></tr></thead>
            <tbody>
              ${v2Keys.map((k) => `
                <tr>
                  <td class="mono">${esc(k.serial_number)}</td>
                  <td>${esc(fmtTime(k.updated_at))}</td>
                  <td><button type="button" class="btn btn-sm" data-del-v2="${esc(k.serial_number)}">${esc(t('common.delete'))}</button></td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      `}
    </section>

    <section class="card" style="margin-bottom:14px">
      <div class="card-header"><h2>${esc(t('ota.firmwareTitle'))}</h2></div>
      <form id="ota-fw-form" style="display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-bottom:10px">
        <input id="ota-fw-file" type="file" accept=".bin,application/octet-stream" required>
        <input id="ota-fw-board" type="text" placeholder="${esc(t('ota.boardPlaceholder'))}" style="width:180px" required>
        <input id="ota-fw-chip" type="text" placeholder="${esc(t('ota.chipPlaceholder'))}" style="width:130px">
        <input id="ota-fw-version" type="text" placeholder="${esc(t('ota.versionLabelPlaceholder'))}" style="width:260px">
        <input id="ota-fw-notes" type="text" placeholder="${esc(t('ota.notesPlaceholder'))}" style="width:200px">
        <button type="submit" class="btn btn-primary">${esc(t('ota.uploadBtn'))}</button>
      </form>
      ${firmwares.length === 0 ? `<p class="muted">${esc(t('ota.firmwareEmpty'))}</p>` : `
        <div class="table-wrap">
          <table>
            <thead><tr>
              <th>${esc(t('ota.colStatus'))}</th>
              <th>${esc(t('ota.colBoard'))}</th>
              <th>${esc(t('ota.colChip'))}</th>
              <th>${esc(t('ota.colVersion'))}</th>
              <th class="num">${esc(t('ota.colSize'))}</th>
              <th>IDF / ELF / SHA-256</th>
              <th>${esc(t('ota.colCreated'))}</th>
              <th></th>
            </tr></thead>
            <tbody>
              ${firmwares.map((f) => `
                <tr>
                  <td><span class="badge ${f.status === 'active' ? 'badge-ok' : 'badge-muted'}">${esc(f.status)}</span></td>
                  <td class="mono">${esc(f.board_model)}</td>
                  <td class="mono muted">${esc(f.chip_model || '—')}</td>
                  <td class="mono">${esc(f.version)}${f.project_name ? `<div class="muted" style="font-weight:400;font-size:12px">${esc(f.project_name)}</div>` : ''}${f.notes ? `<div class="muted" style="font-weight:400;font-size:12px">${esc(f.notes)}</div>` : ''}</td>
                  <td class="num">${esc(fmtBytes(f.size))}</td>
                  <td class="mono muted" title="${esc(f.elf_sha256 || '')}"><div>${esc(f.idf_version || '—')} / ${esc((f.elf_sha256 || '').slice(0, 16) || '—')}</div><div title="${esc(f.sha256 || '')}">sha256: ${esc((f.sha256 || '').slice(0, 16) || '—')}</div></td>
                  <td>${esc(fmtTime(f.created_at))}</td>
                  <td style="white-space:nowrap">
                    <button type="button" class="btn btn-sm btn-secondary" data-fw-toggle="${esc(f.id)}" data-fw-next="${f.status === 'active' ? 'draft' : 'active'}">${esc(f.status === 'active' ? t('ota.demoteBtn') : t('ota.activateBtn'))}</button>
                    <button type="button" class="btn btn-sm" data-fw-del="${esc(f.id)}" data-fw-status="${esc(f.status)}">${esc(t('common.delete'))}</button>
                  </td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      `}
    </section>

    <section class="card">
      <div class="card-header"><h2>${esc(t('ota.assetsTitle'))}</h2></div>
      <form id="ota-asset-form" style="display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin-bottom:10px">
        <input id="ota-asset-file" type="file" accept=".bin,application/octet-stream" required>
        <input id="ota-asset-name" type="text" placeholder="${esc(t('ota.assetNamePlaceholder'))}" style="width:180px">
        <input id="ota-asset-board" type="text" placeholder="${esc(t('ota.boardPlaceholder'))}" style="width:160px">
        <input id="ota-asset-notes" type="text" placeholder="${esc(t('ota.notesPlaceholder'))}" style="width:180px">
        <button type="submit" class="btn btn-primary">${esc(t('ota.uploadBtn'))}</button>
      </form>
      ${assets.length === 0 ? `<p class="muted">${esc(t('ota.assetsEmpty'))}</p>` : `
        <div class="table-wrap">
          <table>
            <thead><tr>
              <th>${esc(t('ota.colName'))}</th>
              <th>${esc(t('ota.colFormat'))}</th>
              <th>${esc(t('ota.colBoard'))}</th>
              <th class="num">${esc(t('ota.colSize'))}</th>
              <th>${esc(t('ota.colChecksum'))}</th>
              <th>${esc(t('ota.colCreated'))}</th>
              <th></th>
            </tr></thead>
            <tbody>
              ${assets.map((a) => `
                <tr>
                  <td class="mono">${esc(a.name)}${a.notes ? `<div class="muted" style="font-weight:400;font-size:12px">${esc(a.notes)}</div>` : ''}${a.sha256 ? `<div class="muted" style="font-weight:400;font-size:11px" title="${esc(a.sha256)}">sha256: ${esc(a.sha256.slice(0, 16))}</div>` : ''}</td>
                  <td><span class="badge badge-info">${esc(a.format)}</span>${a.warning ? `<div class="muted" style="font-size:12px">${esc(a.warning)}</div>` : ''}</td>
                  <td class="mono muted">${esc(a.board_model || '—')}</td>
                  <td class="num">${esc(fmtBytes(a.size))}</td>
                  <td>${a.checksum_ok ? `<span class="badge badge-ok">${esc(t('common.yes'))}</span>` : `<span class="badge badge-warn">${esc(t('common.no'))}</span>`}</td>
                  <td>${esc(fmtTime(a.created_at))}</td>
                  <td><button type="button" class="btn btn-sm" data-asset-del="${esc(a.id)}">${esc(t('common.delete'))}</button></td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      `}
    </section>
  `;

  const noticeEl = ctx.container.querySelector('#ota-notice');
  const setNotice = (msg, kind = 'info') => {
    if (!noticeEl || ctx.isStale()) return;
    if (!msg) {
      noticeEl.className = 'notice hidden';
      noticeEl.textContent = '';
      return;
    }
    noticeEl.className = `notice notice-${kind}`;
    noticeEl.textContent = msg;
  };
  const runAction = async (fn, okMsg) => {
    try {
      await fn();
      if (ctx.isStale()) return;
      ctx.showNotice(okMsg, 'ok');
      ctx.refresh();
    } catch (e) {
      setNotice(e.message || String(e), 'err');
    }
  };

  ctx.container.querySelector('#ota-refresh')?.addEventListener('click', () => ctx.refresh());

  ctx.container.querySelector('#ota-bind-form')?.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const code = ctx.container.querySelector('#ota-bind-code').value.trim();
    if (!code) return;
    await runAction(
      () => apiFetch('/admin/api/ota/activations/bind', {
        method: 'POST',
        body: { code },
      }),
      t('ota.bindOk')
    );
  });

  ctx.container.querySelectorAll('[data-bind-dev]').forEach((b) =>
    b.addEventListener('click', () =>
      runAction(
        () => apiFetch('/admin/api/ota/activations/bind', {
          method: 'POST',
          body: { device_id: b.dataset.bindDev },
        }),
        t('ota.bindOk')
      )
    )
  );

  ctx.container.querySelectorAll('[data-revoke-dev]').forEach((b) =>
    b.addEventListener('click', () => {
      if (!window.confirm(t('ota.revokeConfirm', { id: b.dataset.revokeDev }))) return;
      runAction(
        () => apiFetch('/admin/api/ota/activations/' + encodeURIComponent(b.dataset.revokeDev) + '?disconnect=1', {
          method: 'DELETE',
        }),
        t('ota.revokeOk')
      );
    })
  );

  ctx.container.querySelector('#ota-v2-form')?.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const serial_number = ctx.container.querySelector('#ota-v2-serial').value.trim();
    const key_hex = ctx.container.querySelector('#ota-v2-hex').value.trim();
    if (!serial_number || !key_hex) return;
    await runAction(
      () => apiFetch('/admin/api/ota/v2-keys', {
        method: 'POST',
        body: { serial_number, key_hex },
      }),
      t('ota.v2SaveOk')
    );
  });

  ctx.container.querySelectorAll('[data-del-v2]').forEach((b) =>
    b.addEventListener('click', () => {
      if (!window.confirm(t('ota.v2DelConfirm', { serial: b.dataset.delV2 }))) return;
      runAction(
        () => apiFetch('/admin/api/ota/v2-keys/' + encodeURIComponent(b.dataset.delV2), { method: 'DELETE' }),
        t('ota.v2DelOk')
      );
    })
  );

  ctx.container.querySelector('#ota-fw-form')?.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const fileInput = ctx.container.querySelector('#ota-fw-file');
    if (!fileInput.files || !fileInput.files[0]) return;
    const fd = new FormData();
    fd.append('file', fileInput.files[0]);
    fd.append('board_model', ctx.container.querySelector('#ota-fw-board').value.trim());
    const chip = ctx.container.querySelector('#ota-fw-chip').value.trim();
    if (chip) fd.append('chip_model', chip);
    const version = ctx.container.querySelector('#ota-fw-version').value.trim();
    if (version) fd.append('version', version);
    const notes = ctx.container.querySelector('#ota-fw-notes').value.trim();
    if (notes) fd.append('notes', notes);
    await runAction(
      () => apiFetch('/admin/api/ota/firmware', { method: 'POST', body: fd }),
      t('ota.fwUploadOk')
    );
  });

  ctx.container.querySelectorAll('[data-fw-toggle]').forEach((b) =>
    b.addEventListener('click', () =>
      runAction(
        () => apiFetch('/admin/api/ota/firmware/' + encodeURIComponent(b.dataset.fwToggle), {
          method: 'PATCH',
          body: { status: b.dataset.fwNext },
        }),
        t('ota.fwStatusOk')
      )
    )
  );

  ctx.container.querySelectorAll('[data-fw-del]').forEach((b) =>
    b.addEventListener('click', async () => {
      const id = b.dataset.fwDel;
      if (!window.confirm(t('ota.fwDelConfirm'))) return;
      const path = '/admin/api/ota/firmware/' + encodeURIComponent(id);
      try {
        await apiFetch(path, { method: 'DELETE' });
        if (ctx.isStale()) return;
        ctx.showNotice(t('ota.fwDelOk'), 'ok');
        ctx.refresh();
      } catch (e) {
        if (ctx.isStale()) return;
        if (e && e.status === 409) {
          if (!window.confirm(t('ota.fwDelForceConfirm'))) return;
          await runAction(
            () => apiFetch(path + '?force=1', { method: 'DELETE' }),
            t('ota.fwDelOk')
          );
          return;
        }
        setNotice(e.message || String(e), 'err');
      }
    })
  );

  ctx.container.querySelector('#ota-asset-form')?.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const fileInput = ctx.container.querySelector('#ota-asset-file');
    if (!fileInput.files || !fileInput.files[0]) return;
    const fd = new FormData();
    fd.append('file', fileInput.files[0]);
    const name = ctx.container.querySelector('#ota-asset-name').value.trim();
    if (name) fd.append('name', name);
    const board = ctx.container.querySelector('#ota-asset-board').value.trim();
    if (board) fd.append('board_model', board);
    const notes = ctx.container.querySelector('#ota-asset-notes').value.trim();
    if (notes) fd.append('notes', notes);
    await runAction(
      () => apiFetch('/admin/api/ota/assets', { method: 'POST', body: fd }),
      t('ota.assetUploadOk')
    );
  });

  ctx.container.querySelectorAll('[data-asset-del]').forEach((b) =>
    b.addEventListener('click', () => {
      if (!window.confirm(t('ota.assetDelConfirm'))) return;
      runAction(
        () => apiFetch('/admin/api/ota/assets/' + encodeURIComponent(b.dataset.assetDel), { method: 'DELETE' }),
        t('ota.assetDelOk')
      );
    })
  );
}
