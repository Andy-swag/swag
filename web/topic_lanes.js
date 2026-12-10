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

  function extractEventTopic(el) {
    const spans = el.querySelectorAll(":scope > span:not(.dot):not(.when):not(.wstate)");
    const txt = [...spans].map((s) => s.textContent || "").join(" ").trim();
    if (!txt) return null;
    const m1 = txt.match(/^(?:派出|停止|恢复|取消|重启)\s+([a-zA-Z0-9][a-zA-Z0-9._-]{1,40})/);
    if (m1) return { key: m1[1].toLowerCase(), label: m1[1] };
    const m2 = txt.match(/^([a-zA-Z0-9][a-zA-Z0-9._-]{1,40})\s*(?:回报|已停止|出错|卡住|完成|等你确认|失败)/);
    if (m2) return { key: m2[1].toLowerCase(), label: m2[1] };
    return null;
  }

  function extractMsgTopic(msgEl, lastEvTopic) {
    const re = msgEl.querySelector(":scope > a.re");
    if (re) {
      const who = (re.querySelector(".re-who")?.textContent || "").trim();
      if (who && who !== "你" && who !== "Swag" && who !== "system" && who !== "watchdog") {
        return { key: who.toLowerCase(), label: who };
      }
      const gotoId = re.getAttribute("data-goto") || "";
      const fullTxt = (re.getAttribute("title") || re.textContent || "").replace(who, "").trim();
      const short = fullTxt.replace(/\s+/g, " ").slice(0, 14);
      if (gotoId) return { key: "re:" + gotoId, label: short || "引用话题" };
      if (short.length >= 2) return { key: "q:" + short, label: short };
    }
    // Check if an assistant reply directly follows a worker event or mentions that worker
    if (lastEvTopic && msgEl.classList.contains("assistant")) {
      const txt = (msgEl.textContent || "").toLowerCase();
      if (txt.includes(lastEvTopic.key)) return lastEvTopic;
    }
    return null;
  }

  function setLane(el, info, attachBadge) {
    if (!info) {
      el.removeAttribute("data-tl-lane");
      return;
    }
    const idx = laneIndex(info.key);
    if (el.getAttribute("data-tl-lane") !== String(idx)) {
      el.setAttribute("data-tl-lane", String(idx));
    }
    if (attachBadge) {
      const acts = el.querySelector(":scope > .msg-acts");
      if (acts && !acts.querySelector(".tl-badge")) {
        const badge = document.createElement("button");
        badge.type = "button";
        badge.className = "tl-badge";
        badge.textContent = info.label.slice(0, 18);
        badge.title = `专注查看「${info.label}」`;
        badge.addEventListener("click", (e) => {
          e.preventDefault();
          e.stopPropagation();
          const eid = el.getAttribute("data-id") || "";
          if (eid && window.SwagChat?.openTopic) window.SwagChat.openTopic(eid);
        });
        acts.prepend(badge);
      }
    }
  }

  function scanThread() {
    const thread = document.getElementById("super-thread");
    if (!thread) return;
    let lastEvTopic = null;
    for (const child of thread.children) {
      if (child.nodeType !== 1) continue;
      if (child.classList.contains("event")) {
        const info = extractEventTopic(child);
        if (info) {
          lastEvTopic = info;
          setLane(child, info, false);
        }
      } else if (child.classList.contains("say")) {
        const msg = child.querySelector(":scope > .msg.assistant");
        if (msg) {
          const info = extractMsgTopic(msg, lastEvTopic);
          setLane(msg, info, !!info);
        }
      } else if (child.classList.contains("mine")) {
        lastEvTopic = null;
      }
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
      if (enabled) scanThread();
    });
    searchBtn.parentNode.insertBefore(btn, searchBtn);
    applyEnabled();
  }

  let raf = 0;
  function scheduleScan() {
    if (raf) return;
    raf = requestAnimationFrame(() => {
      raf = 0;
      scanThread();
    });
  }

  function init() {
    applyEnabled();
    mountToggle();
    scanThread();
    const thread = document.getElementById("super-thread");
    if (thread && typeof MutationObserver === "function") {
      const mo = new MutationObserver(scheduleScan);
      mo.observe(thread, { childList: true, subtree: false });
    }
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
