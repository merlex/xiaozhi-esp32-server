import { getToken, setToken, esc } from './api.js';
import { t, getLocale, setLocale, getAvailableLocales, syncDocumentMeta } from './i18n/index.js';
import { renderOverview } from './tab-overview.js';
import { renderConfig } from './tab-config.js';
import { renderSkills } from './tab-skills.js';
import { renderDevices } from './tab-devices.js';
import { renderOTA } from './tab-ota.js';
import { renderEvents } from './tab-events.js';
import { renderStats } from './tab-stats.js';

const TABS = {
  overview: { render: renderOverview, pollMs: 5000 },
  config: { render: renderConfig, pollMs: 0 },
  skills: { render: renderSkills, pollMs: 10000 },
  devices: { render: renderDevices, pollMs: 5000 },
  ota: { render: renderOTA, pollMs: 10000 },
  events: { render: renderEvents, pollMs: 8000 },
  stats: { render: renderStats, pollMs: 15000 },
};

const state = {
  activeTab: 'overview',
  dirty: false,
  pollTimer: null,
  tabCtx: {},
  renderToken: 0,
  modalSeq: 0,
  authFailed: false,
};

const mainEl = document.getElementById('app-main');
const noticeEl = document.getElementById('global-notice');
const badgeEl = document.getElementById('conn-badge');
const langSelect = document.getElementById('lang-select');
const tokenInput = document.getElementById('token-input');
const connectBtn = document.getElementById('connect-btn');
const logoutBtn = document.getElementById('logout-btn');
const modalRoot = document.getElementById('modal-root');
const modalCard = modalRoot.querySelector('.modal-card');
const modalTitle = document.getElementById('modal-title');
const modalBody = document.getElementById('modal-body');

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  '[tabindex]:not([tabindex="-1"])',
].join(', ');

function getFocusableElements(root) {
  if (!root) return [];
  return Array.from(root.querySelectorAll(FOCUSABLE_SELECTOR)).filter(
    (el) => !el.hidden && !el.closest('.hidden') && el.getAttribute('aria-hidden') !== 'true'
  );
}

function populateLangSelect() {
  if (!langSelect) return;
  const locales = getAvailableLocales();
  langSelect.innerHTML = locales
    .map((loc) => `<option value="${esc(loc.code)}">${esc(loc.name)}</option>`)
    .join('');
  langSelect.value = getLocale();
}

function updateBadgeText() {
  if (!getToken()) {
    badgeEl.className = 'badge badge-muted';
    badgeEl.textContent = t('app.badgeDisconnected');
  } else if (state.authFailed) {
    badgeEl.className = 'badge badge-err';
    badgeEl.textContent = t('app.badgeAuthError');
  } else {
    badgeEl.className = 'badge badge-ok';
    badgeEl.textContent = t('app.badgeConnected');
  }
}

function applyStaticTranslations() {
  syncDocumentMeta();
  document.querySelectorAll('[data-i18n]').forEach((el) => {
    el.textContent = t(el.dataset.i18n);
  });
  document.querySelectorAll('[data-i18n-html]').forEach((el) => {
    el.innerHTML = t(el.dataset.i18nHtml);
  });
  document.querySelectorAll('[data-i18n-placeholder]').forEach((el) => {
    el.setAttribute('placeholder', t(el.dataset.i18nPlaceholder));
  });
  document.querySelectorAll('[data-i18n-aria]').forEach((el) => {
    el.setAttribute('aria-label', t(el.dataset.i18nAria));
  });
  updateBadgeText();
}

export function showNotice(msg, kind = 'info') {
  if (!msg) {
    noticeEl.className = 'notice hidden';
    noticeEl.textContent = '';
    return;
  }
  noticeEl.className = `notice notice-${kind}`;
  noticeEl.textContent = msg;
}

export function setDirty(flag) {
  state.dirty = Boolean(flag);
}

export function isDirty() {
  return state.dirty;
}

export function openModal(title, html, onClose) {
  if (modalRoot.classList.contains('hidden')) {
    modalRoot._prevFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  }
  const modalId = ++state.modalSeq;
  modalTitle.textContent = title;
  modalBody.innerHTML = html;
  modalRoot.classList.remove('hidden');
  modalRoot._onClose = onClose || null;
  if (modalCard && !modalCard.hasAttribute('tabindex')) modalCard.setAttribute('tabindex', '-1');
  const focusTarget = getFocusableElements(modalBody)[0] || getFocusableElements(modalRoot)[0] || modalCard;
  if (focusTarget && typeof focusTarget.focus === 'function') focusTarget.focus();
  return modalId;
}

export function closeModal(expectedId) {
  if (typeof expectedId === 'number' && state.modalSeq !== expectedId) return;
  state.modalSeq++;
  const prevFocus = modalRoot._prevFocus;
  modalRoot._prevFocus = null;
  modalRoot.classList.add('hidden');
  modalBody.innerHTML = '';
  if (typeof modalRoot._onClose === 'function') {
    const fn = modalRoot._onClose;
    modalRoot._onClose = null;
    fn();
  }
  if (prevFocus && typeof prevFocus.focus === 'function' && document.contains(prevFocus) && !prevFocus.disabled) {
    prevFocus.focus();
  }
}

