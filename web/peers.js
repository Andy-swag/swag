(() => {
  const MODE_LABEL = {
    notify: "仅留便签",
    advise: "只读咨询",
    propose: "方案提议",
  };
  const MODE_DESC = {
    notify: "不唤醒 Swag，仅记录为静态便签（0% AI 暴露）",
    advise: "只读分析并起草回复，严禁自动写操作",
    propose: "可提执行方案，仍须你明确批准",
  };
  const KIND_LABEL = {
    ask: "提问",
    reply: "回复",
    fyi: "同步",
    assist: "协助",
    handoff: "交接",
    ack: "已读",
  };
  const SCOPE_PRESETS = [
    { label: "产线通知", text: "pipeline = 收到产线通知。" },
    { label: "排期确认", text: "schedule = 已收到排期，稍后确认。" },
    { label: "问候", text: "hello = 你好！" },
  ];

  function scopeError(scope) {
    if (!scope.trim()) return "请至少填写一条固定回复。";
    if (Array.from(scope).length > 400) return "固定回复规则合计不能超过 400 字。";
    const topics = new Set();
    for (const [idx, line] of scope.split("\n").entries()) {
      if (!line.trim()) continue;
      const match = line.trim().match(/^([a-z0-9][a-z0-9_-]{0,63})\s*=(.+)$/);
      if (!match || !match[2].trim()) return `第 ${idx + 1} 行请填写「话题 ID = 固定回复原文」。话题 ID 限 1–64 位小写字母、数字、下划线和短横线，首位为字母或数字。`;
      if (topics.has(match[1])) return `第 ${idx + 1} 行的话题 ID 重复，每个话题只能设置一条回复。`;
      topics.add(match[1]);
    }
    return "";
  }

  function fixedRepliesActive(p) {
    return p?.auto_approve_send && p.status === "active" && p.mode !== "notify" && !scopeError(p.sync_scope || "");
  }

  let state = null;
  let inviteCard = null;
  let qrBust = Date.now();
  let activeTab = "friends"; // friends | card | add
  let activeChatPeerId = null;
  let chatPage = null;
  let chatMsgs = [];
  let chatHasMore = false;
  let chatNextBefore = "";
  let chatKind = "ask";
  let loadingOlder = false;
  let expandedSettingsId = null;
  let renamingPeerId = null;
  let expandedLongMsgs = new Set();
  let busy = false;
  let prefillInvite = "";
  let statusBanner = null;
  let bannerTimer = null;
  let lastChatSig = "";

  const $ = (sel, root = document) => root.querySelector(sel);

  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
    }[c]));
  }

  function loadSeenMap() {
    try { return JSON.parse(localStorage.getItem("swag.peerSeen") || "{}"); } catch { return {}; }
  }
  function saveSeenMap(m) {
    try { localStorage.setItem("swag.peerSeen", JSON.stringify(m)); } catch {}
  }
  function markPeerSeen(peerId, tsUnix) {
    if (!peerId) return;
    const m = loadSeenMap();
    m[peerId] = Math.max(m[peerId] || 0, tsUnix || Math.floor(Date.now() / 1000));
    saveSeenMap(m);
  }
  function isPeerUnread(p) {
    if (!p || !p.last_active_at || p.status !== "active") return false;
    const ts = Math.floor(new Date(p.last_active_at).getTime() / 1000);
    if (!ts) return false;
    const seen = loadSeenMap()[p.id] || 0;
    return ts > seen && (p.today_count || 0) > 0;
  }

  function fmtTimeOnly(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    const pad = (n) => String(n).padStart(2, "0");
    return `${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  function fmtDateGroup(iso) {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return "";
    const now = new Date();
    const startOf = (x) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
    const diffDays = Math.round((startOf(now) - startOf(d)) / 86400000);
    if (diffDays === 0) return "今天";
    if (diffDays === 1) return "昨天";
    if (d.getFullYear() === now.getFullYear()) return `${d.getMonth() + 1}月${d.getDate()}日`;
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
  }

  function avatarHTML(p, size = "md") {
    const name = (p?.name || "?").trim();
    const initial = Array.from(name)[0]?.toUpperCase() || "?";
    const online = p?.status === "active" && (p.link_mode === "direct" || p.pull_online);
    const dot = `<span class="peer-av-dot ${online ? "on" : (p?.status === "paused" ? "paused" : "")}"></span>`;
    if (p?.avatar && /^data:image\/(?:png|jpeg|webp);base64,/i.test(p.avatar)) {
      return `<span class="peer-av ${size}"><img src="${esc(p.avatar)}" alt="${esc(name)}">${dot}</span>`;
    }
    let hash = 0;
    for (let i = 0; i < name.length; i++) hash = ((hash << 5) - hash + name.charCodeAt(i)) | 0;
    const hue = Math.abs(hash) % 360;
    return `<span class="peer-av ${size}" style="--av-h:${hue}"><span class="peer-av-mono">${esc(initial)}</span>${dot}</span>`;
  }

  // Safe, XSS-proof Markdown renderer for peer correspondence bubbles.
  function renderPeerMarkdown(raw) {
    const text = String(raw ?? "");
    const blocks = [];
    let masked = text.replace(/```([a-zA-Z0-9_-]*)\n([\s\S]*?)```/g, (_, lang, code) => {
      const idx = blocks.length;
      blocks.push(`<pre class="peer-md-pre"><code>${esc(code.replace(/\n$/, ""))}</code></pre>`);
      return `\x00BLK${idx}\x00`;
    });
    const inlineCodes = [];
    masked = masked.replace(/`([^`\n]+)`/g, (_, code) => {
      const idx = inlineCodes.length;
      inlineCodes.push(`<code class="peer-md-code">${esc(code)}</code>`);
      return `\x00IC${idx}\x00`;
    });
    let html = esc(masked);
    html = html.replace(/\[([^\]]{1,80})\]\((https?:\/\/[^\s)]+)\)/g, '<a class="peer-md-a" href="$2" target="_blank" rel="noopener noreferrer">$1</a>');
    html = html.replace(/(^|[\s(（])(https?:\/\/[^\s<>)）]+)/g, '$1<a class="peer-md-a" href="$2" target="_blank" rel="noopener noreferrer">$2</a>');
    html = html.replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>");
    html = html.replace(/(^|[^\w])\*([^*\n]+)\*(?!\w)/g, "$1<em>$2</em>");
    html = html.replace(/^\s*[-•]\s+(.+)$/gm, '<div class="peer-md-li">• $1</div>');
    html = html.replace(/\x00IC(\d+)\x00/g, (_, i) => inlineCodes[Number(i)] || "");
    html = html.replace(/\x00BLK(\d+)\x00/g, (_, i) => blocks[Number(i)] || "");
    return html;
  }

  function isLongBody(body) {
    const s = String(body ?? "");
    return s.length > 420 || s.split("\n").length > 10;
  }

  // Client-side invite preview decoder (supports Collie / Swag v2 & v1 formats).
  function parseInvitePreview(raw) {
    const s = String(raw || "").trim();
    if (!s) return null;
    try {
      let token = "";
      let isV2 = false;
      const mDirect = s.match(/(?:collie|swag)-peer:\/\/(v[12])\/([A-Za-z0-9_-]{16,}=*)/);
      const mJoin = s.match(/\/join\/?#([^\s]+)/i);
      if (mDirect) {
        isV2 = mDirect[1] === "v2";
        token = mDirect[2];
      } else if (mJoin) {
        const frag = decodeURIComponent(mJoin[1]).replace(/^[#/]+/, "");
        if (frag.startsWith("2.")) { isV2 = true; token = frag.slice(2); }
        else { token = frag; }
      } else if (s.startsWith("2.") && s.length > 18) {
        isV2 = true;
        token = s.slice(2);
      } else {
        return null;
      }
      const b64 = token.replace(/-/g, "+").replace(/_/g, "/");
      const pad = b64.length % 4 ? "=".repeat(4 - (b64.length % 4)) : "";
      const bin = atob(b64 + pad);
      const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
      const obj = JSON.parse(new TextDecoder().decode(bytes));
      if (isV2) {
        return { name: obj.n || "好友的 Hub", bio: obj.b || "", hub_id: obj.h || "", addrs: obj.a || [] };
      }
      return { name: obj.hub_name || "好友的 Hub", bio: obj.bio || "", hub_id: obj.hub_id || "", addrs: obj.addrs || [] };
    } catch {
      return null;
    }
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
    if (!resp.ok) throw new Error(data.error || `HTTP ${resp.status}`);
    return data;
  }

  function showBanner(tone, text) {
    if (bannerTimer) { clearTimeout(bannerTimer); bannerTimer = null; }
    statusBanner = text ? { tone, text } : null;
    const dlg = $("#peers-modal");
    if (dlg?.open) {
      const existing = $(".peer-banner-slot", dlg);
      if (existing) {
        existing.innerHTML = bannerHTML();
      } else {
        renderModal();
      }
    }
    if (tone === "ok" && text) {
      bannerTimer = setTimeout(() => {
        statusBanner = null;
        const slot = $(".peer-banner-slot", $("#peers-modal"));
        if (slot) slot.innerHTML = "";
      }, 2600);
    }
  }

  function bannerHTML() {
    if (!statusBanner) return "";
    return `<div class="peer-banner ${statusBanner.tone === "err" ? "err" : "ok"}"><span>${esc(statusBanner.text)}</span><button type="button" class="peer-link-btn" data-act="dismiss-banner">关闭</button></div>`;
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

  // Hand off to Swag main chat composer so Router drafts a context-aware, approval-gated reply.
  function composeWithSwag(peer, latestIncoming) {
    const dlg = $("#peers-modal");
    if (dlg?.open) dlg.close();
    if (location.hash !== "#/swag") location.hash = "#/swag";
    setTimeout(() => {
      const inp = $("#super-input");
      if (!inp) return;
      const name = peer?.name || peer?.id || "好友";
      const snippet = latestIncoming?.body ? `（对方刚说：「${latestIncoming.body.slice(0, 80)}${latestIncoming.body.length > 80 ? "…" : ""}」）` : "";
      inp.value = `请帮我结合上下文给好友「${name}」(${peer?.id || ""}) 拟一条回复${snippet}，先展示正文让我审批确认后再发：`;
      inp.focus();
      inp.dispatchEvent(new Event("input", { bubbles: true }));
    }, 120);
  }

  function updateSidebarBadge() {
    const sub = $("#nav-peers-sub");
    const badge = $("#nav-peers-badge");
    if (!sub || !badge || !state) return;
    const sum = state.summary || {};
    const pendingIn = sum.pending_incoming || 0;
    const unreadPeers = (state.peers || []).filter((p) => !fixedRepliesActive(p) && isPeerUnread(p)).length;
    if (pendingIn > 0) {
      badge.textContent = String(pendingIn);
      badge.hidden = false;
      sub.textContent = `${pendingIn} 条好友申请待审批`;
      return;
    }
    if (unreadPeers > 0) {
      badge.textContent = String(unreadPeers);
      badge.hidden = false;
      sub.textContent = `${unreadPeers} 位好友有新消息`;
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
      if (dlg?.open) {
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
      qrBust = Date.now();
      if (reset) showBanner("ok", "已重置名片密钥，旧名片链接与二维码立即失效");
      renderModal();
    } catch (err) {
      showBanner("err", err.message);
    }
  }

  function renderChatMessagesHTML(msgs) {
    if (!msgs || msgs.length === 0) {
      return `<div class="peer-empty">暂无往来消息。你可以在下方直接发消息，或点右上角「Swag 拟稿」由你的 Agent 结合上下文起草。</div>`;
    }
    let out = "";
    if (chatHasMore) {
      out += `<div class="peer-load-more"><button type="button" class="btn sm" data-act="load-older" ${loadingOlder ? "disabled" : ""}>${loadingOlder ? "加载中…" : "↑ 加载更早消息"}</button></div>`;
    }
    let lastDate = "";
    for (const m of msgs) {
      const dg = fmtDateGroup(m.created_at);
      if (dg && dg !== lastDate) {
        out += `<div class="peer-date-sep"><span>${esc(dg)}</span></div>`;
        lastDate = dg;
      }
      const isLong = isLongBody(m.body);
      const isExp = expandedLongMsgs.has(m.msg_id);
      const showSubj = m.subject && m.subject !== m.body && !m.body.startsWith(m.subject) && !m.subject.startsWith("Re: ");
      const deliveryTxt = m.direction === "out"
        ? (m.status === "queued" ? " · 暂存待拉取" : (m.status === "expired" ? " · 已过期" : " · 已送达"))
        : "";
      const topic = m.direction === "in" && m.topic_id
        ? ` · <button type="button" class="peer-link-btn" data-act="copy-topic" data-topic="${esc(m.topic_id)}" title="复制话题 ID：${esc(m.topic_id)}">话题 ${esc(m.topic_id.length > 18 ? m.topic_id.slice(0, 15) + "…" : m.topic_id)}</button>`
        : "";
      out += `<div class="peer-msg ${m.direction === "out" ? "out" : "in"}">`
        + `<div class="peer-msg-bubble">`
        + (showSubj ? `<div class="peer-msg-subj">${esc(m.subject)}</div>` : "")
        + `<div class="peer-msg-body${isLong && !isExp ? " folded" : ""}">${renderPeerMarkdown(m.body)}</div>`
        + (isLong ? `<button type="button" class="peer-fold-btn" data-act="toggle-fold" data-msg="${esc(m.msg_id)}">${isExp ? "收起" : "展开全文"}</button>` : "")
        + `<div class="peer-msg-meta">${esc(KIND_LABEL[m.kind] || m.kind)} · ${fmtTimeOnly(m.created_at)}${deliveryTxt}${topic}</div>`
        + `</div></div>`;
    }
    return out;
  }

  async function loadChat(peerId, silent = false) {
    try {
      const nextPage = await api("GET", `/api/super/peers/${encodeURIComponent(peerId)}/messages?limit=40`);
      const msgs = nextPage?.messages || [];
      const switching = activeChatPeerId !== peerId;
      chatPage = nextPage;
      activeChatPeerId = peerId;
      markPeerSeen(peerId, Math.floor(Date.now() / 1000));
      updateSidebarBadge();

      if (switching) {
        chatMsgs = msgs;
        chatHasMore = !!nextPage?.has_more;
        chatNextBefore = nextPage?.next_before || "";
        const lastIn = [...msgs].reverse().find((m) => m.direction === "in");
        chatKind = lastIn ? "reply" : "ask";
      } else {
        // Merge newest messages without wiping older paginated history already loaded.
        const byId = new Map(chatMsgs.map((m) => [m.msg_id, m]));
        for (const m of msgs) byId.set(m.msg_id, m);
        chatMsgs = Array.from(byId.values()).sort((a, b) => new Date(a.created_at) - new Date(b.created_at));
        if (!chatNextBefore && nextPage?.next_before) {
          chatHasMore = !!nextPage.has_more;
          chatNextBefore = nextPage.next_before;
        }
      }

      const sig = chatMsgs.map((m) => `${m.msg_id}:${m.status}`).join("|") + `|${chatHasMore}`;
      const dlg = $("#peers-modal");
      const list = !switching && dlg?.open ? $(".peer-chat-list", dlg) : null;
      if (list) {
        if (sig !== lastChatSig) {
          const nearBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 70;
          list.innerHTML = renderChatMessagesHTML(chatMsgs);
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

  async function loadOlderMessages() {
    if (!activeChatPeerId || !chatNextBefore || loadingOlder) return;
    loadingOlder = true;
    const dlg = $("#peers-modal");
    const list = $(".peer-chat-list", dlg);
    const prevHeight = list ? list.scrollHeight : 0;
    const prevTop = list ? list.scrollTop : 0;
    if (list) list.innerHTML = renderChatMessagesHTML(chatMsgs);
    try {
      const older = await api("GET", `/api/super/peers/${encodeURIComponent(activeChatPeerId)}/messages?limit=40&before=${encodeURIComponent(chatNextBefore)}`);
      const incoming = older?.messages || [];
      const seen = new Set(chatMsgs.map((m) => m.msg_id));
      const prepend = incoming.filter((m) => !seen.has(m.msg_id));
      chatMsgs = [...prepend, ...chatMsgs];
      chatHasMore = !!older?.has_more;
      chatNextBefore = older?.next_before || "";
      lastChatSig = chatMsgs.map((m) => `${m.msg_id}:${m.status}`).join("|") + `|${chatHasMore}`;
    } catch (err) {
      showBanner("err", err.message);
    } finally {
      loadingOlder = false;
      if (list) {
        list.innerHTML = renderChatMessagesHTML(chatMsgs);
        list.scrollTop = prevTop + (list.scrollHeight - prevHeight);
      }
    }
  }

  function statusBadgeHTML(p) {
    if (p.status === "pending_outgoing") return `<span class="peer-pill warn">等待对方审批</span>`;
    if (p.status === "paused") return `<span class="peer-pill muted">已暂停</span>`;
    if (p.status === "revoked_by_peer") return `<span class="peer-pill danger">对方已解绑</span>`;
    if (p.link_mode === "pull_server" || p.link_mode === "pull_client") {
      return p.pull_online
        ? `<span class="peer-pill ok">Pull 在线</span>`
        : `<span class="peer-pill muted">Pull 离线${p.outbox_pending ? ` · ${p.outbox_pending} 暂存` : ""}</span>`;
    }
    return `<span class="peer-pill ok">直连</span>`;
  }

  function renderFriendsTab() {
    const peers = (state && state.peers) || [];
    const pendingIn = peers.filter((p) => p.status === "pending_incoming");
    const others = peers.filter((p) => p.status !== "pending_incoming");
    const blocklist = (state && state.blocklist) || [];

    const pendingHTML = pendingIn.length === 0 ? "" : `
      <section class="peer-sec peer-pending-sec">
        <h3>待审批好友申请（${pendingIn.length}）</h3>
        ${pendingIn.map((p) => `
          <div class="peer-card pending">
            <div class="peer-card-top">
              <div class="peer-id-row">
                ${avatarHTML(p, "md")}
                <div class="peer-meta">
                  <div class="peer-name">${esc(p.name)} <span class="peer-pill warn">${p.link_mode === "pull_server" ? "NAT 拉取" : "直连"}</span></div>
                  ${p.note ? `<div class="peer-note">${esc(p.note)}</div>` : ""}
                </div>
              </div>
              <div class="peer-actions">
                <select class="peer-select" data-pick="compact" data-approve-mode="${esc(p.id)}" title="接待级别">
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

    const listHTML = `
      <section class="peer-sec">
        <div class="peer-sec-head">
          <span class="peer-sub">Swag 的草稿默认逐条确认。只有你保存的固定回复可以按话题自动发送。</span>
          <button type="button" class="btn sm" data-act="goto-tab" data-tab="add">+ 添加好友</button>
        </div>
        ${others.length === 0 ? `<div class="peer-empty">还没有已配对的好友。点上方「我的名片」分享二维码给同事，或切到「添加好友」粘贴同事的 Collie 名片链接。</div>` : others.map((p) => {
          const isExp = expandedSettingsId === p.id;
          const isRenaming = renamingPeerId === p.id;
          const unread = isPeerUnread(p);
          return `
            <div class="peer-card${unread ? " unread" : ""}">
              <div class="peer-card-top">
                <div class="peer-id-row">
                  ${avatarHTML(p, "md")}
                  <div class="peer-meta">
                    <div class="peer-name">
                      ${isRenaming ? `
                        <form class="peer-rename-form" data-rename-id="${esc(p.id)}">
                          <input type="text" class="peer-rename-input" value="${esc(p.name)}" maxlength="40" autofocus>
                          <button type="submit" class="btn primary sm">保存</button>
                          <button type="button" class="btn sm" data-act="cancel-rename">取消</button>
                        </form>
                      ` : `
                        <span>${esc(p.name)}</span>
                        <button type="button" class="peer-icon-mini" data-act="start-rename" data-id="${esc(p.id)}" title="修改备注名">✎</button>
                      `}
                      ${statusBadgeHTML(p)}
                      <span class="peer-pill mode">${esc(MODE_LABEL[p.mode] || p.mode)}</span>
                      ${fixedRepliesActive(p)
                        ? `<span class="peer-pill auto" title="${esc(p.sync_scope)}">固定回复</span>`
                        : `<span class="peer-pill shield">逐条确认</span>`}
                      ${unread ? `<span class="peer-pill unread-pill">新消息</span>` : ""}
                    </div>
                    ${p.note ? `<div class="peer-note">${esc(p.note)}</div>` : ""}
                  </div>
                </div>
                <div class="peer-actions">
                  ${p.status === "active" ? `<button type="button" class="btn primary sm" data-act="open-chat" data-id="${esc(p.id)}">对话</button>` : ""}
                  ${p.status === "active" ? `<button type="button" class="btn sm" data-act="swag-compose" data-id="${esc(p.id)}" title="切回主对话让 Swag 结合上下文起草回信">委托协作</button>` : ""}
                  ${p.status === "active" ? `<button type="button" class="btn sm" data-act="ping" data-id="${esc(p.id)}">测速</button>` : ""}
                  <button type="button" class="btn sm" data-act="toggle-settings" data-id="${esc(p.id)}">${isExp ? "收起" : "权限"}</button>
                </div>
              </div>
              ${isExp ? `
                <div class="peer-drawer">
                  <div class="peer-drawer-row">
                    <span>接待级别（对方来信时 Swag 的权限）</span>
                    <select class="peer-select" data-pick="compact" data-act="set-mode" data-id="${esc(p.id)}">
                      ${["notify", "advise", "propose"].map((m) => `<option value="${m}" ${p.mode === m ? "selected" : ""}>${MODE_LABEL[m]} — ${MODE_DESC[m]}</option>`).join("")}
                    </select>
                  </div>
                  <div class="peer-drawer-row">
                    <span>好友备注（仅本地可见）</span>
                    <div class="peer-note-edit">
                      <input type="text" data-note-input="${esc(p.id)}" value="${esc(p.note || "")}" maxlength="200" placeholder="例如：哪位同事的 Agent / 协作关系">
                      <button type="button" class="btn sm" data-act="save-note" data-id="${esc(p.id)}">保存</button>
                    </div>
                  </div>
                  <div class="peer-scope-box">
                    <div class="peer-scope-head">
                      <span>固定回复白名单</span>
                      <label class="peer-switch">
                        <input type="checkbox" data-scope-auto="${esc(p.id)}" ${p.auto_approve_send ? "checked" : ""}>
                        <span>允许自动回复</span>
                      </label>
                    </div>
                    <div class="peer-sub">每行填写「话题 ID = 固定回复原文」。在对话中点击来信下方的话题即可复制 ID。</div>
                    ${p.sync_scope && !p.auto_approve_send ? `<div class="peer-sub">当前逐条确认。旧版白名单保留原文，请按新格式检查后勾选并保存。</div>` : ""}
                    ${p.mode === "notify" ? `<div class="peer-sub">「仅留便签」模式不会触发自动回复。</div>` : ""}
                    <div class="peer-scope-presets">
                      ${SCOPE_PRESETS.map((pr, idx) => `<button type="button" class="peer-chip-btn" data-act="apply-scope-preset" data-id="${esc(p.id)}" data-preset="${idx}">+ ${esc(pr.label)}</button>`).join("")}
                    </div>
                    <textarea class="peer-scope-input" rows="2" maxlength="400" data-scope-input="${esc(p.id)}" aria-label="固定回复规则" placeholder="hello = 你好！">${esc(p.sync_scope || "")}</textarea>
                    <div class="peer-scope-foot">
                      <span class="peer-sub">仅当来信话题和回复原文都完全匹配时免确认。其他草稿会发到主对话，请你确认。</span>
                      <button type="button" class="btn primary sm" data-act="save-scope" data-id="${esc(p.id)}">保存规则</button>
                    </div>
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
      <details class="peer-block-details">
        <summary>黑名单（${blocklist.length}）</summary>
        <div class="peer-block-list">
          ${blocklist.map((b) => `
            <div class="peer-block-item">
              <span>${esc(b.name || b.hub_id)} <code>${esc(b.hub_id)}</code></span>
              <button type="button" class="btn sm" data-act="unblock" data-hub="${esc(b.hub_id)}">解除拉黑</button>
            </div>
          `).join("")}
        </div>
      </details>
    `;

    return pendingHTML + listHTML + blockHTML;
  }

  function renderCardTab() {
    return `
      <section class="peer-card-studio">
        <div class="peer-qr-panel">
          <div class="peer-qr-frame">
            <img src="/api/super/peers/invite/qr?t=${qrBust}" alt="我的 Swag 好友名片二维码" class="peer-qr-img">
          </div>
          <div class="peer-qr-caption">
            <div class="peer-qr-title">${esc(state?.hub_name || "我的 Swag")}</div>
            <div class="peer-sub">${esc(state?.hub_bio || "兼容 Collie v0.5+ / Swag 扫码或粘贴添加；对方申请后需你审批通过")}</div>
          </div>
          <div class="peer-code-actions">
            <button type="button" class="btn primary sm" data-act="copy-join" ${inviteCard ? "" : "disabled"}>复制名片链接</button>
            <button type="button" class="btn sm" data-act="copy-code" ${inviteCard ? "" : "disabled"}>复制 Collie 邀请码</button>
            <a class="btn sm" href="/api/super/peers/invite/qr?t=${qrBust}" download="swag-peer-card.png">下载二维码</a>
            <button type="button" class="btn sm" data-act="reset-card">重置密钥</button>
          </div>
        </div>
        <div class="peer-profile-box">
          <h3>名片资料</h3>
          <div class="peer-form-row">
            <label>我的展示名<input type="text" id="peer-self-name" value="${esc(state?.hub_name || "")}" maxlength="40"></label>
            <label>一句话简介（对方添加时可见）<input type="text" id="peer-self-bio" value="${esc(state?.hub_bio || "")}" maxlength="120" placeholder="例如：负责后端与基础设施协作"></label>
            <button type="button" class="btn primary sm" data-act="save-profile">保存并更新名片</button>
          </div>
          ${inviteCard ? `<div class="peer-code-line"><span>直连地址</span><code>${esc((inviteCard.addrs || [])[0] || "")}</code></div>` : ""}
        </div>
      </section>
    `;
  }

  function renderAddTab() {
    const prev = parseInvitePreview(prefillInvite);
    const hasDetector = typeof window.BarcodeDetector === "function";
    return `
      <section class="peer-sec peer-add-studio">
        <h3>粘贴同事的 Collie / Swag 名片</h3>
        <div class="peer-sub">支持 <code>/join/#2...</code> 名片链接、<code>collie-peer://v2/...</code> 邀请码，或上传对方的名片二维码截图。</div>
        <form class="peer-add-stack" id="peer-pair-form">
          <textarea id="peer-pair-input" rows="3" placeholder="直接粘贴同事发来的名片链接或邀请码…" required>${esc(prefillInvite)}</textarea>
          <div id="peer-preview-slot">
            ${prev ? `
              <div class="peer-preview-card">
                <div class="peer-name">已识别名片：${esc(prev.name)} <span class="peer-pill ok">格式有效</span></div>
                ${prev.bio ? `<div class="peer-note">${esc(prev.bio)}</div>` : ""}
                <div class="peer-sub">地址：${esc((prev.addrs || []).join(", ") || "自动协商")}</div>
              </div>
            ` : ""}
          </div>
          <div class="peer-add-controls">
            <label class="peer-mode-pick">
              <span>给 TA 的默认接待级别</span>
              <select id="peer-pair-mode" class="peer-select" data-pick="compact">
                <option value="notify">仅留便签（不唤醒 Swag）</option>
                <option value="advise" selected>只读咨询（推荐 · 回信需你确认）</option>
                <option value="propose">方案提议（回信与执行均需确认）</option>
              </select>
            </label>
            <div class="peer-add-btns">
              <label class="btn sm peer-file-btn" title="${hasDetector ? "从名片截图识别二维码" : "如浏览器不支持自动识图，请直接粘贴名片链接"}">
                识别二维码截图
                <input type="file" id="peer-qr-file" accept="image/*" hidden>
              </label>
              <button type="submit" class="btn primary" ${busy ? "disabled" : ""}>${busy ? "发送中…" : "发送好友申请"}</button>
            </div>
          </div>
        </form>
      </section>
    `;
  }

  function renderMainView() {
    const sum = state?.summary || {};
    const pendingCount = sum.pending_incoming || 0;
    const totalCount = sum.total || 0;

    return `
      <div class="peers-shell">
        <header class="peers-head">
          <div>
            <h2>好友协作</h2>
            <div class="peer-sub">设备间直连 · 分别管理每位好友的权限</div>
          </div>
          <div class="peers-head-right">
            <label class="peer-switch" title="全局接收总开关">
              <input type="checkbox" data-act="toggle-global" ${state?.enabled !== false ? "checked" : ""}>
              <span>${state?.enabled !== false ? "接收已开" : "全局暂停"}</span>
            </label>
            <button type="button" class="icon-btn" data-act="close" title="关闭"><svg viewBox="0 0 24 24"><path d="M6 6l12 12M18 6L6 18"/></svg></button>
          </div>
        </header>
        <div class="peers-tabs" role="tablist">
          <button type="button" class="peers-tab${activeTab === "friends" ? " active" : ""}" data-act="goto-tab" data-tab="friends">
            好友列表 ${totalCount > 0 ? `<span class="peer-tab-cnt">${totalCount}</span>` : ""}${pendingCount > 0 ? `<span class="peer-tab-cnt attn">${pendingCount} 待批</span>` : ""}
          </button>
          <button type="button" class="peers-tab${activeTab === "card" ? " active" : ""}" data-act="goto-tab" data-tab="card">我的名片</button>
          <button type="button" class="peers-tab${activeTab === "add" ? " active" : ""}" data-act="goto-tab" data-tab="add">添加好友</button>
        </div>
        <div class="peers-body">
          <div class="peer-banner-slot">${bannerHTML()}</div>
          ${activeTab === "friends" ? renderFriendsTab() : (activeTab === "card" ? renderCardTab() : renderAddTab())}
        </div>
      </div>
    `;
  }

  function renderChatView() {
    const p = chatPage?.peer || ((state?.peers || []).find((x) => x.id === activeChatPeerId));
    return `
      <div class="peers-shell peer-chat-shell">
        <header class="peers-head">
          <div class="peer-chat-head-left">
            <button type="button" class="btn sm" data-act="back-list" aria-label="返回好友列表"><svg width="17" height="17" viewBox="0 0 24 24" aria-hidden="true"><path d="M15 18l-6-6 6-6"/></svg><span>列表</span></button>
            ${avatarHTML(p, "sm")}
            <div>
              <h2>${esc(p?.name || activeChatPeerId)}</h2>
              <div class="peer-sub">${esc(MODE_LABEL[p?.mode] || "只读咨询")} · ${fixedRepliesActive(p) ? "仅固定回复免确认" : "AI 回信需你确认"}</div>
            </div>
          </div>
          <div class="peers-head-right">
            <button type="button" class="btn sm" data-act="swag-reply-chat" title="让 Swag 结合上下文草拟回复并走审批卡">Swag 拟稿</button>
            <button type="button" class="btn sm" data-act="reload-chat" title="刷新对话" aria-label="刷新对话"><svg width="16" height="16" viewBox="0 0 24 24"><path d="M20 5v6h-6M4 19v-6h6M5 9a8 8 0 0 1 14-2l1 4M4 13l1 4a8 8 0 0 0 14-2"/></svg></button>
            <button type="button" class="icon-btn" data-act="close" title="关闭"><svg viewBox="0 0 24 24"><path d="M6 6l12 12M18 6L6 18"/></svg></button>
          </div>
        </header>
        <div class="peer-banner-slot peer-chat-banner-slot">${bannerHTML()}</div>
        <div class="peer-chat-list">${renderChatMessagesHTML(chatMsgs)}</div>
        <form class="peer-chat-compose" id="peer-chat-form">
          <select class="peer-select peer-kind-sel" data-pick="compact" id="peer-chat-kind" title="消息类型">
            <option value="ask" ${chatKind === "ask" ? "selected" : ""}>提问</option>
            <option value="reply" ${chatKind === "reply" ? "selected" : ""}>回复</option>
            <option value="fyi" ${chatKind === "fyi" ? "selected" : ""}>同步</option>
          </select>
          <textarea id="peer-chat-input" rows="2" aria-label="直接发送消息" placeholder="直接发给 ${esc(p?.name || "好友")}" title="⌘ / Ctrl + Enter 发送"></textarea>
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

  async function openModal(tab = "friends", peerIdToOpen = null) {
    const dlg = $("#peers-modal");
    if (!dlg) return;
    statusBanner = null;
    activeTab = tab || "friends";
    if (!peerIdToOpen) activeChatPeerId = null;
    if (!dlg.open) dlg.showModal();
    renderModal();
    await refreshState(false);
    if (peerIdToOpen) {
      await loadChat(peerIdToOpen);
      return;
    }
    if (activeTab === "card" && !inviteCard) await loadInvite(false);
  }

  async function recognizeQRFile(file) {
    if (!file) return;
    if (typeof window.BarcodeDetector !== "function") {
      showBanner("err", "当前浏览器暂不支持原生二维码识图，请直接复制对方的名片链接粘贴到上方输入框");
      return;
    }
    try {
      const bmp = await createImageBitmap(file);
      const det = new window.BarcodeDetector({ formats: ["qr_code"] });
      const codes = await det.detect(bmp);
      if (!codes || codes.length === 0 || !codes[0].rawValue) {
        showBanner("err", "未在图片中识别到有效二维码，请确认截图清晰或直接粘贴文字链接");
        return;
      }
      prefillInvite = codes[0].rawValue;
      showBanner("ok", "已识别名片二维码，核对信息后点击「发送好友申请」");
      renderModal();
    } catch (err) {
      showBanner("err", "识图失败：" + (err?.message || "请直接粘贴名片链接"));
    }
  }

  function bindEvents() {
    const navBtn = $("#nav-peers");
    if (navBtn) {
      navBtn.addEventListener("click", () => openModal("friends"));
    }

    // Deep-link: clicking a peer event/pill in main chat or inbox opens that peer's 1v1 chat directly.
    document.addEventListener("click", (e) => {
      if (e.target.closest("#peers-modal")) return;
      const el = e.target.closest("[data-peer-open]");
      if (el) {
        e.preventDefault();
        openModal("friends", el.dataset.peerOpen);
        return;
      }
      const evRow = e.target.closest(".ev, .msg-ev, .inbox-item");
      if (evRow && !e.target.closest("a, button")) {
        const txt = evRow.textContent || "";
        const m = txt.match(/好友「([^」]+)」/) || txt.match(/\bpeer:([a-z0-9_-]+)/i);
        if (m && state?.peers) {
          const hit = state.peers.find((p) => p.name === m[1] || p.id === m[1]);
          if (hit && hit.status === "active") {
            openModal("friends", hit.id);
          }
        }
      }
    });

    const dlg = $("#peers-modal");
    if (!dlg) return;

    dlg.addEventListener("input", (e) => {
      if (e.target?.id === "peer-pair-input") {
        prefillInvite = e.target.value;
        const slot = $("#peer-preview-slot", dlg);
        if (slot) {
          const prev = parseInvitePreview(prefillInvite);
          slot.innerHTML = prev ? `
            <div class="peer-preview-card">
              <div class="peer-name">已识别名片：${esc(prev.name)} <span class="peer-pill ok">格式有效</span></div>
              ${prev.bio ? `<div class="peer-note">${esc(prev.bio)}</div>` : ""}
              <div class="peer-sub">地址：${esc((prev.addrs || []).join(", ") || "自动协商")}</div>
            </div>
          ` : "";
        }
      }
    });

    dlg.addEventListener("click", async (e) => {
      if (e.target === dlg) { dlg.close(); return; }
      const el = e.target.closest("[data-act]");
      if (!el) return;
      const act = el.dataset.act;
      const id = el.dataset.id;

      try {
        if (act === "close") { dlg.close(); return; }
        if (act === "dismiss-banner") { showBanner(null, ""); return; }
        if (act === "goto-tab") {
          activeTab = el.dataset.tab || "friends";
          activeChatPeerId = null;
          renamingPeerId = null;
          renderModal();
          if (activeTab === "card" && !inviteCard) await loadInvite(false);
          return;
        }
        if (act === "back-list") { activeChatPeerId = null; statusBanner = null; renderModal(); return; }
        if (act === "reload-chat" && activeChatPeerId) { await loadChat(activeChatPeerId); return; }
        if (act === "copy-topic") { await copyText(el.dataset.topic, "话题 ID 已复制"); return; }
        if (act === "load-older") { await loadOlderMessages(); return; }
        if (act === "toggle-fold" && el.dataset.msg) {
          const mid = el.dataset.msg;
          if (expandedLongMsgs.has(mid)) expandedLongMsgs.delete(mid);
          else expandedLongMsgs.add(mid);
          const list = $(".peer-chat-list", dlg);
          if (list) list.innerHTML = renderChatMessagesHTML(chatMsgs);
          return;
        }
        if (act === "swag-compose" && id) {
          const peer = (state?.peers || []).find((x) => x.id === id);
          composeWithSwag(peer, null);
          return;
        }
        if (act === "swag-reply-chat" && activeChatPeerId) {
          const peer = chatPage?.peer || (state?.peers || []).find((x) => x.id === activeChatPeerId);
          const latestIn = [...chatMsgs].reverse().find((m) => m.direction === "in");
          composeWithSwag(peer, latestIn);
          return;
        }
        if (act === "start-rename" && id) {
          renamingPeerId = id;
          renderModal();
          return;
        }
        if (act === "cancel-rename") {
          renamingPeerId = null;
          renderModal();
          return;
        }
        if (act === "copy-join" && inviteCard) { await copyText(inviteCard.join_url, "已复制名片链接"); return; }
        if (act === "copy-code" && inviteCard) { await copyText(inviteCard.invite_code, "已复制 Collie 兼容邀请码"); return; }
        if (act === "reset-card") {
          if (!confirm("重置名片密钥后，之前发出的名片链接与二维码将失效（已通过的好友不受影响）。确定重置？")) return;
          await loadInvite(true);
          return;
        }
        if (act === "save-profile") {
          const hub_name = $("#peer-self-name", dlg)?.value || "";
          const bio = $("#peer-self-bio", dlg)?.value || "";
          await api("POST", "/api/super/peers/settings", { hub_name, bio });
          await refreshState(true);
          await loadInvite(false);
          showBanner("ok", "名片资料与二维码已更新");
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
          showBanner("ok", "好友备注已保存");
          await refreshState(true);
          return;
        }
        if (act === "apply-scope-preset" && id) {
          const preset = SCOPE_PRESETS[Number(el.dataset.preset)];
          const ta = $(`[data-scope-input="${CSS.escape(id)}"]`, dlg);
          if (preset && ta) {
            const next = [ta.value.trim(), preset.text].filter(Boolean).join("\n");
            if (next.length > ta.maxLength) {
              showBanner("err", "添加示例后会超过 400 字，请先缩短原有内容。");
              return;
            }
            ta.value = next;
            ta.focus();
            ta.setSelectionRange(next.length - preset.text.length, next.indexOf(" =", next.length - preset.text.length));
          }
          return;
        }
        if (act === "save-scope" && id) {
          const ta = $(`[data-scope-input="${CSS.escape(id)}"]`, dlg);
          const scope = (ta?.value || "").trim();
          const auto = !!$(`[data-scope-auto="${CSS.escape(id)}"]`, dlg)?.checked;
          const error = auto && scopeError(scope);
          if (error) {
            showBanner("err", error);
            ta?.focus();
            return;
          }
          await api("PATCH", `/api/super/peers/${encodeURIComponent(id)}`, {
            auto_approve_send: auto,
            sync_scope: scope,
          }, { "X-Swag-Peer-UI": "toggle-auto-approve" });
          showBanner("ok", auto ? "固定回复规则已保存，其他草稿仍需逐条确认" : "自动回复已关闭，草稿需逐条确认");
          await refreshState(true);
          renderModal();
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
      if (el?.id === "peer-qr-file") {
        await recognizeQRFile(el.files?.[0]);
        el.value = "";
        return;
      }
      if (el?.id === "peer-chat-kind") {
        chatKind = el.value || "ask";
        return;
      }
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
        }
      } catch (err) {
        showBanner("err", err.message);
        await refreshState(true);
      }
    });

    dlg.addEventListener("submit", async (e) => {
      if (e.target.classList.contains("peer-rename-form")) {
        e.preventDefault();
        const pid = e.target.dataset.renameId;
        const name = ($(".peer-rename-input", e.target)?.value || "").trim();
        if (!pid || !name) return;
        try {
          await api("PATCH", `/api/super/peers/${encodeURIComponent(pid)}`, { name });
          renamingPeerId = null;
          showBanner("ok", "好友备注名已更新");
          await refreshState(true);
          renderModal();
        } catch (err) {
          showBanner("err", err.message);
        }
        return;
      }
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
          activeTab = "friends";
          await refreshState(true);
          renderModal();
          showBanner("ok", res.pending ? `已向「${res.peer?.name || "对方"}」发出好友申请，等待对方通过` : `已与「${res.peer?.name || "对方"}」建立连接`);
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
          const lastIn = [...chatMsgs].reverse().find((m) => m.direction === "in");
          await api("POST", `/api/super/peers/${encodeURIComponent(activeChatPeerId)}/send`, {
            body,
            kind: chatKind || "ask",
            in_reply_to: chatKind === "reply" && lastIn ? lastIn.msg_id : "",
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
          if (!$("#app")?.hidden) openModal("add");
        }, 450);
      }
    } catch {}
  }

  window.SwagPeers = { openModal, openChat: (id) => openModal("friends", id) };

  document.addEventListener("DOMContentLoaded", () => {
    bindEvents();
    checkInviteInURL();
    setTimeout(() => {
      if (!$("#app")?.hidden) refreshState(true);
    }, 800);
    setInterval(() => {
      if (document.hidden || $("#app")?.hidden) return;
      const dlg = $("#peers-modal");
      if (dlg?.open && activeChatPeerId) loadChat(activeChatPeerId, true);
    }, 3000);
    setInterval(() => {
      if (!document.hidden && !$("#app")?.hidden) refreshState(true);
    }, 15000);
  });
})();
