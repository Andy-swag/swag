/* The bound text is plain text. Don't interpret markup or turn it into active links. */
(() => {
  "use strict";
  function preview(item, esc) {
    if (!item?.approval) return "";
    const p = item.approval_preview;
    if (!p) return '<div class="approval-warn">此卡没有可核对的审批预览，请先确认操作范围。</div>';
    const label = p.action === "peer:send" ? "好友消息" :
      p.action === "plugin:feishu-user-sender:reply" ? "飞书回复" :
      p.action === "plugin:feishu-user-sender:send" ? "飞书发送" : p.action;
    const row = (key, value) => `<div class="approval-row"><dt>${key}</dt><dd>${value}</dd></div>`;
    const target = p.target ? `${p.name ? `<bdi>${esc(p.name)}</bdi> · ` : ""}<bdi>${esc(p.target)}</bdi>` : '<span class="approval-warn">请核对原始目标</span>';
    const mentions = (p.mentions || []).map(name => `<bdi>@${esc(name)}</bdi>`).join(" ");
    const content = p.body ? `<div class="approval-body" dir="auto">${esc(p.body)}</div>` : "";
    return `<section class="approval-preview" aria-label="审批范围">
      <dl>${row(esc(label),target)}
      ${p.reply_to ? row("回复消息", `<bdi>${esc(p.reply_to)}</bdi>`) : ""}
      ${mentions ? row("文中提及", mentions) : ""}</dl>
      ${p.mention_all ? '<div class="approval-warn">正文提及全体成员，请核对通知范围。</div>' : ""}
      ${!content ? '<div class="approval-warn">没有与摘要匹配的正文，请核对后再确认。</div>' :
        p.in_text ? `<details><summary>核对原文</summary>${content}</details>` : content}
      ${p.truncated ? '<div class="approval-warn">预览已截断，请先核对完整草稿。</div>' : ""}
    </section>`;
  }
  window.SwagApproval = {preview};
})();
