/* The strip and the detail sheet use the same live snapshot. */
(() => {
  "use strict";
  const dialog = document.getElementById("activity");
  const list = dialog.querySelector(".activity-list");
  const note = dialog.querySelector("[role=status]");
  const prompt = dialog.querySelector(".activity-confirm");
  let model, request, pending, busy = false, painted = "";

  function details() {
    if (!dialog.open || !model) return;
    const {rows, exceptions, esc} = model;
    const key = JSON.stringify([rows, exceptions]);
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
    items.push(...rows.map(r => `<a class="activity-row" ${r.pane ? `href="${link(r.pane)}"` : ""}>
      <h3>${esc(r.name)}<span class="${r.attention ? 'attention' : ''}"><i class="dot ${esc(r.status)}"></i>${esc(r.label)}</span></h3>
      <small>${esc(r.machine)} · ${esc(r.kind)}</small>
      ${r.detail ? `<p>${esc(r.detail)}</p>` : ""}</a>`));
    if (pending && !exceptions.some(d => d.id === pending.id && (pending.action !== "retry" || d.can_retry))) reset();
    const focus = document.activeElement;
    const id = focus?.closest("[data-receipt]")?.dataset.receipt;
    const pos = list.scrollTop;
    list.innerHTML = items.join("") || "<p>当前没有进行中的任务。</p>";
    list.scrollTop = pos;
    if (id) [...list.querySelectorAll("button")].find(b=>b.dataset.resolve===focus.dataset.resolve && b.closest("[data-receipt]").dataset.receipt===id)?.focus({preventScroll:true});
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
      note.textContent = ({received:"已核实收件。",queued:"已重新排队。",cancelled:"已取消本次投递。",uncertain:"仍未确认，已暂停自动重发。"})[r.status] || "请再次核对。";
    } catch(e) {
      note.textContent = e.message;
    } finally {
      busy = false;
      reset();
      dialog.querySelector("[data-close]").focus({preventScroll:true});
    }
  }
  dialog.onclick = e => {
    if (e.target.closest("a[href],[data-close]")) return dialog.close();
    if (busy) return;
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
    dialog.showModal();
    details();
  });

  SwagUI.activity = (active, exceptions, {api,esc,workerStatus,machineName,find,STATUS_LABEL,KIND_LABEL}) => {
    request = api;
    const rows = active.map(w=>{
      const pane=w.pane_id, agent=pane && find(pane);
      const status=workerStatus(w) || "unknown";
      return {pane:agent && agent.name!==w.name ? "" : pane, name:w.name, status, label:STATUS_LABEL[status]||"待更新",
        kind:KIND_LABEL[w.kind]||w.kind, machine:machineName(w.machine), detail:(w.last_report||w.note||w.task||"").slice(0,240),
        attention:["blocked","failed","gone"].includes(status)};
    }).sort((a,b)=>Number(b.attention)-Number(a.attention));
    model={rows,exceptions,esc};
    details();
    if (!rows.length && !exceptions.length) return "";
    const action=exceptions.length ? `${exceptions.length} 项投递待核实` : `任务 ${rows.length}`;
    const more=`<button type="button" class="crew-open${exceptions.length ? ' attention' : ''}" data-activity aria-haspopup="dialog" aria-controls="activity">${action}<svg viewBox="0 0 16 16" aria-hidden="true"><path d="m4 6 4 4 4-4"/></svg></button>`;
    return more+rows.map(r=>`<a class="chip" ${r.pane ? `href="#/p/${encodeURIComponent(r.pane)}"` : ""} title="${esc(r.machine)} · ${esc(r.kind)} · ${esc(r.label)}">
      <span class="dot ${esc(r.status)}"></span>${esc(r.name)}<span class="k">${esc(r.attention?r.label:r.machine)}</span></a>`).join("");
  };
})();
