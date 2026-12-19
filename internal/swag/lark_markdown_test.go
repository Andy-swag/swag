package swag

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeLarkMarkdownBlockquotesAndRules(t *testing.T) {
	raw := strings.Join([]string{
		"**请确认发送：**",
		"- **目标群**：示例群",
		"- **发送正文预览**：",
		"  > 第一行正文",
		"  >",
		"  > - **根因**：透传了旧 Footer metadata",
		"  >   - **根治**：剥离 metadata",
		"  >   - **应急**：临时开 compaction",
		"  > > 嵌套引用行",
		"  >>无空格嵌套",
		">无空格顶层引用",
		"- **后续项**：请确认",
		"---",
		"```diff",
		"- old",
		"  > keep indented quote in code fence",
		"| a | b |",
		"| --- | --- |",
		"---",
		"<details><summary>code</summary>raw</details>",
		"```",
	}, "\n")

	got := normalizeLarkMarkdown(raw)
	for _, want := range []string{
		"- **发送正文预览**：\n\n> 第一行正文\n> \n> - **根因**：透传了旧 Footer metadata\n>   - **根治**：剥离 metadata\n>   - **应急**：临时开 compaction\n> 嵌套引用行\n> 无空格嵌套\n> 无空格顶层引用\n\n- **后续项**：请确认",
		"- **后续项**：请确认\n\n---\n\n```diff",
		"  > keep indented quote in code fence\n| a | b |\n| --- | --- |\n---\n<details><summary>code</summary>raw</details>",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("normalizeLarkMarkdown missing expected segment:\nwant:\n%s\n\ngot:\n%s", want, got)
		}
	}
	if again := normalizeLarkMarkdown(got); again != got {
		t.Fatalf("normalizeLarkMarkdown should be idempotent:\nfirst:\n%s\n\nsecond:\n%s", got, again)
	}
}

