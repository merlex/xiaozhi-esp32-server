import { ru } from './ru.js';
import { en } from './en.js';

const STORAGE_KEY = 'xiaozhi_admin_lang';
const DEFAULT_LOCALE = 'ru';

// To add a new language: create ./<code>.js exporting { code, name, intlLocale, messages }
// and call registerLocale(locale) below.
const LOCALES = new Map();
const listeners = new Set();

export function registerLocale(locale) {
  if (!locale || !locale.code || !locale.messages) {
    throw new Error('Invalid locale definition');
  }
  LOCALES.set(locale.code, locale);
}

registerLocale(ru);
registerLocale(en);

function readStoredLocale() {
  try {
    const saved = localStorage.getItem(STORAGE_KEY);
    if (saved && LOCALES.has(saved)) return saved;
  } catch (_) {
    // ignore storage errors
  }
  return LOCALES.has(DEFAULT_LOCALE) ? DEFAULT_LOCALE : LOCALES.keys().next().value;
}

let currentCode = readStoredLocale();

export function getLocale() {
  return currentCode;
}

export function getIntlLocale() {
  return LOCALES.get(currentCode)?.intlLocale || currentCode;
}

export function getAvailableLocales() {
  return Array.from(LOCALES.values()).map((loc) => ({
    code: loc.code,
    name: loc.name || loc.code,
  }));
}

export function setLocale(code) {
  if (!LOCALES.has(code)) return false;
  const changed = code !== currentCode;
  currentCode = code;
  try {
    localStorage.setItem(STORAGE_KEY, code);
  } catch (_) {
    // ignore storage errors
  }
  syncDocumentMeta();
  if (changed) {
    listeners.forEach((fn) => {
      try { fn(code); } catch (_) { /* ignore listener errors */ }
    });
  }
  return true;
}

export function onLocaleChange(fn) {
  if (typeof fn !== 'function') return () => {};
  listeners.add(fn);
  return () => listeners.delete(fn);
}

export function t(key, vars = {}) {
  const cur = LOCALES.get(currentCode)?.messages;
  const enMsg = LOCALES.get('en')?.messages;
  const ruMsg = LOCALES.get('ru')?.messages;
  let tpl = cur?.[key];
  if (tpl === undefined) tpl = enMsg?.[key];
  if (tpl === undefined) tpl = ruMsg?.[key];
  if (tpl === undefined) return key;
  return String(tpl).replace(/\{(\w+)\}/g, (_, k) =>
    Object.prototype.hasOwnProperty.call(vars, k) ? String(vars[k] ?? '') : `{${k}}`
  );
}

export function syncDocumentMeta() {
  if (typeof document === 'undefined') return;
  document.documentElement.lang = currentCode;
  document.title = t('app.title');
}
