(() => {
  "use strict";

  // A pane ID can be reused after a workspace closes. Only link a current
  // name/workspace match, and repaint only when a displayed status changes.
  function syncWorkers(tasks, agents) {
    if (!tasks.some(t=>t.workers?.length)) return false;
    const byPane = new Map(agents.map(a=>[a.pane_id,a]));
    let changed = false;
    for (const t of tasks) for (const w of t.workers || []) {
      const agent = byPane.get(w.pane_id);
      const linked = SwagList.matches(w,agent);
      const status = linked ? agent.status : "unknown";
      if (linked !== w.linked || status !== w.status) changed = true;
      w.linked = linked;
      w.status = status;
    }
    return changed;
  }

  function taskState(task) {
    const workers = task.workers || [];
    const blocked = workers.some(w => w.status === "blocked");
    const failed = workers.some(w => w.status === "failed" || w.status === "gone");
    if (blocked || failed) return {lane:"need", label:blocked ? "请到终端确认" : "请检查终端", dot:"need"};
    if (workers.some(w => w.status === "working")) return {lane:"active", label:"正在执行", dot:"run"};
    if (workers.some(w => w.status === "starting")) return {lane:"active", label:"启动中", dot:"run"};
    if (workers.some(w => w.status === "waiting")) return {lane:"active", label:"等待后台任务", dot:"idle"};
    if (workers.length && workers.every(w=>w.status === "done" || w.status === "idle")) return {lane:"later", label:"等待后续安排", dot:"idle"};
    return {lane:"active", label:"待更新", dot:"idle"};
  }

  function todoLane(t) {
    if (t.status === "done" || t.status === "dispatched") return t.status;
    return t.priority === "low" && !t.due ? "later" : "open";
  }

  // Assign every visible card once, after the user's filters. A vanished
  // prerequisite or a group reduced to one row falls back to ordinary cards.
  function render(rows, blockers, todos, esc) {
    const visible = new Map(rows.map(r => [r.key, r]));
    const remaining = new Map(visible);
    const section = (title, items, cls, target = "") => {
      if (!items.length) return "";
      const header = `<h3 class="td-section">${title}<span class="td-n">${items.length}</span>${target}</h3>`;
      return `<section class="td-band td-${cls}">${header}${items.map(r => r.html).join("")}</section>`;
    };
    let shared = "";
    for (const group of blockers) {
      const target = group.todo_id;
      if (target && (!todos.has(target) || todos.get(target).status === "done")) continue;
      const items = [];
      for (const key of new Set(group.keys)) {
        const card = remaining.get(key);
        if (card && card.lane !== "need" && card.lane !== "dispatched" && card.lane !== "done") items.push(card);
      }
      if (items.length < 2) continue;
      items.forEach(r => remaining.delete(r.key));
      const label = esc(group.label);
      let link = `<span class="td-target">${label}</span>`;
      if (target && visible.has("todo:" + target)) {
        link = `<button type="button" class="td-target" data-td-target="${esc(target)}" title="定位前置待办">${label} ↓</button>`;
      } else if (/^https:\/\/(github\.com|gitlab\.com)\//.test(group.url)) {
        link = `<a class="td-target" href="${esc(group.url)}" target="_blank" rel="noopener noreferrer">${label} ↗</a>`;
      }
      shared += section("共同等待", items, "shared", link);
    }
    const lanes = {need:[], open:[], active:[], later:[], dispatched:[], done:[]};
    for (const r of remaining.values()) lanes[r.lane].push(r);
    return section("需要你", lanes.need, "need") + shared +
      section("待处理", lanes.open, "open") + section("进行中", lanes.active, "active") +
      section("可以稍后", lanes.later, "later") + section("已派发", lanes.dispatched, "sent") +
      section("已完成", lanes.done, "closed");
  }
  window.SwagTodoGroups = {render, taskState, todoLane, syncWorkers};
})();