func TestLarkApprovalCardLongPreviewBlockquoteIsolated(t *testing.T) {
	prev := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prev) })

	previewBody := strings.Join([]string{
		"**已按 `feishu-user-sender v0.2.2` 做好 `--dry-run` 验签，请一键确认以个人飞书身份发送：**",
		"- **目标群**：示例项目群（`oc_demo123`）",
		"- **引用原消息**：`om_demo456`（真 `@Alice` + `@Bob`）",
		"- **发送正文预览**：",
		"  > **查清楚了，不是输入数据的问题——批处理推理其实 100% 成功（207/207 行都在），是回传阶段被安全门禁拦截了。**",
		"  > - **根因**：`demo/parser_worker`（12-14 `v70→v73`）用 PyArrow 追加 `parsed_result` 写 Parquet 时，原样透传了旧的 Spark Footer metadata（`org.apache.spark.sql.parquet.row.metadata` 里只有 `id`/`prompt`，不含 `parsed_result`）。",
		"  > - **门禁拦截**：该模型当前走 `mode=copy`（`result_compaction_enabled=false`），被下游同步门禁拦下，防止下游 Spark 读丢 `parsed_result` 列（今日同模型多笔任务均同因报错）。",
		"  > - **解决建议**：",
		"  >   - **根治**：找负责人在 `demo/parser_worker` 写 Parquet 前剥离 `org.apache.spark.*` metadata 后发新版；",
		"  >   - **应急**：这条测试单无需重跑推理（结果已在暂存盘完好），可等算子修完、临时开 compaction 重同步，或先用 PyArrow 直读暂存结果。",
	}, "\n")

	if len([]rune(previewBody)) < 350 {
		t.Fatalf("expected realistic long preview body, got %d runes", len([]rune(previewBody)))
	}

	cardJSON := larkCard([]notice{{
		text:    previewBody,
		entryID: "e9901",
		re:      &Quote{Entry: "e9899", Who: "你", Text: "在群里回复 Alice 和 Bob"},
		options: []string{"确认以我身份发送", "取消"},
	}}, "http://hub:7788/#/swag")

	var card struct {
		Schema string         `json:"schema"`
		Config map[string]any `json:"config"`
		Header map[string]any `json:"header"`
		Body   struct {
			Elements []map[string]any `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		t.Fatalf("unmarshal card JSON: %v\n%s", err, cardJSON)
	}
	if card.Schema != "2.0" {
		t.Fatalf("schema = %q, want 2.0", card.Schema)
	}
	if card.Config["update_multi"] != true {
		t.Fatalf("expected config.update_multi=true, got %#v", card.Config)
	}

	var mdBlocks []string
	var buttons []string
	hasForm := false
	for _, el := range card.Body.Elements {
		switch el["tag"] {
		case "markdown":
			c, _ := el["content"].(string)
			mdBlocks = append(mdBlocks, c)
		case "button":
			if txt, ok := el["text"].(map[string]any); ok {
				buttons = append(buttons, txt["content"].(string))
			}
		case "form":
			hasForm = true
		}
	}
	if len(mdBlocks) != 3 {
		t.Fatalf("expected 3 separate markdown elements (list intro + isolated quote + options hint), got %d:\n%#v", len(mdBlocks), mdBlocks)
	}
	if !strings.Contains(mdBlocks[0], "- **发送正文预览**：") {
		t.Fatalf("first markdown element missing preview header:\n%s", mdBlocks[0])
	}
	if strings.Contains(mdBlocks[0], "查清楚了") {
		t.Fatalf("blockquote preview must be isolated from list element:\n%s", mdBlocks[0])
	}
	if !strings.HasPrefix(mdBlocks[1], "> **查清楚了") {
		t.Fatalf("second markdown element must start at column 0 with '> ', got:\n%s", mdBlocks[1])
	}
	if !strings.Contains(mdBlocks[2], "可选：「确认以我身份发送」 · 「取消」") {
		t.Fatalf("third markdown element should isolate options hint from blockquote, got:\n%s", mdBlocks[2])
	}
	for _, want := range []string{
		"> - **根因**：",
		"> - **门禁拦截**：",
		"> - **解决建议**：",
		">   - **根治**：",
		">   - **应急**：",
	} {
		if !strings.Contains(mdBlocks[1], want) {
			t.Fatalf("preview blockquote element missing %q:\n%s", want, mdBlocks[1])
		}
	}
	if strings.Contains(mdBlocks[1], "\n  > ") {
		t.Fatalf("indented quote line leaked into card markdown:\n%s", mdBlocks[1])
	}
	if !hasForm || len(buttons) < 2 || buttons[0] != "确认以我身份发送" || buttons[1] != "取消" {
		t.Fatalf("expected approval buttons and custom reply form, got buttons=%v hasForm=%v", buttons, hasForm)
	}

	// Confirming the approval card must preserve the preview block and put the
	// confirmation banner in its own element afterwards.
	confirmedJSON, ok := markLarkCardAnswered("", "e9901", "确认以我身份发送")
	if !ok {
		t.Fatalf("expected e9901 card state to resolve")
	}
	var confirmed struct {
		Body struct {
			Elements []map[string]any `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(confirmedJSON), &confirmed); err != nil {
		t.Fatalf("unmarshal confirmed card: %v", err)
	}
	var confirmedMD []string
	for _, el := range confirmed.Body.Elements {
		if el["tag"] == "markdown" {
			c, _ := el["content"].(string)
			confirmedMD = append(confirmedMD, c)
		}
	}
	if len(confirmedMD) != 3 {
		t.Fatalf("expected 3 markdown blocks after confirm (intro + preview + status), got %d:\n%#v", len(confirmedMD), confirmedMD)
	}
	if !strings.HasPrefix(confirmedMD[1], "> **查清楚了") {
		t.Fatalf("confirmed card lost preview blockquote:\n%s", confirmedMD[1])
	}
	if !strings.Contains(confirmedMD[2], "已确认：「确认以我身份发送」") {
		t.Fatalf("confirmed card missing status banner:\n%s", confirmedMD[2])
	}
}

