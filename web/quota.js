/* Swag — Bottom-left sidebar live quota pill & popover controller */
(() => {
  "use strict";

  const REFRESH_MS = 3 * 60 * 1000;
  const esc = (s) =>
    String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

  let host = null;
  let pop = null;
  let open = false;
  let loading = false;
  let latest = null;
  let latestUsage = null;
  let usageLoadedAt = 0;
  let timer = null;

  function fmtTok(n) {
    n = Number(n) || 0;
    if (n >= 1e9) return (n / 1e9).toFixed(2) + "B";
    if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
    if (n >= 1e3) return (n / 1e3).toFixed(1) + "K";
    return String(n);
  }

  function fmtReset(ts) {
    if (!ts) return "";
    const ms = ts > 1e12 ? ts : ts * 1000;
    const diff = ms - Date.now();
    if (diff <= 0) return "即将重置";
    const mins = Math.round(diff / 60000);
    if (mins < 60) return `${mins} 分钟后重置`;
    const hrs = Math.floor(mins / 60);
    if (hrs < 24) return `${hrs} 小时后重置`;
    return `${Math.round(hrs / 24)} 天后重置`;
  }

  function toneOf(pct) {
    if (pct <= 15) return "bad";
    if (pct <= 35) return "warn";
    return "ok";
  }

  function quotaPacing(w, nowMs) {
    if (!w || typeof w !== "object") return null;
    const mins = Number(w.window_minutes) || 0;
    const ts = Number(w.resets_at) || 0;
    const pct = Math.max(0, Math.min(100, Math.round(w.remain_percent ?? 0)));
    if (mins <= 0 || ts <= 0 || pct <= 0) return null;
    const resetMs = ts > 1e12 ? ts : ts * 1000;
    const remMs = resetMs - nowMs;
    const totalMs = mins * 60000;
    if (remMs <= 0 || remMs >= totalMs) return null;
    const expected = Math.max(2, Math.min(98, Math.round((remMs / totalMs) * 100)));
    const delta = (pct - expected) || 0;
    const status = Math.abs(delta) <= 2 ? "节奏持平" : (delta < 0 ? `消耗偏快 ${Math.abs(delta)}%` : `余量富余 ${delta}%`);
    return { expected, delta, tip: `${status}（按周期线性估算当前应剩 ${expected}%）` };
  }

  function pickPrimary(data) {
    const subs = Array.isArray(data?.subscriptions) ? data.subscriptions : [];
    const withWin = subs
      .map((s) => {
        const ws = Array.isArray(s.windows) ? s.windows : [];
        if (!ws.length) return null;
        const minW = ws.reduce((a, b) => ((a.remain_percent ?? 100) <= (b.remain_percent ?? 100) ? a : b));
        return { sub: s, win: minW, pct: Math.max(0, Math.min(100, Math.round(minW.remain_percent ?? 0))) };
      })
      .filter(Boolean);
    if (withWin.length) {
      withWin.sort((a, b) => a.pct - b.pct);
      return withWin[0];
    }
    const provs = Array.isArray(data?.pool?.providers) ? data.pool.providers.filter((p) => p.enabled) : [];
    if (provs.length) {
      const p = provs[0];
      const rt = p.runtime || {};
      const pct = typeof rt.quota_pct === "number" ? Math.round(rt.quota_pct) : (p.cooling ? 0 : 100);
      return { sub: { title: p.label || p.id || "Pool", kind: "pool" }, win: { label: "通道" }, pct };
    }
    return null;
  }

  function renderPill() {
    if (!host) return;
    const subs = Array.isArray(latest?.subscriptions) ? latest.subscriptions : [];
    const provs = Array.isArray(latest?.pool?.providers) ? latest.pool.providers.filter((p) => p.enabled) : [];
    if (!subs.length && !provs.length) {
      host.hidden = true;
      return;
    }
    host.hidden = false;
    const pri = pickPrimary(latest);
    const label = pri ? (pri.sub.title || pri.sub.kind || "额度") : "账号额度";
    const pct = pri ? pri.pct : null;
    const tone = pct === null ? "ok" : toneOf(pct);
    const right = pct === null ? `${subs.length} 项` : `剩 ${pct}%`;
    const bar = pct === null ? "" : `<div class="sq-bar"><span class="sq-fill ${tone}" style="width:${pct}%"></span></div>`;
    host.innerHTML = `<button type="button" class="sq-btn${open ? " is-open" : ""}" id="sq-toggle" aria-expanded="${open}" title="查看模型额度与重置时间">
      <div class="sq-row"><span class="sq-dot ${tone}"></span><span class="sq-name">${esc(label)}</span><span class="sq-val ${tone}">${esc(right)}</span></div>
      ${bar}
    </button>`;
    host.querySelector("#sq-toggle")?.addEventListener("click", (e) => {
      e.stopPropagation();
      togglePop(!open);
    });
  }

  function renderPop() {
    if (!pop) return;
    if (!open) {
      pop.hidden = true;
      return;
    }
    const subs = Array.isArray(latest?.subscriptions) ? latest.subscriptions : [];
    const provs = Array.isArray(latest?.pool?.providers) ? latest.pool.providers.filter((p) => p.enabled) : [];
    const subRows = subs.map((s) => {
      const ws = Array.isArray(s.windows) ? s.windows : [];
      const tags = !ws.length && Array.isArray(s.models) && s.models.length
        ? `<div class="qp-tags">${s.models.slice(0, 5).map((m) => `<span class="qp-tag">${esc(m)}</span>`).join("")}</div>`
        : "";
      const bars = ws.length
        ? ws.map((w) => {
            const pct = Math.max(0, Math.min(100, Math.round(w.remain_percent ?? 0)));
            const t = toneOf(pct);
            const reset = fmtReset(w.resets_at);
            const pace = quotaPacing(w, Date.now());
            const paceTick = pace ? `<span class="sq-pace" style="left:${pace.expected}%"></span>` : "";
            const tipAttr = pace ? ` title="${esc(pace.tip)}"` : "";
            return `<div class="qp-win"${tipAttr}>
              <div class="qp-whead"><span>${esc(w.label || "窗口")}</span><span class="sq-val ${t}">剩 ${pct}%${reset ? ` · ${esc(reset)}` : ""}</span></div>
              <div class="sq-bar"><span class="sq-fill ${t}" style="width:${pct}%"></span>${paceTick}</div>
            </div>`;
          }).join("")
        : `${tags}<div class="qp-note">${esc(s.quota_note || (s.status === "ready" ? "已就绪" : s.status || "暂无窗口数据"))}</div>`;
      const meta = [s.plan, s.account_label, s.machine].filter(Boolean).join(" · ");
      return `<div class="qp-item">
        <div class="qp-ititle"><span>${esc(s.title || s.kind)}</span>${meta ? `<span class="qp-meta">${esc(meta)}</span>` : ""}</div>
        ${bars}
      </div>`;
    }).join("");

    const poolRows = provs.map((p) => {
      const rt = p.runtime || {};
      const hasPct = typeof rt.quota_pct === "number";
      const pct = hasPct ? Math.max(0, Math.min(100, Math.round(rt.quota_pct))) : (p.cooling ? 0 : 100);
      const t = toneOf(pct);
      const right = hasPct ? `剩 ${pct}%` : (p.cooling ? "限流冷却" : "在线");
      return `<div class="qp-item">
        <div class="qp-ititle"><span>${esc(p.label || p.id)}</span><span class="sq-val ${t}">${esc(right)}</span></div>
        <div class="sq-bar"><span class="sq-fill ${t}" style="width:${pct}%"></span></div>
      </div>`;
    }).join("");

    const tod = latestUsage?.today || {};
    const tot = latestUsage?.total || {};
    const todNet = Math.max(0, (tod.input || 0) - (tod.cached || 0));
    const byModelObj = latestUsage?.by_model && typeof latestUsage.by_model === "object" ? latestUsage.by_model : {};
    const modelEntries = Object.entries(byModelObj)
      .filter(([, v]) => (Number(v?.total) || 0) > 0)
      .sort((a, b) => (Number(b[1]?.total) || 0) - (Number(a[1]?.total) || 0));
    const grandTot = modelEntries.reduce((acc, [, v]) => acc + (Number(v?.total) || 0), 0) || 1;
    const modelPanel = modelEntries.length
      ? `<details class="qp-models"><summary>按模型消耗明细（7天 · ${modelEntries.length} 模型）</summary><div class="qp-mlist">${modelEntries.slice(0, 8).map(([m, v]) => {
          const mt = Number(v.total) || 0;
          const mNet = Math.max(0, (Number(v.input) || 0) - (Number(v.cached) || 0));
          const pct = Math.max(1, Math.min(100, Math.round((mt * 100) / grandTot)));
          return `<div class="qp-mrow"><div class="qp-mhead"><span class="qp-mname" title="${esc(m)}">${esc(m)}</span><span class="qp-mval">${esc(fmtTok(mt))} · 净入 ${esc(fmtTok(mNet))}</span></div><div class="sq-bar"><span class="sq-fill ok" style="width:${pct}%"></span></div></div>`;
        }).join("")}</div></details>`
      : "";
    const usageFoot = latestUsage
      ? `${modelPanel}<div class="qp-foot"><span>今日 ${esc(fmtTok(tod.total))}（净入 ${esc(fmtTok(todNet))}） · 7天 ${esc(fmtTok(tot.total))}</span><button type="button" class="qp-link" id="qp-usage-go">明细 →</button></div>`
      : "";

    pop.hidden = false;
    pop.innerHTML = `<div class="qp-head">
        <strong>模型额度</strong>
        <button type="button" class="btn ghost small" id="qp-refresh" ${loading ? "disabled" : ""}>${loading ? "刷新中…" : "刷新"}</button>
      </div>
      <div class="qp-body">${subRows}${poolRows || (!subRows ? '<div class="qp-note">暂无可用额度数据</div>' : "")}</div>${usageFoot}`;
    pop.querySelector("#qp-refresh")?.addEventListener("click", (e) => {
      e.stopPropagation();
      loadQuota(true);
      loadUsage(true);
    });
    pop.querySelector("#qp-usage-go")?.addEventListener("click", (e) => {
      e.stopPropagation();
      togglePop(false);
      location.hash = "#/auto";
      setTimeout(() => document.querySelector('[data-auto-tab="usage"]')?.click(), 60);
    });
  }

  async function loadUsage(force = false) {
    if (!force && latestUsage && Date.now() - usageLoadedAt < 60000) return;
    try {
      const r = await fetch(`/api/super/usage?days=7${force ? "&fresh=1" : ""}`, { credentials: "same-origin" });
      if (!r.ok) return;
      latestUsage = await r.json();
      usageLoadedAt = Date.now();
      if (open) renderPop();
    } catch {}
  }

  function togglePop(next) {
    open = next;
    renderPill();
    renderPop();
    if (open) loadUsage(false);
  }

  async function loadQuota(fresh = false) {
    if (loading) return;
    loading = true;
    if (open) renderPop();
    try {
      const r = await fetch(`/api/super/quota${fresh ? "?fresh=1" : ""}`, { credentials: "same-origin" });
      if (!r.ok) return;
      latest = await r.json();
    } catch {
      // Ignore transient network errors during background poll.
    } finally {
      loading = false;
      renderPill();
      if (open) renderPop();
    }
  }

  function init() {
    host = document.getElementById("side-quota");
    if (!host) return;
    pop = document.createElement("div");
    pop.className = "quota-pop";
    pop.id = "quota-pop";
    pop.hidden = true;
    document.body.appendChild(pop);

    document.addEventListener("click", (e) => {
      if (!open) return;
      if (pop.contains(e.target) || host.contains(e.target)) return;
      togglePop(false);
    });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && open) togglePop(false);
    });

    loadQuota(false);
    timer = setInterval(() => {
      if (!document.hidden) loadQuota(false);
    }, REFRESH_MS);
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }
})();
