// Reversible Neko Room UX helper:
// 1) Zero-password Owner auto-login via POST /manage/api/rooms/<name>/owner-login
//    when the browser already holds a valid Manager Owner session cookie.
//    External guests receive 401 and see the normal Neko login modal untouched.
// 2) Logout loop guard so clicking Logout never immediately re-authenticates.
// 3) Lightweight ResizeObserver syncing the docked header action bar width to CSS.
(() => {
  'use strict';

  const match = /^\/room\/([^/?#]+)(?:\/|$)/.exec(location.pathname);
  if (!match) return;

  let roomName = match[1];
  try {
    roomName = decodeURIComponent(roomName);
  } catch {
    // Keep raw segment if percent-decoding fails.
  }
  if (!roomName) return;

  const encodedRoom = encodeURIComponent(roomName);
  const roomBase = '/room/' + encodedRoom;
  const ownerLoginURL = '/manage/api/rooms/' + encodedRoom + '/owner-login';
  const logoutFlagKey = 'neko_owner_logged_out:' + roomName;
  const reloadGuardKey = 'neko_owner_autologin_ts:' + roomName;
  const reloadGuardMs = 8000;

  const getSessionFlag = key => {
    try { return sessionStorage.getItem(key); } catch { return null; }
  };
  const setSessionFlag = (key, val) => {
    try { sessionStorage.setItem(key, val); } catch {}
  };
  const removeSessionFlag = key => {
    try { sessionStorage.removeItem(key); } catch {}
  };
  const getLocal = key => {
    try { return localStorage.getItem(key); } catch { return null; }
  };
  const setLocal = (key, val) => {
    try { localStorage.setItem(key, val); } catch {}
  };

  // Track explicit Logout clicks so the tab stays logged out until manual login or new tab.
  document.addEventListener('click', ev => {
    const target = ev.target;
    if (!target || typeof target.closest !== 'function') return;
    const btn = target.closest('button');
    if (!btn) return;
    if (btn.getAttribute('data-testid') === 'logout') {
      setSessionFlag(logoutFlagKey, '1');
      return;
    }
    const connectForm = btn.closest('[data-testid="connect"] form');
    if (
      connectForm &&
      btn.type === 'button' &&
      !connectForm.querySelector('input[type="password"], input[type="text"]')
    ) {
      setSessionFlag(logoutFlagKey, '1');
    }
  }, true);

  // Clear logout suppression when the user manually submits the Neko login/reconnect form.
  document.addEventListener('submit', ev => {
    const target = ev.target;
    if (target && typeof target.matches === 'function' && target.matches('[data-testid="connect"] form')) {
      removeSessionFlag(logoutFlagKey);
    }
  }, true);

  // Measure the docked header action bar width so the 44px bottom bar reserves exact right padding.
  const syncDockWidth = () => {
    const ul = document.querySelector('#neko [data-testid="header"] > div > ul');
    if (!ul) return;
    const rect = ul.getBoundingClientRect();
    if (rect.width > 0) {
      document.documentElement.style.setProperty('--neko-ux-dock-w', Math.ceil(rect.width + 16) + 'px');
    }
  };

  const startLayoutObserver = () => {
    syncDockWidth();
    let observedEl = null;
    const ro = typeof ResizeObserver === 'function' ? new ResizeObserver(syncDockWidth) : null;
    const attach = () => {
      const ul = document.querySelector('#neko [data-testid="header"] > div > ul');
      if (ul && ul !== observedEl) {
        if (ro && observedEl) ro.unobserve(observedEl);
        observedEl = ul;
        if (ro) ro.observe(ul);
        syncDockWidth();
      }
    };
    const root = document.getElementById('root') || document.body;
    if (root && typeof MutationObserver === 'function') {
      const mo = new MutationObserver(attach);
      mo.observe(root, { childList: true, subtree: true });
    }
    window.addEventListener('resize', syncDockWidth, { passive: true });
    attach();
  };

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', startLayoutObserver, { once: true });
  } else {
    startLayoutObserver();
  }

  // Respect explicit invite/token links untouched.
  const params = new URLSearchParams(location.search);
  if (params.has('pwd') || params.has('token')) {
    removeSessionFlag(logoutFlagKey);
    return;
  }

  // Respect explicit logout in this tab.
  if (getSessionFlag(logoutFlagKey) === '1') {
    return;
  }

  // One-shot guard against reload loops if the room rejects an issued token.
  const lastAttempt = Number(getSessionFlag(reloadGuardKey) || '0');
  if (lastAttempt > 0 && Date.now() - lastAttempt < reloadGuardMs) {
    return;
  }

  const tryOwnerAutoLogin = async () => {
    const existingToken = getLocal('neko_session');
    if (existingToken) {
      try {
        const whoami = await fetch(roomBase + '/api/whoami', {
          method: 'GET',
          credentials: 'include',
          headers: { Authorization: 'Bearer ' + existingToken },
        });
        if (whoami.ok) {
          removeSessionFlag(reloadGuardKey);
          return;
        }
        if (whoami.status !== 401 && whoami.status !== 403) {
          return;
        }
      } catch {
        return;
      }
    }

    if (getSessionFlag(logoutFlagKey) === '1') {
      return;
    }

    try {
      const res = await fetch(ownerLoginURL, {
        method: 'POST',
        credentials: 'include',
        headers: { Accept: 'application/json' },
      });
      if (!res.ok) {
        // 401/403 for unauthenticated guests (or stopped room): fall back to normal Neko login UI.
        return;
      }
      const data = await res.json().catch(() => null);
      if (!data || typeof data.token !== 'string' || !data.token) {
        return;
      }
      if (getSessionFlag(logoutFlagKey) === '1') {
        return;
      }
      setLocal('neko_session', data.token);
      setSessionFlag(reloadGuardKey, String(Date.now()));
      location.reload();
    } catch {
      // Network/transient error: leave native Neko login untouched.
    }
  };

  void tryOwnerAutoLogin();
})();
