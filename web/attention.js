// Notifications belong to a particular wait, not to the text of a message.
// All state is page-local. Reconnecting does not acknowledge a request.
(() => {
  "use strict";
  function create({toast, enabled, current, inChat, title, canFinish, openCard}) {
    const notices = new Map(), recent = new Map();
    let previous = new Map(), pending = null;
    const close = key => {
      const row = notices.get(key);
      if (!row) return;
      notices.delete(key);
      row.toast?.remove();
      try { row.system?.close(); } catch {}
    };
    function notify(key, text, kind, open, visible) {
      close(key);
      if (!document.hidden && visible) return;
      const row = {};
      if (!document.hidden) row.toast = toast(text, kind);
      if (document.hidden && enabled() && "Notification" in window) {
        try {
          if (Notification.permission === "granted") {
            const n = row.system = new Notification("Swag", {body:text, icon:"/icon.svg", tag:"swag:"+key});
            n.onclick = () => {
              if (notices.get(key) !== row) return;
              close(key);
              window.focus();
              open();
            };
          }
        } catch { /* Some mobile browsers expose only service-worker notifications. */ }
      }
      if (row.toast || row.system) notices.set(key, row);
    }
    function agentAlert(a, blocked) {
      notify("pane:"+a.pane_id, title(a)+(blocked ? " 需要你确认" : " 完成了"), blocked ? "attn" : "",
        () => { location.hash = "#/p/"+encodeURIComponent(a.pane_id); }, a.pane_id === current());
    }
    function panes(agents, asks) {
      const next = new Map();
      for (const a of agents) {
        const id = a.pane_id;
        const old = previous.get(id);
        const same = old && old.workspace === a.workspace_id && old.name === a.name &&
          !(old.session && a.session && old.session !== a.session);
        const changed = !same || old.status !== a.status;
        const entry = {status:a.status, workspace:a.workspace_id, session:a.session, name:a.name};
        if (changed) {
          close("pane:"+id);
          asks.delete(id);
          if (same && a.status === "blocked") agentAlert(a, true);
          if (same && old.status === "working" && (a.status === "done" || a.status === "idle") && canFinish(a)) agentAlert(a, false);
        } else entry.question = old.question;
        next.set(id, entry);
      }
      for (const id of previous.keys()) if (!next.has(id)) {
        close("pane:"+id);
        asks.delete(id);
      }
      previous = next;
    }
    // The first screen read enriches the existing blocked transition. Only a
    // different question while still blocked is another wait.
    function question(agent, ask) {
      const row = agent && previous.get(agent.pane_id);
      if (!ask || row?.status !== "blocked") return;
      const key = JSON.stringify([ask.title,ask.question,ask.choices?.map(c=>c.label)]);
      if (row.question && row.question !== key) agentAlert(agent, true);
      row.question = key;
    }
    function cards(items) {
      const now = Date.now(), active = new Map(), fresh = [];
      for (const [key, at] of recent) if (now - at > 600000) recent.delete(key);
      for (const item of items) {
        if (!item?.id) continue;
        const key = item.id+"@"+item.at;
        if (item.quiet) { recent.set(key,now); continue; }
        if (pending && !pending.has(key) && !recent.has(key)) fresh.push(item);
        active.set(key, item.id);
        recent.set(key, now);
      }
      if (pending) for (const key of pending.keys()) if (!active.has(key)) {
        recent.set(key,now);
        close("card:"+key);
      }
      while (recent.size > 512) recent.delete(recent.keys().next().value);
      if (fresh.length) {
        // A burst gets one alert, pointing at a single, still-actionable card.
        const first = fresh.find(x=>x.approval) || fresh[0];
        const key = first.id+"@"+first.at;
        const label = first.approval ? "有一项操作需要本人确认" : first.check ? "有一条消息等你查阅" : "有一个问题等你回复";
        notify("card:"+key, fresh.length > 1 ? fresh.length+" 条新消息需要你处理" : label, "attn",
          () => { if (pending?.has(key)) openCard(first.id); }, inChat());
      }
      pending = active;
    }
    function clear() { for (const key of notices.keys()) close(key); }
    function reset() { clear(); previous.clear(); recent.clear(); pending = null; }
    return {panes, question, cards, clear, reset};
  }
  window.SwagAttention = {create};
})();

// Keep the last delivered event ID across explicit EventSource replacements
// (e.g. a suspended PWA). Native reconnects carry their own Last-Event-ID.
window.SwagAttention.stream = function({snapshot, state, connected, check}) {
  let active, cursor = "", retry;
  function stop(reset = false) {
    clearTimeout(retry);
    active?.close();
    active = null;
    if (reset) cursor = "";
    connected(false);
  }
  function connect() {
    if (active && active.readyState !== EventSource.CLOSED) return;
    clearTimeout(retry);
    const ev = active = new EventSource("/api/events" + (cursor ? "?after=" + encodeURIComponent(cursor) : ""));
    ev.addEventListener("super", e => {
      if (active !== ev) return;
      snapshot(JSON.parse(e.data));
      cursor = e.lastEventId || "";
    });
    ev.addEventListener("state", e => { if (active === ev) state(JSON.parse(e.data)); });
    ev.onopen = () => { if (active === ev) connected(true); };
    ev.onerror = async () => {
      if (active !== ev) return;
      connected(false);
      try { await check(); } catch {}
      if (active === ev && ev.readyState === EventSource.CLOSED) {
        clearTimeout(retry);
        retry = setTimeout(() => { if (active === ev) connect(); }, 2000);
      }
    };
  }
  return {connect,stop};
};
