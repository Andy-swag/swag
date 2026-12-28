(() => {
  "use strict";
  const order = new WeakMap(), lastHTML = new WeakMap();

  // Keep the selected session in its visible slot while reading. A machine or
  // origin filter starts a new ordering, as does leaving the session.
  function hold(list, rows, scope = "") {
    const prior = order.get(list);
    const key = r => r.key ?? r.id;
    const index = rows.findIndex(r => r.on);
    if (index >= 0 && prior?.scope === scope) {
      const slot = prior.keys.indexOf(key(rows[index]));
      if (slot >= 0 && slot !== index) {
        const [row] = rows.splice(index,1);
        rows.splice(Math.min(slot,rows.length),0,row);
      }
    }
    order.set(list, {scope,keys:rows.map(key)});
    return rows;
  }

  // Status frames and age labels change independently. Avoid rebuilding an
  // unchanged list, and retain keyboard focus and the archive disclosure.
  function paint(list, html) {
    if (lastHTML.get(list) === html) return;
    const focus = list.contains(document.activeElement) ? document.activeElement : null;
    const archive = list.querySelector("details.side-arch");
    list.innerHTML = html;
    lastHTML.set(list, html);
    if (archive?.open) {
      const next = list.querySelector("details.side-arch");
      if (next) next.open = true;
    }
    if (focus) {
      const key = ["href","data-act","data-co-filter"].find(k=>focus.hasAttribute(k));
      const next = key ? [...list.querySelectorAll("["+key+"]")].find(el=>el.getAttribute(key)===focus.getAttribute(key)) :
        focus.matches("summary") ? list.querySelector("summary") : null;
      next?.focus({preventScroll:true});
    }
  }
  function matches(w, agent, name = w.name) {
    return !!agent && agent.name === name && agent.pane_id === w.pane_id &&
      (!w.workspace_id || w.workspace_id === agent.workspace_id);
  }
  window.SwagList = {hold,paint,matches};
})();
