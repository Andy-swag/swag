/* The strip and the detail sheet use the same live snapshot. */
(() => {
  "use strict";
  const dialog = document.getElementById("activity");
  const list = dialog.querySelector(".activity-list");
  const note = dialog.querySelector("[role=status]");
  const prompt = dialog.querySelector(".activity-confirm");
  let model, request, pending, busy = false, painted = "";

  const history = new Map();
  const labels = {spawn:"启动任务",blocked:"曾等待确认",error:"出现异常",done:"收到回报"};
  const groups = ["需要你处理","进行中","等待中","本轮结束","空闲"];
  SwagUI.recovered = items => {
    if (items === null) { history.clear(); dialog.close(); model = null; return; }
    if (!Array.isArray(items)) return;
    for (const {id,at,ref,tone} of items) {
      if (!/^e\d+$/.test(id) || !Object.hasOwn(labels,tone) || !Number.isFinite(Date.parse(at))) continue;
      const name = /^peer:/.test(ref) ? "好友协作" : /^[\p{L}\p{N}._-]{1,64}$/u.test(ref || "") ? ref : "Swag";
      history.set(id,{name,at,tone});
    }
    while (history.size > 64) history.delete(history.keys().next().value);
  };
  function timeline(esc) {
    if (!history.size) return "";
    const rows = [...history.values()].map(h => {
      const time = new Date(h.at).toLocaleTimeString([], {hour:"2-digit",minute:"2-digit",hour12:false});
      return `<li><time>${esc(time)}</time><b>${esc(h.name)}</b><span>${labels[h.tone]}</span></li>`;
    });
    return `<details class="activity-history"><summary>断线期间 · 补回 ${history.size} 条动态</summary>
      <ol>${rows.join("")}</ol><button class="btn ghost" data-forget>清除此处记录</button></details>`;
  }

  function details() {
    if (!dialog.open || !model) return;
    const {rows, exceptions, esc} = model;
    const key = JSON.stringify([rows, exceptions, ...history.keys()]);
    if (painted === key) return;
    painted = key;
    const link = pane => pane ? '#/p/' + encodeURIComponent(pane) : "";
    const items = exceptions.map(d => `<section class="receipt">
      <h3>${esc(d.worker)}<span>投递待核实</span></h3>
      <small>${d.at ? esc(new Date(d.at).toLocaleString())+' · ' : ''}已暂停自动重发</small>
      <p>${esc(d.reason)}</p>
      <code>[Swag delivery ${esc(d.id)}]</code>
      <div data-receipt="${esc(d.id)}">
        ${d.pane_id ? `<a class="btn" href="${link(d.pane_id)}">查看终端</a>` : ""}
        <button class="btn primary" data-resolve="check">查收据</button>
        <button class="btn" data-resolve="received">已收到</button>
        ${d.can_retry ? '<button class="btn" data-resolve="retry">重新投递</button>' : ""}
        <button class="btn ghost" data-resolve="cancel">取消投递</button>
      </div></section>`);
    const bands = groups.map((_,i)=>i === 0 ? items : []);
    rows.forEach(r => bands[r.group].push(`<a class="activity-row" data-worker="${esc(r.key)}" ${r.pane ? `href="${link(r.pane)}"` : ""}>
      <h3>${esc(r.name)}<span class="${r.group === 0 ? 'attention' : ''}"><i class="dot ${esc(r.status)}"></i>${esc(r.label)}</span></h3>
      <small>${esc(r.machine)} · ${esc(r.kind)}</small>
      ${r.detail ? `<p>${esc(r.detail)}</p>` : ""}</a>`));
    if (pending && !exceptions.some(d => d.id === pending.id && (pending.action !== "retry" || d.can_retry))) reset();
    const focus = document.activeElement;
    const id = focus?.closest("[data-receipt]")?.dataset.receipt;
    const pos = list.scrollTop, expanded = list.querySelector("details")?.open;
    const sections = bands.map((cards,i) => !cards.length ? "" :
      `<section class="activity-group"><h4>${groups[i]}<span>${cards.length}</span></h4>${cards.join("")}</section>`);
    list.innerHTML = sections.join("") + timeline(esc) || "<p>当前没有进行中的任务。</p>";
    if (expanded && history.size) list.querySelector("details").open = true;
    list.scrollTop = pos;
    if (focus?.dataset.worker) [...list.querySelectorAll("[data-worker]")].find(a=>a.dataset.worker===focus.dataset.worker)?.focus({preventScroll:true});
    if (focus?.matches("summary,[data-forget]")) list.querySelector(focus.matches("summary") ? "summary" : "[data-forget]")?.focus({preventScroll:true});
    if (id) {
      const box = [...list.querySelectorAll("[data-receipt]")].find(el=>el.dataset.receipt===id);
      (focus?.dataset.resolve
        ? [...(box?.querySelectorAll("[data-resolve]") || [])].find(b=>b.dataset.resolve===focus.dataset.resolve)
        : box?.querySelector("a[href]"))?.focus({preventScroll:true});
    }
    list.inert = !!pending || busy;
  }
  function reset() {
    pending = null;
    prompt.hidden = true;
    list.inert = false;
  }
  const actions = {
    received:["确认已在终端看到这条任务？标记收到后将停止重试。","确认已收到"],
    retry:["只有核实原终端未收到时才可重投。重复执行可能产生额外影响。","已核实未收到，重新投递"],
    cancel:["停止跟进这次投递。已在终端执行的任务会继续运行。","确认取消投递"]
  };
  async function resolve(id, action) {
    if (busy) return;
    busy = list.inert = true;
    prompt.hidden = true;
    note.textContent = "正在核对收据…";
    try {
      const body = {id,action};
      if (action === "retry") body.confirm_not_received = true;
      const r = await request("/api/super/deliveries/resolve", {body,resolveDelivery:true});
      if (dialog.open) {
        note.textContent = ({received:"已核实收件。",queued:"已重新排队。",cancelled:"已取消本次投递。",uncertain:"仍未确认，已暂停自动重发。"})[r.status] || "请再次核对。";
      }
    } catch(e) {
      if (dialog.open) note.textContent = e.message;
    } finally {
      busy = false;
      reset();
      if (dialog.open) dialog.querySelector("[data-close]").focus({preventScroll:true});
    }
  }
  dialog.onclick = e => {
    if (e.target.closest("a[href],[data-close]")) return dialog.close();
    if (busy) return;
    if (e.target.closest("[data-forget]")) {
      history.clear();
      model.refresh();
      dialog.querySelector("[data-close]").focus();
      return;
    }
    if (e.target.closest("[data-back]")) return reset();
    if (e.target.closest("[data-commit]") && pending) return resolve(pending.id,pending.action);
    const btn = e.target.closest("[data-resolve]");
    if (!btn) return;
    const id = btn.closest("[data-receipt]").dataset.receipt, action = btn.dataset.resolve;
    const d = model.exceptions.find(d=>d.id===id);
    if (!d) return;
    if (action === "check") return resolve(id,action);
    pending = {id,action};
    list.inert = true;
    note.textContent = "";
    prompt.querySelector("p").textContent = d.worker+" · "+actions[action][0];
    prompt.querySelector("[data-commit]").textContent = actions[action][1];
    prompt.hidden = false;
    prompt.querySelector("[data-back]").focus();
  };
  dialog.onclose = () => { reset(); painted = ""; if (!busy) note.textContent = ""; };
  window.addEventListener("hashchange",()=>dialog.close());
  document.getElementById("crew").addEventListener("click",e=>{
    if (!e.target.closest("[data-activity]")) return;
    if (!busy) note.textContent = "";
    dialog.showModal();
    details();
  });

  SwagUI.activity = (active, exceptions, {api,esc,workerStatus,machineName,find,STATUS_LABEL,KIND_LABEL,machines,refresh}) => {
    request = api;
    const paneFor = (w,name) => {
      return SwagList.matches(w, w.pane_id && find(w.pane_id), name) ? w.pane_id : "";
    };
    const rows = active.map(w=>{
      const offline = w.machine && machines?.some(m=>m.id === w.machine && !m.local && m.online === false);
      const status = offline ? "offline" : workerStatus(w) || "unknown";
      const group = ["blocked","failed","error","gone"].includes(status) ? 0 :
        ["working","starting"].includes(status) ? 1 : status === "done" ? 3 : status === "idle" ? 4 : 2;
      return {key:JSON.stringify([w.name,w.created_at]),pane:offline ? "" : paneFor(w,w.name),name:w.name,status,group,
        label:offline ? "设备离线" : status === "error" ? "出错了" : status === "unknown" ? "等待更新" : STATUS_LABEL[status] || "待更新",
        kind:KIND_LABEL[w.kind]||w.kind,machine:machineName(w.machine),detail:(w.last_report||w.note||w.task||"").slice(0,240)};
    }).sort((a,b)=>a.group-b.group);
    exceptions = exceptions.map(d=>({...d,pane_id:paneFor(d,d.worker)}));
    model = {rows,exceptions,esc,refresh};
    details();
    if (!rows.length && !exceptions.length && !history.size) return "";
    const need = rows.filter(r=>r.group === 0).length;
    const action = exceptions.length ? `${exceptions.length} 项投递待核实` : need ? `${need} 项需处理` : rows.length ? `任务 ${rows.length}` : "任务动态";
    const missed = history.size ? `<span class="crew-catchup">补回 ${history.size}</span>` : "";
    const more = `<button type="button" class="crew-open${exceptions.length || need ? ' attention' : ''}" data-activity aria-haspopup="dialog" aria-controls="activity">${action}${missed}<svg viewBox="0 0 16 16" aria-hidden="true"><path d="m4 6 4 4 4-4"/></svg></button>`;
    return more+rows.map(r=>`<a class="chip" ${r.pane ? `href="#/p/${encodeURIComponent(r.pane)}"` : ""} title="${esc(r.machine)} · ${esc(r.kind)} · ${esc(r.label)}">
      <span class="dot ${esc(r.status)}"></span>${esc(r.name)}<span class="k">${esc(r.group === 0 || r.group === 2 ? r.label : r.machine)}</span></a>`).join("");
  };
})();
