// Swag Personal Timeline Search & 3-State Scope Filter (All / Mine / Topics).
(() => {
  const $ = (s) => document.querySelector(s);
  const esc = (s) => String(s || "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

  let scope = "all"; // "all" | "mine" | "topics"
  let reqSeq = 0;
  let abortCtrl = null;
  let mineItems = [];
  let mineNextBefore = "";
  let mineHasMore = false;
  let loadingMore = false;

  function fmtWhen(iso) {
    const t = Date.parse(iso);
    if (!t) return "";
    const d = new Date(t);
    const now = new Date();
    const pad = (n) => String(n).padStart(2, "0");
    const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
    if (d.toDateString() === now.toDateString()) return hm;
    return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hm}`;
  }

  function ensureTabs(panel) {
    if (!panel || panel.querySelector(".ss-tabs")) return panel?.querySelector(".ss-tabs");
    const bar = document.createElement("div");
    bar.className = "ss-tabs";
    bar.setAttribute("role", "tablist");
    bar.setAttribute("aria-label", "搜索范围");
    bar.innerHTML = [
      ["all", "全部"],
      ["mine", "我的"],
      ["topics", "话题"],
    ].map(([id, label]) => `<button type="button" class="ss-tab${id === scope ? " on" : ""}" role="tab" aria-selected="${id === scope}" data-scope="${id}">${label}</button>`).join("");
    panel.insertBefore(bar, panel.firstChild);
    bar.addEventListener("click", (ev) => {
      const btn = ev.target.closest(".ss-tab[data-scope]");
      if (!btn) return;
      setScope(btn.dataset.scope);
    });
    return bar;
  }

  function updateTabUI() {
    document.querySelectorAll(".ss-tab[data-scope]").forEach((b) => {
      const on = b.dataset.scope === scope;
      b.classList.toggle("on", on);
      b.setAttribute("aria-selected", String(on));
    });
  }

  function setScope(next) {
    if (!["all", "mine", "topics"].includes(next)) return;
    scope = next;
    updateTabUI();
    refresh();
  }

  function jumpHit(id) {
    if (!id) return;
    const panel = $("#super-search-panel");
    if (panel) panel.hidden = true;
    const target = document.querySelector(`#super-log .msg[data-id="${CSS.escape(id)}"]`);
    if (target) {
      target.scrollIntoView({ behavior: "smooth", block: "center" });
      target.classList.remove("flash");
      void target.offsetWidth;
      target.classList.add("flash");
      return;
    }
    const existing = document.querySelector(`#super-search-list .ss-item[data-hit-id="${CSS.escape(id)}"]`);
    if (existing) existing.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  }

  function renderMineList(items, hasMore, q, appendMode) {
    const panel = $("#super-search-panel");
    const head = $("#super-search-head");
    const list = $("#super-search-list");
    if (!panel || !list) return;
    ensureTabs(panel);
    if (head) {
      head.hidden = false;
      head.textContent = q
        ? `我的消息 · 匹配 ${items.length}${hasMore ? "+" : ""} 条`
        : `我最近发过的消息（${items.length}${hasMore ? "+" : ""}）`;
    }
    if (!items.length) {
      list.innerHTML = `<div class="ss-empty">${q ? "我的消息中没有匹配项" : "暂无历史消息"}</div>`;
      panel.hidden = false;
      return;
    }
    const rows = items.map((h, i) => `<button type="button" class="ss-item${i === 0 && !appendMode ? " active" : ""}" role="option" data-hit-id="${esc(h.id)}">
      <div class="ss-top"><span class="ss-who user">你</span><span class="ss-when">${esc(fmtWhen(h.at))}</span></div>
      <div class="ss-snip">${esc(h.snippet || "")}</div>
    </button>`).join("");
    const moreBtn = hasMore
      ? `<button type="button" class="ss-more-btn" id="ss-mine-more">加载更早的消息…</button>`
      : "";
    list.innerHTML = rows + moreBtn;
    panel.hidden = false;
    const mb = $("#ss-mine-more");
    if (mb) {
      mb.addEventListener("click", (e) => {
        e.preventDefault();
        e.stopPropagation();
        loadMine(q, mineNextBefore, true);
      });
    }
  }

  function renderTopics(q) {
    const panel = $("#super-search-panel");
    const head = $("#super-search-head");
    const list = $("#super-search-list");
    if (!panel || !list) return;
    ensureTabs(panel);
    const ql = q.toLowerCase();
    const seen = new Set();
    const topics = [];
    document.querySelectorAll("#super-log .event, #super-log .msg[data-topic], .topic-chip, .tl-card").forEach((el) => {
      const label = (el.dataset?.topic || el.textContent || "").replace(/\s+/g, " ").trim();
      if (!label || label.length < 2) return;
      const key = label.slice(0, 48);
      if (seen.has(key)) return;
      if (ql && !label.toLowerCase().includes(ql)) return;
      seen.add(key);
      topics.push({ label: label.slice(0, 72), id: el.dataset?.id || "", el });
    });
    if (head) {
      head.hidden = false;
      head.textContent = `话题与事件（${topics.length}）`;
    }
    if (!topics.length) {
      list.innerHTML = `<div class="ss-empty">未找到匹配的话题</div>`;
      panel.hidden = false;
      return;
    }
    list.innerHTML = topics.slice(0, 24).map((t, i) => `<button type="button" class="ss-item${i === 0 ? " active" : ""}" role="option" data-topic-idx="${i}">
      <div class="ss-top"><span class="ss-who swag">话题</span></div>
      <div class="ss-snip">${esc(t.label)}</div>
    </button>`).join("");
    list.querySelectorAll("[data-topic-idx]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const item = topics[Number(btn.dataset.topicIdx)];
        if (item?.id) {
          jumpHit(item.id);
        } else if (item?.el) {
          panel.hidden = true;
          item.el.scrollIntoView({ behavior: "smooth", block: "center" });
        }
      });
    });
    panel.hidden = false;
  }

  async function loadMine(q, before, append) {
    if (loadingMore && append) return;
    const seq = ++reqSeq;
    abortCtrl?.abort();
    abortCtrl = new AbortController();
    loadingMore = true;
    try {
      const qs = new URLSearchParams({ role: "user", limit: "25" });
      if (q) qs.set("q", q);
      if (before) qs.set("before", before);
      const res = await fetch(`/api/super/search?${qs.toString()}`, {
        credentials: "same-origin",
        signal: abortCtrl.signal,
      });
      if (!res.ok) return;
      const data = await res.json();
      if (seq !== reqSeq) return;
      const batch = data.results || [];
      mineItems = append ? mineItems.concat(batch) : batch;
      mineHasMore = !!data.has_more;
      mineNextBefore = data.next_before || (batch.length ? batch[batch.length - 1].id : "");
      if (scope === "mine") {
        renderMineList(mineItems, mineHasMore, q, append);
      } else if (scope === "all" && !q) {
        renderAllOverview(mineItems.slice(0, 6));
      }
    } catch (e) {
      if (e?.name !== "AbortError") console.debug("search timeline:", e);
    } finally {
      loadingMore = false;
    }
  }

  function renderAllOverview(recentMine) {
    const panel = $("#super-search-panel");
    const head = $("#super-search-head");
    const list = $("#super-search-list");
    if (!panel || !list) return;
    ensureTabs(panel);
    if (head) {
      head.hidden = false;
      head.textContent = "快速总览 · 我最近发过的消息";
    }
    if (!recentMine.length) {
      list.innerHTML = `<div class="ss-empty">输入关键词搜索全部对话，或切换到「我的」浏览时间线</div>`;
      panel.hidden = false;
      return;
    }
    list.innerHTML = recentMine.map((h) => `<button type="button" class="ss-item" role="option" data-hit-id="${esc(h.id)}">
      <div class="ss-top"><span class="ss-who user">你</span><span class="ss-when">${esc(fmtWhen(h.at))}</span></div>
      <div class="ss-snip">${esc(h.snippet || "")}</div>
    </button>`).join("") + `<button type="button" class="ss-more-btn" id="ss-goto-mine">查看全部我的时间线 →</button>`;
    panel.hidden = false;
    $("#ss-goto-mine")?.addEventListener("click", (e) => {
      e.preventDefault();
      e.stopPropagation();
      setScope("mine");
    });
  }

  function refresh() {
    const input = $("#super-search-input");
    const panel = $("#super-search-panel");
    if (!input || !panel) return;
    ensureTabs(panel);
    const q = input.value.trim();
    if (scope === "mine") {
      loadMine(q, "", false);
      return;
    }
    if (scope === "topics") {
      renderTopics(q);
      return;
    }
    if (!q) {
      loadMine("", "", false);
    }
  }

  function boot() {
    const btn = $("#super-search-btn");
    const input = $("#super-search-input");
    const panel = $("#super-search-panel");
    if (!btn || !input || !panel) return;
    ensureTabs(panel);
    btn.addEventListener("click", () => {
      setTimeout(() => {
        const wrap = $("#super-search");
        if (wrap && !wrap.hidden) refresh();
      }, 20);
    });
    let timer = 0;
    input.addEventListener("input", (ev) => {
      clearTimeout(timer);
      if (scope !== "all") {
        ev.stopImmediatePropagation();
        const clearBtn = $("#super-search-clear");
        if (clearBtn) clearBtn.hidden = !input.value.length;
        timer = setTimeout(refresh, 140);
        return;
      }
      if (!input.value.trim()) {
        timer = setTimeout(refresh, 140);
      }
    }, true);
    $("#super-search-clear")?.addEventListener("click", () => {
      setTimeout(refresh, 20);
    });
  }

  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", boot);
  else boot();
})();