func TestLarkCollapsiblePanelCard20Spec(t *testing.T) {
	prev := larkCallbackActive.Swap(true)
	t.Cleanup(func() { larkCallbackActive.Store(prev) })

	raw := strings.Join([]string{
		"**诊断完成，请确认操作：**",
		"<details>",
		"<summary>展开查看完整证据</summary>",
		"- **样本批次**：batch-7",
		"  > 样本详情第一行",
		"  > 样本详情第二行",
		"</details>",
		"<details open><summary>默认展开区</summary>这里默认可见</details>",
		"<details><summary>空折叠区</summary></details>",
	}, "\n")

	cardJSON := larkCard([]notice{{
		text:    raw,
		entryID: "e9001",
		options: []string{"执行修复", "暂缓"},
	}}, "http://hub:7788/#/swag")

	var card struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements []map[string]any `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		t.Fatalf("unmarshal card JSON: %v\n%s", err, cardJSON)
	}
	if card.Schema != "2.0" {
		t.Fatalf("schema = %q, want 2.0", card.Schema)
	}

	var panels []map[string]any
	hasTopLevelForm := false
	for _, el := range card.Body.Elements {
		switch el["tag"] {
		case "collapsible_panel":
			panels = append(panels, el)
		case "form":
			hasTopLevelForm = true
		}
	}
	if len(panels) != 2 {
		t.Fatalf("expected 2 non-empty collapsible_panel elements, got %d in:\n%s", len(panels), cardJSON)
	}
	if !hasTopLevelForm {
		t.Fatalf("expected top-level form outside collapsible_panel")
	}

	// Panel 0: collapsed by default, valid Card 2.0 fields, isolated blockquote inside.
	p0 := panels[0]
	if p0["expanded"] != false {
		t.Fatalf("panel 0 expanded = %#v, want false", p0["expanded"])
	}
	if id, _ := p0["element_id"].(string); id == "" || len(id) > 20 || id[0] < 'a' || id[0] > 'z' {
		t.Fatalf("panel 0 invalid element_id: %q", id)
	}
	if p0["padding"] == "" || p0["vertical_spacing"] == "" {
		t.Fatalf("panel 0 missing padding/vertical_spacing: %#v", p0)
	}
	hdr0, _ := p0["header"].(map[string]any)
	title0, _ := hdr0["title"].(map[string]any)
	if title0["tag"] != "markdown" || title0["content"] != "**展开查看完整证据**" {
		t.Fatalf("panel 0 unexpected header.title: %#v", title0)
	}
	els0, _ := p0["elements"].([]any)
	if len(els0) != 2 {
		t.Fatalf("panel 0 expected 2 inner markdown blocks (list + quote), got %#v", els0)
	}
	for _, child := range els0 {
		cm, _ := child.(map[string]any)
		if cm["tag"] == "form" || cm["tag"] == "table" {
			t.Fatalf("collapsible_panel must not contain %q", cm["tag"])
		}
	}
	quoteChild, _ := els0[1].(map[string]any)
	if q, _ := quoteChild["content"].(string); !strings.HasPrefix(q, "> 样本详情第一行") {
		t.Fatalf("panel 0 inner quote not lifted cleanly: %q", q)
	}

	// Panel 1: <details open> -> expanded: true.
	if panels[1]["expanded"] != true {
		t.Fatalf("panel 1 expanded = %#v, want true", panels[1]["expanded"])
	}
	if panels[1]["element_id"] == panels[0]["element_id"] {
		t.Fatalf("duplicate panel element_id: %v", panels[1]["element_id"])
	}

	// Inbound card text parser extracts both panel titles and body without losing content.
	parsed := parseFeishuInteractiveCardText(cardJSON)
	for _, want := range []string{"展开查看完整证据", "样本详情第一行", "默认展开区", "这里默认可见"} {
		if !strings.Contains(parsed, want) {
			t.Fatalf("parseFeishuInteractiveCardText missing %q:\n%s", want, parsed)
		}
	}
}

func TestLarkCardSummaryAndUnclosedDetails(t *testing.T) {
	raw := "<details>\n<summary>查看裁剪后的长输出</summary>\n第一行日志\n  > 引用片段"
	if got := cardSummary([]notice{{text: raw}}); got != "查看裁剪后的长输出" {
		t.Fatalf("cardSummary = %q, want 查看裁剪后的长输出", got)
	}
	cardJSON := larkCard([]notice{{text: raw}}, "")
	if strings.Contains(cardJSON, "<details>") || strings.Contains(cardJSON, "<summary>") {
		t.Fatalf("raw HTML details/summary tags leaked into card JSON:\n%s", cardJSON)
	}
	if !strings.Contains(cardJSON, `"tag":"collapsible_panel"`) || !strings.Contains(cardJSON, "> 引用片段") {
		t.Fatalf("unclosed details should still render valid collapsible_panel:\n%s", cardJSON)
	}
}
