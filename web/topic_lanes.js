/* Swag — Native Editorial Topic Lanes (Morandi mineral gradient wash) */
(() => {
  "use strict";

  const STORE_KEY = "swag.topicLanes.enabled.v1";
  const LANE_COUNT = 8;
  let enabled = true;
  try {
    const saved = localStorage.getItem(STORE_KEY);
    if (saved === "0") enabled = false;
  } catch {}

  function fnv1a(str) {
    let h = 0x811c9dc5;
    for (let i = 0; i < str.length; i++) {
      h ^= str.charCodeAt(i);
      h = Math.imul(h, 0x01000193);
    }
    return h >>> 0;
  }

  function laneIndex(key) {
    return fnv1a(String(key || "general")) % LANE_COUNT;
  }

  function extractTopicKey(node) {
    if (!node || node.nodeType !== 1) return null;
    // Worker pill / event author / quoted thread label
    const wLink = node.querySelector?.("[data-open-agent], .ev-who, .who");
    if (wLink) {
      const k = (wLink.getAttribute?.("data-open-agent") || wLink.textContent || "").trim();
      if (k && k !== "Swag" && k !== "你" && k !== "system" && k !== "watchdog") {
        return { key: k.toLowerCase(), label: k };
      }
    }
    const reQ = node.querySelector?.(".re-q, .quote");
    if (reQ) {
      const txt = (reQ.textContent || "").replace(/^↩\s*/, "").trim().slice(0, 18);
      if (txt.length >= 2) return { key: txt, label: txt };
    }
    return null;
  }

  function decorateNode(node) {
    if (!node || node.nodeType !== 1) return;
    if (!node.matches?.(".msg, .ev, [data-entry-id]")) return;
    const info = extractTopicKey(node);
    if (!info) return;
    const idx = laneIndex(info.key);
    if (node.getAttribute("data-tl-lane") !== String(idx)) {
      node.setAttribute("data-tl-lane", String(idx));
    }
    if (!node.querySelector(".tl-badge") && node.matches(".msg")) {
      const head = node.querySelector(".m-head, .msg-head, .meta");
      if (head) {
        const badge = document.createElement("button");
        badge.type = "button";
        badge.className = "tl-badge";
        badge.textContent = info.label.slice(0, 16);
        badge.title = `专注查看「${info.label}」`;
        badge.addEventListener("click", (e) => {
          e.stopPropagation();
          const eid = node.getAttribute("data-entry-id") || node.getAttribute("data-id") || "";
          if (eid && window.SwagChat?.openTopic) window.SwagChat.openTopic(eid);
        });
        head.appendChild(badge);
      }
    }
  }

  function scan(root) {
    if (!root || !root.querySelectorAll) return;
    if (root.matches?.(".msg, .ev, [data-entry-id]")) decorateNode(root);
    for (const el of root.querySelectorAll(".msg, .ev, [data-entry-id]")) {
      decorateNode(el);
    }
  }

  function applyEnabled() {
    document.documentElement.setAttribute("data-tl-enabled", enabled ? "1" : "0");
    const btn = document.getElementById("tl-toggle-btn");
    if (btn) {
      btn.setAttribute("aria-pressed", String(enabled));
      btn.classList.toggle("is-active", enabled);
      btn.title = enabled ? "关闭话题色带" : "开启话题色带";
    }
  }

  function mountToggle() {
    const searchBtn = document.getElementById("super-search-btn");
    if (!searchBtn || document.getElementById("tl-toggle-btn")) return;
    const btn = document.createElement("button");
    btn.type = "button";
    btn.id = "tl-toggle-btn";
    btn.className = "icon-btn tl-toggle";
    btn.setAttribute("aria-label", "切换话题色带");
    btn.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><rect x="3.5" y="4.5" width="17" height="4" rx="1.5"/><rect x="3.5" y="10.25" width="17" height="4" rx="1.5"/><rect x="3.5" y="16" width="11" height="3.5" rx="1.5"/></svg>';
    btn.addEventListener("click", () => {
      enabled = !enabled;
      try { localStorage.setItem(STORE_KEY, enabled ? "1" : "0"); } catch {}
      applyEnabled();
    });
    searchBtn.parentNode.insertBefore(btn, searchBtn);
    applyEnabled();
  }

  function init() {
    applyEnabled();
    mountToggle();
    const thread = document.getElementById("super-thread") || document.body;
    scan(thread);
    if (typeof MutationObserver === "function") {
      const mo = new MutationObserver((muts) => {
        for (const m of muts) {
          for (const n of m.addedNodes) {
            if (n.nodeType === 1) scan(n);
          }
        }
      });
      mo.observe(thread, { childList: true, subtree: true });
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
