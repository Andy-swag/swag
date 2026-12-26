/* Swag — Inline follow-up --suggest ([Tab] viewport-gated) & iOS PWA suspend helper */
(() => {
  "use strict";

  const BG_SUSPEND_MS = 5000;
  let rafId = 0;
  let activeSuggestEl = null;

  function isVisibleInViewport(el, container) {
    if (!el || !el.isConnected) return false;
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    const c = container ? container.getBoundingClientRect() : { top: 0, bottom: window.innerHeight };
    return r.bottom > Math.max(0, c.top) + 4 && r.top < Math.min(window.innerHeight, c.bottom) - 4;
  }

  function syncVisibleSuggest() {
    rafId = 0;
    const host = document.getElementById("swag-chat");
    if (!host) {
      activeSuggestEl = null;
      return;
    }
    const items = Array.from(host.querySelectorAll(".reply-suggest[data-suggest]"));
    let picked = null;
    for (let i = items.length - 1; i >= 0; i--) {
      if (isVisibleInViewport(items[i], host)) {
        picked = items[i];
        break;
      }
    }
    activeSuggestEl = picked;
    for (const el of items) {
      el.classList.toggle("is-tab-ready", el === picked);
    }
  }

  function scheduleSync() {
    if (!rafId) rafId = requestAnimationFrame(syncVisibleSuggest);
  }

  function acceptSuggest(el) {
    if (!el) return false;
    const text = (el.dataset.suggest || "").trim();
    const entryId = (el.dataset.entry || "").trim();
    const inp = document.getElementById("swag-input");
    if (!text || !inp) return false;

    // Auto-quote non-tail messages so reply-chain causality stays intact.
    const host = document.getElementById("swag-chat");
    const allMsgs = host ? host.querySelectorAll(".msg[data-id]") : [];
    const lastMsg = allMsgs.length ? allMsgs[allMsgs.length - 1] : null;
    if (entryId && lastMsg && lastMsg.dataset.id !== entryId) {
      const msgEl = host.querySelector(`.msg[data-id="${CSS.escape(entryId)}"]`);
      msgEl?.querySelector("[data-re]")?.click();
    }

    inp.value = text;
    inp.dispatchEvent(new Event("input", { bubbles: true }));
    inp.focus();
    try {
      inp.setSelectionRange(text.length, text.length);
    } catch {}
    return true;
  }

  function initSuggest() {
    const host = document.getElementById("swag-chat");
    if (host) {
      host.addEventListener("scroll", scheduleSync, { passive: true });
      host.addEventListener("click", (ev) => {
        const btn = ev.target.closest(".reply-suggest[data-suggest]");
        if (!btn) return;
        ev.preventDefault();
        acceptSuggest(btn);
      });
      new MutationObserver(scheduleSync).observe(host, { childList: true, subtree: true });
    }
    window.addEventListener("resize", scheduleSync, { passive: true });

    document.addEventListener("keydown", (ev) => {
      if (ev.key !== "Tab" || ev.shiftKey || ev.altKey || ev.ctrlKey || ev.metaKey || ev.isComposing) return;
      const inp = document.getElementById("swag-input");
      if (!inp || inp.offsetParent === null || inp.value.trim() !== "") return;
      const ae = document.activeElement;
      const allowedFocus =
        ae === inp ||
        ae === document.body ||
        ae === document.documentElement ||
        !!ae?.closest?.("#swag-chat, .super-head");
      if (!allowedFocus) return;
      syncVisibleSuggest();
      if (!activeSuggestEl) return;
      ev.preventDefault();
      acceptSuggest(activeSuggestEl);
    });
  }

  // iOS / iPadOS standalone PWA background suspend guard (5s grace) to avoid
  // frozen SSE sockets causing blank-screen deadlocks on resume.
  let bgTimer = 0;
  let suspended = false;
  function initPWASuspend(hooks) {
    if (!hooks || typeof hooks.suspend !== "function" || typeof hooks.resume !== "function") return;
    document.addEventListener("visibilitychange", () => {
      if (document.hidden) {
        clearTimeout(bgTimer);
        bgTimer = setTimeout(() => {
          if (document.hidden && !suspended) {
            suspended = true;
            try { hooks.suspend(); } catch {}
          }
        }, BG_SUSPEND_MS);
      } else {
        clearTimeout(bgTimer);
        if (suspended) {
          suspended = false;
          try { hooks.resume(); } catch {}
        }
      }
    });
  }

  window.SwagSuggest = {
    scheduleSync,
    initPWASuspend,
    renderSuggest(e, idx, allEntries, esc) {
      const s = typeof e?.suggest === "string" ? e.suggest.trim() : "";
      if (!s || !e?.id || (Array.isArray(e.options) && e.options.length > 0)) return "";
      // Hide once the human has explicitly replied to this entry or answered right after it.
      if (allEntries.length - 1 - idx > 12) return "";
      for (let j = idx + 1; j < allEntries.length; j++) {
        const next = allEntries[j];
        if (next.role === "user" && next.re?.entry === e.id) return "";
      }
      return `<button type="button" class="reply-suggest" data-entry="${esc(e.id)}" data-suggest="${esc(s)}" title="点击或按 Tab 填入追问"><span class="rs-arrow">↳</span><span class="rs-txt">${esc(s)}</span><kbd class="rs-tab">Tab</kbd></button>`;
    },
  };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initSuggest, { once: true });
  } else {
    initSuggest();
  }
})();
