/* Interaction rules shared by the main conversation, topic drawer and inbox. */
(() => {
  "use strict";
  const $ = (s) => document.querySelector(s);
  const sensitive = (e) => !!e.approval || (e.options || []).some(o => /确认(以我身份)?(发送|删除)|批准发送|授权发送|永久删除/.test(o));
  const canDelegate = (e) => !e.no_delegate && !sensitive(e) && e.options?.length >= 2 && !e.options.some(o => /你决定|自行拍板/.test(o));
  function choices(e, esc, reopened = false, drawer = false) {
    const options = (e.options || []).filter(o => typeof o === "string" && o.trim());
    if (!options.length || (sensitive(e) && reopened)) return "";
    return `<div class="reply-opts${reopened ? " is-reopened" : ""}" data-entry="${esc(e.id)}">
      ${options.map(o => `<button type="button" class="reply-opt" data-opt="${esc(o)}">${esc(o)}</button>`).join("")}
      ${canDelegate(e) ? '<button type="button" class="reply-opt reply-delegate" data-opt="你结合上下文自行拍板并执行即可" title="由 Swag 选择方案并执行">你决定</button>' : ""}
      ${drawer ? "" : '<button type="button" class="reply-opt reply-custom-btn" data-custom-opt>其他回复</button>'}
      ${reopened ? `<button type="button" class="reply-reopen" data-reopen-opts="${esc(e.id)}">收起</button>` : ""}</div>`;
  }
  function heading(e) {
    const lock = sensitive(e);
    return `<div class="decision-title ${lock?"review":"decision"}"><svg viewBox="0 0 24 24" aria-hidden="true">${lock?
      '<path d="M12 3l8 3v6q0 6-8 9-8-3-8-9V6zM9 12l2 2 4-5"/>':
      '<path d="M5 5v6q0 7 7 7h7m-4-4 4 4-4 4M5 11q0-5 7-5h7m-4-4 4 4-4 4"/>'}</svg>${lock?"需要本人确认":"选择方案"}${e.approval?'<small>仅本次有效</small>':""}</div>`;
  }
  function syncText(s) {
    switch (s?.state) {
      case "pending": return "已保存在 Hub，等待远端同步";
      case "synced": return "Hub 与远端已同步";
      case "conflict": return "两端都改过，已保留两版 · " + s.conflicts.join("、");
      default: return "已保存在 Hub";
    }
  }
  const phaseNames = { restarting:"已请求重启", starting:"正在启动", started:"等待就绪", ready:"就绪", delivered:"已投递", failed:"启动失败", blocked:"等待确认", asleep:"休眠" };
  function phase(r, el, fallback) {
    const fmt = (d) => new Date(d).toLocaleString("zh-CN",{month:"numeric",day:"numeric",hour:"2-digit",minute:"2-digit"});
    el.closest(".d-title").title = [phaseNames[r.phase], r.oldest_queued_at && "最早排队 " + fmt(r.oldest_queued_at), r.last_delivered_at && "上次投递 " + fmt(r.last_delivered_at)].filter(Boolean).join(" · ");
    el.dataset.phase = r.phase || "";
    if (r.status === "working" || r.status === "dreaming" || r.handover) return fallback;
    return phaseNames[r.phase] || fallback;
  }
  const welcome = `<div class="hello">
    <div class="hello-orbit"><img src="/icon.svg" alt=""></div>
    <h3>今天想推进什么？</h3>
    <p>我会协调各台设备上的助手，跟进任务并汇总结果。</p>
    <div class="ideas">
      <button data-idea="整理我最近的任务，列出今天最需要处理的三件事和各自的下一步。">梳理今天的优先事项</button>
      <button data-idea="检查当前项目最近的改动，找出容易遗漏的测试和发布风险，先给我一份清单。">检查最近的代码改动</button>
      <button data-idea="每个工作日早上 9 点整理任务进展，重点说明需要我决策的事项。">安排每日进度简报</button>
    </div></div>`;
  function settingsIndex(form) {
    if (!form || form.querySelector(".section-index")) return;
    const nav = document.createElement("nav");
    nav.className = "section-index";
    nav.setAttribute("aria-label", "设置分区");
    const names = ["主助手","任务默认值","角色","设备","记忆","通知","其他"];
    const sections = [...form.querySelectorAll(":scope > section")];
    sections.forEach((section, i) => {
      const button = document.createElement("button");
      button.type = "button";
      button.textContent = names[i] || section.querySelector("h4")?.textContent;
      button.onclick = () => {
        section.tabIndex = -1;
        section.focus({preventScroll:true});
        section.scrollIntoView({block:"start"});
      };
      nav.append(button);
    });
    form.prepend(nav);
  }
  window.SwagUI = { settingsIndex, choices, heading, syncText, phase, sensitive, welcome };

  // Keep ⌘K for history search. Quick switch also works outside chat.
  const dialog = $("#switcher"), input = $("#switch-filter"), list = $("#switch-results");
  let ix = 0, visible = [];
  const go = (page) => () => { location.hash = "#/" + page; };
  function jumpTab(tab) {
    const click = () => $(`#auto-tabs [data-tab="${tab}"]`)?.click();
    if (location.hash === "#/auto") return click();
    window.addEventListener("hashchange", click, {once:true});
    go("auto")();
  }
  function paint() {
    const tasks = Array.from(document.querySelectorAll(".side-scroll .item")).filter(el => el.querySelector(".name")).map(el => [el.querySelector(".name").textContent, "会话", () => el.click()]);
    visible = [
      ["主对话","Swag",go("swag")],["待办与审批","自动化",()=>jumpTab("todos")],["定时任务","自动化",()=>jumpTab("timers")],
      ["记忆与同步","自动化",()=>jumpTab("memory")],["用量","自动化",()=>jumpTab("usage")],["告警与日志","自动化",()=>jumpTab("inbox")],
      ["好友协作","协作",()=>$("#nav-peers").click()],["新建助手","工作区",()=>$("#new-btn").click()],["设备与连接","工作区",go("devices")],["偏好设置","工作区",go("prefs")],...tasks
    ].filter(([name,group]) => (name+group).toLowerCase().includes(input.value.trim().toLowerCase()));
    ix = 0;
    list.replaceChildren(...visible.map(([name,group],i)=>{
      const el = document.createElement("button"), hint=document.createElement("small");
      el.type="button"; el.textContent=name; el.id="switch-"+i; el.setAttribute("role","option");
      hint.textContent=group; el.append(hint);
      el.onclick=()=>choose(i);
      return el;
    }));
    if (!visible.length) list.textContent = "没有匹配的页面或会话";
    select(0);
  }
  function choose(i) {
    if (!visible[i]) return;
    dialog.close();
    visible[i][2]();
  }
  function select(i) {
    input.removeAttribute("aria-activedescendant");
    if (!visible.length) return;
    ix=(i+visible.length)%visible.length;
    [...list.children].forEach((el,j)=>el.setAttribute("aria-selected",String(ix===j)));
    input.setAttribute("aria-activedescendant",list.children[ix].id);
    list.children[ix].scrollIntoView({block:"nearest"});
  }
  function open() {
    input.value=""; dialog.showModal(); paint(); input.focus();
  }
  $("#switch-open").onclick=open;
  input.oninput=paint;
  dialog.addEventListener("keydown",e=>{
    if(e.isComposing) return;
    if(e.key==="ArrowDown"||e.key==="ArrowUp"){e.preventDefault();input.focus();select(ix+(e.key==="ArrowDown"?1:-1));}
    if(e.key==="Enter" && e.target===input){e.preventDefault();choose(ix);}
  });
  dialog.addEventListener("click",e=>{if(e.target===dialog)dialog.close();});
  document.addEventListener("keydown",e=>{
    if ((e.metaKey||e.ctrlKey) && e.shiftKey && e.key.toLowerCase()==="k" && !$("dialog[open]") && !$("#app").hidden && !e.isComposing) {
      e.preventDefault();open();
    }
  });
  if(!/Mac|iPhone|iPad/.test(navigator.platform)) $("#switch-open kbd").textContent="Ctrl ⇧ K";
})();

