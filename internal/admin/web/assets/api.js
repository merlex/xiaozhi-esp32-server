import { t, getIntlLocale } from './i18n/index.js';

const TOKEN_KEY = 'xiaozhi_admin_token';

export function getToken() {
  return sessionStorage.getItem(TOKEN_KEY) || '';
}

export function setToken(tok) {
  const val = (tok || '').trim();
  if (val) sessionStorage.setItem(TOKEN_KEY, val);
  else sessionStorage.removeItem(TOKEN_KEY);
}

export function esc(v) {
  return String(v ?? '').replace(/[&<>"']/g, (c) => ({
    '&': '&amp;',
    '<': '&lt;',
    '>': '&gt;',
    '"': '&quot;',
    "'": '&#39;',
  }[c]));
}

export function fmtTime(v) {
  if (!v) return t('common.notProvided');
  const d = typeof v === 'number' ? new Date(v) : new Date(String(v));
  if (Number.isNaN(d.getTime())) return '—';
  return d.toLocaleString(getIntlLocale(), { hour12: false });
}

export function fmtDurationSec(sec) {
  const s = Math.max(0, Math.floor(Number(sec) || 0));
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const rs = s % 60;
  const ud = t('common.unit.d');
  const uh = t('common.unit.h');
  const um = t('common.unit.m');
  const us = t('common.unit.s');
  if (d > 0) return `${d}${ud} ${h}${uh} ${m}${um}`;
  if (h > 0) return `${h}${uh} ${m}${um} ${rs}${us}`;
  if (m > 0) return `${m}${um} ${rs}${us}`;
  return `${rs}${us}`;
}

export function fmtBytes(bytes) {
  const b = Number(bytes) || 0;
  if (b >= 1024 * 1024) return `${(b / (1024 * 1024)).toFixed(1)} ${t('common.unit.mib')}`;
  if (b >= 1024) return `${(b / 1024).toFixed(1)} ${t('common.unit.kib')}`;
  return `${b} ${t('common.unit.b')}`;
}

export class APIError extends Error {
  constructor(status, message, data) {
    super(message);
    this.status = status;
    this.data = data || {};
  }
}

export async function apiFetch(path, options = {}) {
  const { method = 'GET', body = null, signal } = options;
  const headers = { Authorization: 'Bearer ' + getToken() };
  let payload;
  if (typeof FormData !== 'undefined' && body instanceof FormData) {
    payload = body;
  } else if (body !== null && body !== undefined) {
    headers['Content-Type'] = 'application/json';
    payload = JSON.stringify(body);
  }
  const res = await fetch(path, { method, headers, body: payload, signal });
  let data = null;
  const ct = res.headers.get('Content-Type') || '';
  if (ct.includes('application/json')) {
    try { data = await res.json(); } catch (_) { data = null; }
  } else {
    const txt = await res.text();
    data = txt ? { error: txt } : null;
  }
  if (!res.ok) {
    let msg = (data && data.error) || `HTTP ${res.status}`;
    if (res.status === 401) msg = t('http.401');
    if (res.status === 409 && !data?.error) msg = t('http.409');
    if (res.status === 413) msg = t('http.413');
    if (res.status === 429) msg = t('http.429');
    throw new APIError(res.status, msg, data);
  }
  return data;
}
