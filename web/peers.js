(() => {
  const MODE_LABEL = {
    notify: "仅留便签",
    advise: "只读咨询",
    propose: "方案提议",
  };

  const MODE_DESC = {
    notify: "不唤醒 Swag，仅记录为静态便签",
    advise: "只读分析并起草回复，严禁自动写操作",
    propose: "可提执行方案，仍须你明确批准",
  };

  let state = null;
  let inviteCard = null;
  let activeChatPeerId = null;
  let chatPage = null;
  let expandedSettingsId = null;
  let cardOpen = false;
  let busy = false;
  let prefillInvite = "";
  let statusBanner = null; // { tone: "ok"|"err", text: string }
  let bannerTimer = null;
  let lastChatSig = "";

  const $ = (sel, root = document) => root.querySelector(sel);

  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
    }[c]));
  }

  function fmtTime(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  async function api(method, path, body, extraHeaders) {
    const opts = {
      method,
      credentials: "same-origin",
      headers: Object.assign({}, extraHeaders || {}),
    };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    const resp = await fetch(path, opts);
    const raw = await resp.text();
    let data = {};
    try { data = raw ? JSON.parse(raw) : {}; } catch {}
    if (!resp.ok) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function showBanner(tone, text) {
    if (bannerTimer) { clearTimeout(bannerTimer); bannerTimer = null; }
    statusBanner = text ? { tone, text } : null;
    renderModal();
    if (tone === "ok" && text) {
      bannerTimer = setTimeout(() => {
        statusBanner = null;
        const b = $(".peer-banner", $("#peers-modal"));
        if (b) b.remove();
      }, 2600);
    }
  }

  async function copyText(text, okMsg) {
    try {
      await navigator.clipboard.writeText(text);
      showBanner("ok", okMsg || "已复制到剪贴板");
    } catch {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.style.position = "fixed";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      ta.remove();
      showBanner("ok", okMsg || "已复制到剪贴板");
    }
  }

  function updateSidebarBadge() {
    const sub = $("#nav-peers-sub");
    const badge = $("#nav-peers-badge");
    if (!sub || !badge || !state) return;
    const sum = state.summary || {};
    const pendingIn = sum.pending_incoming || 0;
    if (pendingIn > 0) {
      badge.textContent = String(pendingIn);
      badge.hidden = false;
      sub.textContent = `${pendingIn} 条好友申请待审批`;
      return;
    }
    badge.hidden = true;
    if (!state.enabled) {
      sub.textContent = "已全局暂停接收";
    } else if ((sum.active || 0) > 0) {
      sub.textContent = `${sum.active} 位好友 · ${sum.online || 0} 在线`;
    } else {
      sub.textContent = "点对点直连 · 兼容 Collie";
    }
  }

  async function refreshState(silent = false) {
    try {
      state = await api("GET", "/api/super/peers");
      updateSidebarBadge();
      const dlg = $("#peers-modal");
      if (dlg && dlg.open) {
        if (activeChatPeerId) {
          await loadChat(activeChatPeerId, true);
        } else if (!dlg.querySelector("input:focus, textarea:focus, select:focus")) {
          renderModal();
        }
      }
    } catch (err) {
      if (!silent) showBanner("err", err.message);
    }
  }

  async function loadInvite(reset = false) {
    try {
      inviteCard = await api("POST", "/api/super/peers/invite", { reset });
      if (reset) showBanner("ok", "已重置名片密钥，旧名片链接立即失效");
      renderModal();
    } catch (err) {
      showBanner("err", err.message);
    }
  }

  function renderChatMessagesHTML(msgs) {
    if (!msgs || msgs.length === 0) {
      return `<div class="peer-empty">暂无往来消息。你可以在下方直接发一条消息给对方的 Collie / Swag。</div>`;
    }
    return msgs.map((m) => `<div class="peer-msg ${m.direction === "out" ? "out" : "in"}"><div class="peer-msg-bubble">${m.subject && m.subject !== m.body ? `<div class="peer-msg-subj">${esc(m.subject)}</div>` : ""}<div class="peer-msg-body">${esc(m.body)}</div><div class="peer-msg-meta">${esc(m.kind)} · ${fmtTime(m.created_at)}${m.direction === "out" ? ` · ${m.status === "queued" ? "暂存待拉取" : "已送达"}` : ""}</div></div></div>`).join("");
  }

  async function loadChat(peerId, silent = false) {
    try {
      const nextPage = await api("GET", `/api/super/peers/${encodeURIComponent(peerId)}/messages?limit=60`);
      const msgs = nextPage?.messages || [];
      const sig = msgs.map((m) => `${m.msg_id}:${m.status}`).join("|");
      const switching = activeChatPeerId !== peerId;
      chatPage = nextPage;
      activeChatPeerId = peerId;
      const dlg = $("#peers-modal");
      const list = !switching && dlg?.open ? $(".peer-chat-list", dlg) : null;
      if (list) {
        if (sig !== lastChatSig) {
          const nearBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 60;
          list.innerHTML = renderChatMessagesHTML(msgs);
          lastChatSig = sig;
          if (nearBottom) list.scrollTop = list.scrollHeight;
        }
        return;
      }
      lastChatSig = sig;
      renderModal();
      requestAnimationFrame(() => {
        const l = $(".peer-chat-list", $("#peers-modal"));
        if (l) l.scrollTop = l.scrollHeight;
      });
    } catch (err) {
      if (!silent) showBanner("err", err.message);
    }
  }

  function statusBadgeHTML(p) {
    if (p.status === "pending_outgoing") return `<span class="peer-pill warn">等待对方审批</span>`;
    if (p.status === "paused") return `<span class="peer-pill muted">已暂停接收</span>`;
    if (p.status === "revoked_by_peer") return `<span class="peer-pill danger">对方已解绑</span>`;
    if (p.link_mode === "pull_server" || p.link_mode === "pull_client") {
      return p.pull_online
        ? `<span class="peer-pill ok">Pull 在线</span>`
        : `<span class="peer-pill muted">Pull 离线${p.outbox_pending ? ` · ${p.outbox_pending} 暂存` : ""}</span>`;
    }
    return `<span class="peer-pill ok">直连</span>`;
  }

  function renderMainView() {
    const peers = (state && state.peers) || [];
    const pendingIn = peers.filter((p) => p.status === "pending_incoming");
    const others = peers.filter((p) => p.status !== "pending_incoming");
    const blocklist = (state && state.blocklist) || [];

    const bannerHTML = statusBanner
      ? `<div class="peer-banner ${statusBanner.tone === "err" ? "err" : "ok"}"><span>${esc(statusBanner.text)}</span><button type="button" class="peer-link-btn" data-act="dismiss-banner">关闭</button></div>`
      : "";

    const pendingHTML = pendingIn.length === 0 ? "" : `
      <section class="peer-sec peer-pending-sec">
        <h3>待审批好友申请（${pendingIn.length}）</h3>
        ${pendingIn.map((p) => `
          <div class="peer-card pending">
            <div class="peer-card-top">
              <div>
                <div class="peer-name">${esc(p.name)} <span class="peer-pill warn">${p.link_mode === "pull_server" ? "NAT 拉取" : "直连"}</span></div>
                ${p.note ? `<div class="peer-note">${esc(p.note)}</div>` : ""}
              </div>
              <div class="peer-actions">
                <select class="peer-select" data-approve-mode="${esc(p.id)}" title="接待级别">
                  <option value="notify">仅留便签</option>
                  <option value="advise" selected>只读咨询</option>
                  <option value="propose">方案提议</option>
                </select>
                <button type="button" class="btn primary sm" data-act="approve" data-id="${esc(p.id)}">通过</button>
                <button type="button" class="btn sm" data-act="reject" data-id="${esc(p.id)}">拒绝</button>
                <button type="button" class="btn danger sm" data-act="reject-block" data-id="${esc(p.id)}">拉黑</button>
              </div>
            </div>
          </div>
        `).join("")}
      </section>
    `;

    const cardHTML = `
      <section class="peer-sec peer-card-box">
        <div class="peer-sec-head">
          <div>
            <h3>我的好友名片</h3>
            <div class="peer-sub">分享给用 Collie 或 Swag 的同事，对方添加后需你点击「通过」才建立连接</div>
          </div>
          <button type="button" class="btn sm" data-act="toggle-card">${cardOpen ? "收起名片" : "查看 / 复制名片"}</button>
        </div>
        ${cardOpen ? `
          <div class="peer-card-body">
            <div class="peer-form-row">
              <label>我的展示名<input type="text" id="peer-self-name" value="${esc(state?.hub_name || "")}" maxlength="40"></label>
              <label>一句话简介<input type="text" id="peer-self-bio" value="${esc(state?.hub_bio || "")}" maxlength="120" placeholder="例如：后端开发与基础设施协作"></label>
              <button type="button" class="btn sm" data-act="save-profile">保存资料</button>
            </div>
            ${inviteCard ? `
              <div class="peer-code-box">
                <div class="peer-code-line"><span>名片链接</span><code>${esc(inviteCard.join_url)}</code></div>
                <div class="peer-code-actions">
                  <button type="button" class="btn primary sm" data-act="copy-join">复制名片链接</button>
                  <button type="button" class="btn sm" data-act="copy-code">复制 Collie 邀请码</button>
                  <button type="button" class="btn sm" data-act="reset-card">重置密钥</button>
                </div>
              </div>
            ` : `<div class="peer-sub">正在生成名片…</div>`}
          </div>
        ` : ""}
      </section>
    `;

    const addHTML = `
      <section class="peer-sec">
        <h3>添加同事的 Collie / Swag</h3>
        <form class="peer-add-form" id="peer-pair-form">
          <input type="text" id="peer-pair-input" value="${esc(prefillInvite)}" placeholder="粘贴对方的 /join/# 名片链接或 collie-peer://v2/... 邀请码" required>
          <select id="peer-pair-mode" class="peer-select" title="默认接待级别">
            <option value="advise" selected>只读咨询</option>
            <option value="notify">仅留便签</option>
            <option value="propose">方案提议</option>
          </select>
          <button type="submit" class="btn primary sm" ${busy ? "disabled" : ""}>发送申请</button>
        </form>
      </section>
    `;

    const listHTML = `
      <section class="peer-sec">
        <div class="peer-sec-head">
          <h3>好友列表（${others.length}）</h3>
          <span class="peer-sub">默认严守隐私边界：未经你确认，Swag 不会向好友自动外发任何消息</span>
        </div>
        ${others.length === 0 ? `<div class="peer-empty">还没有已配对的好友。复制你的名片发给同事，或直接粘贴同事的 Collie 名片链接添加。</div>` : others.map((p) => {
          const isExp = expandedSettingsId === p.id;
          return `
            <div class="peer-card">
              <div class="peer-card-top">
                <div class="peer-meta">
                  <div class="peer-name">
                    ${esc(p.name)}
                    ${statusBadgeHTML(p)}
                    <span class="peer-pill mode">${esc(MODE_LABEL[p.mode] || p.mode)}</span>
                    ${p.auto_approve_send
                      ? `<span class="peer-pill warn" title="已手动开启免确认直发">免确认直发</span>`
                      : `<span class="peer-pill shield" title="Swag 拟回复必须经你点击确认">发信需你确认</span>`}
                  </div>
                  ${p.note ? `<div class="peer-note">${esc(p.note)}</div>` : ""}
                </div>
                <div class="peer-actions">
                  ${p.status === "active" ? `<button type="button" class="btn primary sm" data-act="open-chat" data-id="${esc(p.id)}">对话</button>` : ""}
                  ${p.status === "active" ? `<button type="button" class="btn sm" data-act="ping" data-id="${esc(p.id)}">测速</button>` : ""}
                  <button type="button" class="btn sm" data-act="toggle-settings" data-id="${esc(p.id)}">${isExp ? "收起" : "权限与设置"}</button>
                </div>
              </div>
              ${isExp ? `
                <div class="peer-drawer">
                  <div class="peer-drawer-row">
                    <span>接待级别（收到对方来信时 Swag 的权限）</span>
                    <select class="peer-select" data-act="set-mode" data-id="${esc(p.id)}">
                      ${["notify", "advise", "propose"].map((m) => `<option value="${m}" ${p.mode === m ? "selected" : ""}>${MODE_LABEL[m]} — ${MODE_DESC[m]}</option>`).join("")}
                    </select>
                  </div>
                  <div class="peer-drawer-row">
                    <span>本地备注（仅自己可见，可写对该好友的隐私边界提醒）</span>
                    <div class="peer-note-edit">
                      <input type="text" data-note-input="${esc(p.id)}" value="${esc(p.note || "")}" maxlength="200" placeholder="例如：仅同步项目接口进度，勿透露内部排期">
                      <button type="button" class="btn sm" data-act="save-note" data-id="${esc(p.id)}">保存</button>
                    </div>
                  </div>
                  <div class="peer-drawer-row">
                    <div>
                      <div>发信免确认（仅限网页端由主人手动开关）</div>
                      <div class="peer-sub">关闭时，Swag 每次拟向对方回信都必须弹出审批卡片，等你逐条过目点击确认后才发出</div>
                    </div>
                    <label class="peer-switch">
                      <input type="checkbox" data-act="toggle-auto" data-id="${esc(p.id)}" ${p.auto_approve_send ? "checked" : ""}>
                      <span>${p.auto_approve_send ? "已开启" : "已关闭（推荐）"}</span>
                    </label>
                  </div>
                  <div class="peer-drawer-foot">
                    ${p.status === "active" || p.status === "paused" ? `
                      <button type="button" class="btn sm" data-act="toggle-pause" data-id="${esc(p.id)}" data-next="${p.status === "paused" ? "active" : "paused"}">${p.status === "paused" ? "恢复接收" : "暂停接收"}</button>
                    ` : ""}
                    <button type="button" class="btn danger sm" data-act="revoke" data-id="${esc(p.id)}">解除好友</button>
                    <button type="button" class="btn danger sm" data-act="revoke-block" data-id="${esc(p.id)}">解绑并拉黑</button>
                  </div>
                </div>
              ` : ""}
            </div>
          `;
        }).join("")}
      </section>
    `;

    const blockHTML = blocklist.length === 0 ? "" : `
      <section class="peer-sec">
        <h3>黑名单（${blocklist.length}）</h3>
        <div class="peer-block-list">
          ${blocklist.map((b) => `
            <div class="peer-block-item">
              <span>${esc(b.name || b.hub_id)} <code>${esc(b.hub_id)}</code></span>
              <button type="button" class="btn sm" data-act="unblock" data-hub="${esc(b.hub_id)}">解除拉黑</button>
            </div>
          `).join("")}
        </div>
      </section>
    `;

    return `
      <div class="peers-shell">
        <header class="peers-head">
          <div>
            <h2>好友协作 · Pals</h2>
            <div class="peer-sub">零中继 P2P 直连，原生兼容同事的 Collie v0.5+ / Swag</div>
          </div>
          <div class="peers-head-right">
            <label class="peer-switch" title="全局接收总开关">
              <input type="checkbox" data-act="toggle-global" ${state?.enabled !== false ? "checked" : ""}>
              <span>${state?.enabled !== false ? "接收已开" : "全局暂停"}</span>
            </label>
            <button type="button" class="icon-btn" data-act="close" title="关闭"><svg viewBox="0 0 24 24"><path d="M6 6l12 12M18 6L6 18"/></svg></button>
          </div>
        </header>
        <div class="peers-body">
          ${bannerHTML}
          ${pendingHTML}
          ${addHTML}
          ${cardHTML}
          ${listHTML}
          ${blockHTML}
        </div>
      </div>
    `;
  }

  function renderChatView() {
    const p = chatPage?.peer || ((state?.peers || []).find((x) => x.id === activeChatPeerId));
    const msgs = chatPage?.messages || [];
    const bannerHTML = statusBanner
      ? `<div class="peer-banner ${statusBanner.tone === "err" ? "err" : "ok"}"><span>${esc(statusBanner.text)}</span><button type="button" class="peer-link-btn" data-act="dismiss-banner">关闭</button></div>`
      : "";
    return `
      <div class="peers-shell peer-chat-shell">
        <header class="peers-head">
          <div class="peer-chat-head-left">
            <button type="button" class="btn sm" data-act="back-list">← 列表</button>
            <div>
              <h2>${esc(p?.name || activeChatPeerId)}</h2>
              <div class="peer-sub">${esc(MODE_LABEL[p?.mode] || "只读咨询")} · ${p?.auto_approve_send ? "免确认直发" : "AI 回信需你确认"}</div>
            </div>
          </div>
          <div class="peers-head-right">
            <button type="button" class="btn sm" data-act="reload-chat">刷新</button>
            <button type="button" class="icon-btn" data-act="close" title="关闭"><svg viewBox="0 0 24 24"><path d="M6 6l12 12M18 6L6 18"/></svg></button>
          </div>
        </header>
        ${bannerHTML}
        <div class="peer-chat-list">${renderChatMessagesHTML(msgs)}</div>
        <form class="peer-chat-compose" id="peer-chat-form">
          <textarea id="peer-chat-input" rows="2" placeholder="直接给 ${esc(p?.name || "好友")} 发消息（Cmd/Ctrl+Enter 发送；自动扫描拦截密钥/Token 泄露）"></textarea>
          <button type="submit" class="btn primary" ${busy ? "disabled" : ""}>发送</button>
        </form>
      </div>
    `;
  }

  function renderModal() {
    const dlg = $("#peers-modal");
    if (!dlg) return;
    dlg.innerHTML = activeChatPeerId ? renderChatView() : renderMainView();
  }

  async function openModal() {
    const dlg = $("#peers-modal");
    if (!dlg) return;
    statusBanner = null;
    if (!dlg.open) dlg.showModal();
    renderModal();
    await refreshState(false);
    if (cardOpen && !inviteCard) await loadInvite(false);
  }

  function bindEvents() {
    const navBtn = $("#nav-peers");
    if (navBtn) {
      navBtn.addEventListener("click", () => {
        activeChatPeerId = null;
        openModal();
      });
    }
    const dlg = $("#peers-modal");
    if (!dlg) return;

    dlg.addEventListener("click", async (e) => {
      if (e.target === dlg) { dlg.close(); return; }
      const el = e.target.closest("[data-act]");
      if (!el) return;
      const act = el.dataset.act;
      const id = el.dataset.id;

      try {
        if (act === "close") { dlg.close(); return; }
        if (act === "dismiss-banner") { showBanner(null, ""); return; }
        if (act === "back-list") { activeChatPeerId = null; statusBanner = null; renderModal(); return; }
        if (act === "reload-chat" && activeChatPeerId) { await loadChat(activeChatPeerId); return; }
        if (act === "toggle-card") {
          cardOpen = !cardOpen;
          renderModal();
          if (cardOpen && !inviteCard) await loadInvite(false);
          return;
        }
        if (act === "copy-join" && inviteCard) { await copyText(inviteCard.join_url, "已复制名片链接"); return; }
        if (act === "copy-code" && inviteCard) { await copyText(inviteCard.invite_code, "已复制 Collie 兼容邀请码"); return; }
        if (act === "reset-card") {
          if (!confirm("重置名片密钥后，之前发出的名片链接将失效（已通过的好友不受影响）。确定重置？")) return;
          await loadInvite(true);
          return;
        }
        if (act === "save-profile") {
          const hub_name = $("#peer-self-name")?.value || "";
          const bio = $("#peer-self-bio")?.value || "";
          await api("POST", "/api/super/peers/settings", { hub_name, bio });
          await refreshState(false);
          await loadInvite(false);
          showBanner("ok", "名片资料已更新");
          return;
        }
        if (act === "approve" && id) {
          const mode = $(`[data-approve-mode="${CSS.escape(id)}"]`, dlg)?.value || "advise";
          await api("POST", `/api/super/peers/${encodeURIComponent(id)}/approve`, { mode });
          showBanner("ok", "已通过好友申请并建立连接");
          await refreshState(false);
          return;
        }
        if ((act === "reject" || act === "reject-block") && id) {
          await api("POST", `/api/super/peers/${encodeURIComponent(id)}/reject`, { block: act === "reject-block" });
          showBanner("ok", act === "reject-block" ? "已拒绝并加入黑名单" : "已拒绝该好友申请");
          await refreshState(false);
          return;
        }
        if (act === "open-chat" && id) {
          statusBanner = null;
          await loadChat(id);
          return;
        }
        if (act === "ping" && id) {
          const res = await api("POST", `/api/super/peers/${encodeURIComponent(id)}/ping`);
          if (res.ok) {
            showBanner("ok", res.latency_ms !== undefined ? `连通正常（${res.latency_ms} ms · ${res.addr || res.link_mode}）` : "Pull 通道在线");
          } else {
            showBanner("err", res.error || "对方当前离线");
          }
          await refreshState(true);
          return;
        }
        if (act === "toggle-settings" && id) {
          expandedSettingsId = expandedSettingsId === id ? null : id;
          renderModal();
          return;
        }
        if (act === "save-note" && id) {
          const note = $(`[data-note-input="${CSS.escape(id)}"]`, dlg)?.value || "";
          await api("PATCH", `/api/super/peers/${encodeURIComponent(id)}`, { note });
          showBanner("ok", "本地备注已保存");
          await refreshState(true);
          return;
        }
        if (act === "toggle-pause" && id) {
          const next = el.dataset.next;
          await api("PATCH", `/api/super/peers/${encodeURIComponent(id)}`, { status: next });
          showBanner("ok", next === "paused" ? "已暂停接收该好友来信" : "已恢复接收该好友来信");
          await refreshState(true);
          return;
        }
        if ((act === "revoke" || act === "revoke-block") && id) {
          const msg = act === "revoke-block"
            ? "确定解除该好友并加入黑名单吗？令牌将立即失效。"
            : "确定解除该好友连接吗？双方令牌将立即作废。";
          if (!confirm(msg)) return;
          const q = act === "revoke-block" ? "?block=1" : "";
          await api("DELETE", `/api/super/peers/${encodeURIComponent(id)}${q}`);
          expandedSettingsId = null;
          showBanner("ok", act === "revoke-block" ? "已解绑并拉黑" : "已解除好友连接");
          await refreshState(true);
          return;
        }
        if (act === "unblock" && el.dataset.hub) {
          await api("DELETE", `/api/super/peers/blocklist/${encodeURIComponent(el.dataset.hub)}`);
          showBanner("ok", "已移出黑名单");
          await refreshState(true);
        }
      } catch (err) {
        showBanner("err", err.message);
      }
    });

    dlg.addEventListener("change", async (e) => {
      const el = e.target;
      const act = el?.dataset?.act;
      const id = el?.dataset?.id;
      try {
        if (act === "toggle-global") {
          await api("POST", "/api/super/peers/settings", { enabled: !!el.checked });
          showBanner("ok", el.checked ? "已开启接收好友来信" : "已全局暂停接收好友来信");
          await refreshState(true);
        } else if (act === "set-mode" && id) {
          await api("PATCH", `/api/super/peers/${encodeURIComponent(id)}`, { mode: el.value });
          showBanner("ok", `已切换接待级别为：${MODE_LABEL[el.value] || el.value}`);
          await refreshState(true);
        } else if (act === "toggle-auto" && id) {
          const want = !!el.checked;
          if (want && !confirm("开启「免确认直发」后，Swag 在遵守隐私红线与 5 分钟 12 次频控的前提下，无需每次弹窗即可向该好友回信。确定开启？")) {
            el.checked = false;
            return;
          }
          await api("PATCH", `/api/super/peers/${encodeURIComponent(id)}`, { auto_approve_send: want }, {
            "X-Swag-Peer-UI": "toggle-auto-approve",
          });
          showBanner("ok", want ? "已开启免确认直发（可随时关闭）" : "已恢复为「每条外发需你确认」");
          await refreshState(true);
        }
      } catch (err) {
        showBanner("err", err.message);
        await refreshState(true);
      }
    });

    dlg.addEventListener("submit", async (e) => {
      if (e.target.id === "peer-pair-form") {
        e.preventDefault();
        const invite_code = ($("#peer-pair-input", dlg)?.value || "").trim();
        const mode = $("#peer-pair-mode", dlg)?.value || "advise";
        if (!invite_code) return;
        busy = true;
        renderModal();
        try {
          const res = await api("POST", "/api/super/peers/pair", { invite_code, mode });
          prefillInvite = "";
          showBanner("ok", res.pending ? `已向「${res.peer?.name || "对方"}」发出好友申请，等待对方通过` : `已与「${res.peer?.name || "对方"}」建立连接`);
          await refreshState(true);
        } catch (err) {
          showBanner("err", err.message);
        } finally {
          busy = false;
          renderModal();
        }
      } else if (e.target.id === "peer-chat-form" && activeChatPeerId) {
        e.preventDefault();
        const inp = $("#peer-chat-input", dlg);
        const body = (inp?.value || "").trim();
        if (!body) return;
        busy = true;
        const submitBtn = $("#peer-chat-form button[type='submit']", dlg);
        if (submitBtn) submitBtn.disabled = true;
        try {
          await api("POST", `/api/super/peers/${encodeURIComponent(activeChatPeerId)}/send`, {
            body,
            kind: "ask",
            confirm: true,
          }, { "X-Swag-Peer-UI": "human-send" });
          if (inp) inp.value = "";
          await loadChat(activeChatPeerId, true);
          const l = $(".peer-chat-list", dlg);
          if (l) l.scrollTop = l.scrollHeight;
        } catch (err) {
          showBanner("err", err.message);
        } finally {
          busy = false;
          if (submitBtn) submitBtn.disabled = false;
        }
      }
    });

    dlg.addEventListener("keydown", (e) => {
      if (e.target?.id === "peer-chat-input" && (e.metaKey || e.ctrlKey) && e.key === "Enter") {
        e.preventDefault();
        $("#peer-chat-form", dlg)?.requestSubmit();
      }
    });
  }

  function checkInviteInURL() {
    try {
      const qs = new URLSearchParams(location.search);
      const raw = qs.get("peer_invite");
      if (raw) {
        prefillInvite = raw;
        qs.delete("peer_invite");
        const cleanURL = location.pathname + (qs.toString() ? "?" + qs.toString() : "") + location.hash;
        history.replaceState(null, "", cleanURL);
        setTimeout(() => {
          if (!$("#app")?.hidden) openModal();
        }, 450);
      }
    } catch {}
  }

  document.addEventListener("DOMContentLoaded", () => {
    bindEvents();
    checkInviteInURL();
    setTimeout(() => {
      if (!$("#app")?.hidden) refreshState(true);
    }, 900);
    setInterval(() => {
      if (document.hidden || $("#app")?.hidden) return;
      const dlg = $("#peers-modal");
      if (dlg?.open && activeChatPeerId) {
        loadChat(activeChatPeerId, true);
      }
    }, 3000);
    setInterval(() => {
      if (!document.hidden && !$("#app")?.hidden) refreshState(true);
    }, 15000);
  });
})();