// Compare the exact two revisions shown to the user. The server checks both again on save.
window.SwagUI.compareMemory = async function(path, api, esc, toast, reload) {
  const endpoint="/api/super/memory/conflict";
  const diff=await api(endpoint,{body:{path}});
  const dialog=document.createElement("dialog");
  dialog.className="memory-compare";
  dialog.setAttribute("aria-label","比较记忆版本");
  const side=(version,label,key)=>`<section><b>${label}</b><pre>${version.revision ? esc(version.text) : "此版本已删除文件"}</pre>
    <button type="button" class="btn" data-keep="${key}">${version.revision?"保留 "+label:"确认删除文件"}</button></section>`;
  dialog.innerHTML=`<header><strong>${esc(path)}</strong><button class="btn ghost" data-close>取消</button></header>
    <p>选择两端共同使用的版本。替换前会备份另一版。</p>
    <div>${side(diff.local,"Hub 版本","local")}${side(diff.remote,"远端版本","remote")}</div><p role="alert"></p>`;
  dialog.addEventListener("close",()=>dialog.remove(),{once:true});
  dialog.addEventListener("click",async ev=>{
    if(ev.target.closest("[data-close]"))return dialog.close();
    const button=ev.target.closest("[data-keep]");
    if(!button)return;
    const buttons=dialog.querySelectorAll("button");
    buttons.forEach(b=>b.disabled=true);
    try{
      const r=await api(endpoint,{resolveMemory:true,body:{path,choice:button.dataset.keep,local:diff.local.revision,remote:diff.remote.revision}});
      dialog.close();
      toast(window.SwagUI.syncText(r.sync));
      reload();
    } catch(err){
      dialog.querySelector('[role="alert"]').textContent=err.message;
      buttons.forEach(b=>b.disabled=false);
    }
  });
  document.body.append(dialog);
  dialog.showModal();
};