document.getElementById('modal-close').addEventListener('click', () => closeModal());
modalRoot.addEventListener('click', (e) => {
  if (e.target === modalRoot) closeModal();
});
document.addEventListener('keydown', (e) => {
  if (modalRoot.classList.contains('hidden')) return;
  if (e.key === 'Escape') {
    closeModal();
    return;
  }
  if (e.key === 'Tab') {
    const focusables = getFocusableElements(modalRoot);
    if (focusables.length === 0) {
      e.preventDefault();
      if (modalCard) modalCard.focus();
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement;
    if (!modalRoot.contains(active)) {
      e.preventDefault();
      (e.shiftKey ? last : first).focus();
    } else if (e.shiftKey && (active === first || active === modalCard)) {
      e.preventDefault();
      last.focus();
    } else if (!e.shiftKey && active === last) {
      e.preventDefault();
      first.focus();
    }
  }
});

export function navigate(tab, params = {}) {
  if (!TABS[tab]) tab = 'overview';
  if (state.activeTab !== tab && state.dirty) {
    if (!confirm(t('app.unsavedConfirm'))) return;
    state.dirty = false;
  }
  state.activeTab = tab;
  state.tabCtx = params || {};
  location.hash = '#' + tab;
  syncTabButtons();
  stopPoll();
  renderCurrentTab(false);
  startPoll();
}

function syncTabButtons() {
  document.querySelectorAll('.tab-btn').forEach((btn) => {
    const active = btn.dataset.tab === state.activeTab;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-selected', active ? 'true' : 'false');
  });
}

function stopPoll() {
  if (state.pollTimer) {
    clearInterval(state.pollTimer);
    state.pollTimer = null;
  }
}

function startPoll() {
  stopPoll();
  const cfg = TABS[state.activeTab];
  if (!cfg || !cfg.pollMs || !getToken()) return;
  state.pollTimer = setInterval(() => {
    if (document.hidden || state.dirty || !modalRoot.classList.contains('hidden')) return;
    renderCurrentTab(true);
  }, cfg.pollMs);
}

export async function renderCurrentTab(isBackground = false) {
  const token = ++state.renderToken;
  if (!getToken()) {
    state.authFailed = false;
    updateBadgeText();
    tokenInput.classList.remove('hidden');
    connectBtn.classList.remove('hidden');
    logoutBtn.classList.add('hidden');
    mainEl.innerHTML = `<div class="empty-state"><p>${t('app.enterTokenPrompt')}</p></div>`;
    return;
  }
  state.authFailed = false;
  updateBadgeText();
  tokenInput.classList.add('hidden');
  connectBtn.classList.add('hidden');
  logoutBtn.classList.remove('hidden');

  const tab = TABS[state.activeTab];
  const ctx = {
    container: mainEl,
    isBackground,
    params: state.tabCtx,
    isStale: () => token !== state.renderToken || !getToken(),
    navigate,
    showNotice,
    setDirty,
    isDirty,
    openModal,
    closeModal,
    isModalOpen: (id) => !modalRoot.classList.contains('hidden') && (typeof id !== 'number' || state.modalSeq === id),
    refresh: () => renderCurrentTab(false),
    onAuthError: () => {
      stopPoll();
      state.authFailed = true;
      updateBadgeText();
      tokenInput.classList.remove('hidden');
      connectBtn.classList.remove('hidden');
      logoutBtn.classList.remove('hidden');
      showNotice(t('app.authRejected'), 'err');
    },
  };
  try {
    await tab.render(ctx);
  } catch (err) {
    if (ctx.isStale()) return;
    if (err && err.status === 401) {
      ctx.onAuthError();
      return;
    }
    if (!isBackground) {
      mainEl.innerHTML = `<div class="notice notice-err">${esc(t('app.loadError', { err: err?.message || err }))}</div>`;
    }
  }
}

document.querySelectorAll('.tab-btn').forEach((btn) => {
  btn.addEventListener('click', () => navigate(btn.dataset.tab));
});

if (langSelect) {
  langSelect.addEventListener('change', () => {
    setLocale(langSelect.value);
    applyStaticTranslations();
    if (state.dirty || !modalRoot.classList.contains('hidden')) {
      showNotice(t('app.langChangedDeferred'), 'info');
      return;
    }
    renderCurrentTab(false);
  });
}

document.getElementById('login-form').addEventListener('submit', (e) => {
  e.preventDefault();
  const val = tokenInput.value.trim();
  if (!val) {
    showNotice(t('app.enterTokenNotice'), 'warn');
    return;
  }
  setToken(val);
  tokenInput.value = '';
  showNotice('');
  renderCurrentTab(false);
  startPoll();
});

logoutBtn.addEventListener('click', () => {
  state.renderToken++;
  setToken('');
  state.dirty = false;
  state.authFailed = false;
  stopPoll();
  closeModal();
  showNotice(t('app.loggedOut'), 'info');
  renderCurrentTab(false);
});

document.addEventListener('visibilitychange', () => {
  if (!document.hidden && getToken() && !state.dirty && modalRoot.classList.contains('hidden')) {
    renderCurrentTab(true);
  }
});

populateLangSelect();
applyStaticTranslations();

const initialHash = (location.hash || '').replace(/^#/, '');
if (TABS[initialHash]) state.activeTab = initialHash;
syncTabButtons();
renderCurrentTab(false);
startPoll();
