package feishu

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const (
	feishuCompactToolLimit = 20
	feishuTruncatedNotice  = "\n\n…（内容过长已截断，完整内容请在 OMA 会话中查看）"
)

type renderedCard struct {
	json            string
	layoutKey       string
	streamElementID string
	streamText      string
}

func Render(r contracts.Reply) string {
	content, _ := RenderWithMeta(r)
	return content
}

func RenderWithMeta(r contracts.Reply) (string, bool) {
	abnormal := r.Interrupted || r.Ended && r.Status != "" && r.Status != "已完成"
	for i := len(r.Blocks) - 1; i >= 0; i-- {
		block := r.Blocks[i]
		if block.Tool != nil || strings.TrimSpace(block.Text) == "" {
			continue
		}
		card, pending := parseCard(block.Text, r.Status)
		if card != nil {
			if rendered, ok := renderNativeCard(r, card, i, abnormal); ok {
				return rendered, true
			}
			fallback := renderCardWithLimits(r, false, 0, 0).json
			if len(fallback) > maxCardBytes {
				r.Blocks = slices.Clone(r.Blocks)
				r.Blocks[i].Text = "卡片内容过长，请在 OMA 会话中查看完整报告。"
				fallback = RenderFallback(r)
			}
			return fallback, false
		}
		if abnormal && r.Ended {
			continue
		}
		if pending && !r.Ended {
			r.Blocks = slices.Clone(r.Blocks)
			r.Blocks[i].Text = "_🎨 正在生成卡片…_"
		}
		break
	}
	return RenderFallback(r), false
}

func replyProse(blocks []contracts.ReplyBlock) string {
	var lines []string
	for _, block := range blocks {
		if block.Tool == nil && strings.TrimSpace(block.Text) != "" {
			lines = append(lines, block.Text)
		}
	}
	return strings.Join(lines, "\n\n")
}

func renderNativeCard(r contracts.Reply, card *cardDocument, index int, abnormal bool) (string, bool) {
	controls, stop := replyControls(r)
	if stop != nil {
		controls = append(controls, stop)
	}
	if abnormal {
		notice := cmp.Or(replyProse(r.Blocks[index+1:]), r.Status, "已停止本轮任务。")
		controls = []map[string]any{{"tag": "hr"}, {"tag": "markdown", "content": notice}}
	} else if !r.Ended && len(card.Header) == 0 {
		card.components++
		card.Header, _ = json.Marshal(map[string]any{"template": "blue", "title": map[string]string{"tag": "plain_text", "content": cmp.Or(r.Status, "正在处理")}}, json.Deterministic(true))
	}
	if intro := replyProse(r.Blocks[:index]); intro != "" {
		data, _ := json.Marshal(map[string]string{"tag": "markdown", "content": intro}, json.Deterministic(true))
		card.components++
		card.Body.Elements = slices.Insert(card.Body.Elements, 0, jsontext.Value(data))
	}
	for _, control := range controls {
		data, _ := json.Marshal(control, json.Deterministic(true))
		card.components += bytes.Count(data, []byte(`"tag":`))
		card.Body.Elements = append(card.Body.Elements, data)
	}
	encoded, err := json.Marshal(card)
	if err != nil || len(encoded) > maxCardBytes || card.components > maxCardComponents {
		return "", false
	}
	return string(encoded), true
}

func RenderFallback(r contracts.Reply) string {
	return buildCard(r, false).json
}

func RenderFinalReply(r contracts.Reply) string {
	if content, custom := RenderWithMeta(r); custom {
		return content
	}
	return buildFinalReplyCard(r)
}

func buildFinalReplyCard(r contracts.Reply) string {
	encoded := renderFinalReplyWithLimit(r, 0)
	if len(encoded) <= maxCardBytes {
		return encoded
	}
	for _, limit := range []int{6000, 3000, 1500, 600} {
		encoded = renderFinalReplyWithLimit(r, limit)
		if len(encoded) <= maxCardBytes {
			return encoded
		}
	}
	return renderFinalReplyWithLimit(r, 200)
}

func renderFinalReplyWithLimit(r contracts.Reply, maxTextRunes int) string {
	elements := make([]map[string]any, 0, len(r.Blocks)+1)
	textBlocks := make([]int, 0, len(r.Blocks))
	for _, block := range r.Blocks {
		if block.Tool != nil || strings.TrimSpace(block.Text) == "" {
			continue
		}
		textBlocks = append(textBlocks, len(elements))
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": block.Text,
		})
	}
	if maxTextRunes > 0 && len(textBlocks) > 0 {
		elements = trimMarkdownElements(elements, textBlocks, maxTextRunes)
	}
	if len(elements) == 0 {
		elements = append(elements, map[string]any{"tag": "markdown", "content": cmp.Or(r.Title, r.Status, "已完成")})
	}
	summary := finalReplySummary(r)
	title := cmp.Or(r.Status, "已完成")
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi": true,
			"summary":      map[string]string{"content": summary},
		},
		"header": map[string]any{
			"title":    map[string]string{"tag": "plain_text", "content": title},
			"template": "blue",
		},
		"body": map[string]any{"elements": elements},
	}
	encoded, _ := json.Marshal(card)
	return string(encoded)
}

func finalReplySummary(r contracts.Reply) string {
	for _, block := range r.Blocks {
		if block.Tool != nil {
			continue
		}
		text := strings.Join(strings.Fields(block.Text), " ")
		if text != "" {
			return Snippet(text, 60)
		}
	}
	return cmp.Or(r.Title, r.Status, "已完成")
}

func buildCard(r contracts.Reply, streaming bool) renderedCard {
	card := renderCardWithLimits(r, streaming, 0, 0)
	if len(card.json) <= maxCardBytes {
		return card
	}
	card = renderCardWithLimits(r, streaming, feishuCompactToolLimit, 0)
	if len(card.json) <= maxCardBytes {
		return card
	}
	for _, limit := range []int{6000, 3000, 1500, 600} {
		card = renderCardWithLimits(r, streaming, 5, limit)
		if len(card.json) <= maxCardBytes {
			return card
		}
	}
	card = renderCardWithLimits(r, streaming, 1, 200)
	if len(card.json) <= maxCardBytes {
		return card
	}
	return renderCompactReplyWithoutTools(r, streaming)
}

func renderCompactReplyWithoutTools(r contracts.Reply, streaming bool) renderedCard {
	compact := r
	toolCount := 0
	textBlocks := make([]contracts.ReplyBlock, 0, len(r.Blocks)+1)
	for _, block := range r.Blocks {
		if block.Tool != nil {
			toolCount++
			continue
		}
		if block.Text != "" {
			textBlocks = append(textBlocks, block)
		}
	}
	if toolCount > 0 {
		notice := fmt.Sprintf("_已省略 %d 个历史工具调用，完整过程请在 OMA 会话中查看_", toolCount)
		textBlocks = append([]contracts.ReplyBlock{{Text: notice}}, textBlocks...)
	}
	compact.Blocks = textBlocks
	for _, limit := range []int{6000, 3000, 1500, 600, 200} {
		card := renderCardWithLimits(compact, streaming, 0, limit)
		if len(card.json) <= maxCardBytes {
			return card
		}
	}
	return renderCardWithLimits(compact, streaming, 0, 80)
}

func renderCardWithLimits(r contracts.Reply, streaming bool, maxTools, maxTextRunes int) renderedCard {
	elements := make([]map[string]any, 0, len(r.Blocks)+2)
	textBlocks := make([]int, 0, len(r.Blocks))
	for i := 0; i < len(r.Blocks); {
		block := r.Blocks[i]
		if block.Tool == nil {
			text := block.Text
			if text != "" {
				textBlocks = append(textBlocks, len(elements))
				elements = append(elements, map[string]any{
					"tag":        "markdown",
					"element_id": fmt.Sprintf("md_%d", len(textBlocks)-1),
					"content":    text,
				})
			}
			i++
			continue
		}
		tools := []*contracts.ReplyTool{}
		for i < len(r.Blocks) && r.Blocks[i].Tool != nil {
			tools = append(tools, r.Blocks[i].Tool)
			i++
		}
		elements = append(elements, renderToolGroup(tools, r.Ended, maxTools)...)
	}
	if maxTextRunes > 0 && len(textBlocks) > 0 {
		elements = trimMarkdownElements(elements, textBlocks, maxTextRunes)
	}
	active := !r.Ended && !r.Interrupted
	controls, stop := replyControls(r)
	elements = append(elements, controls...)
	if r.Thinking && len(r.Interactions) == 0 {
		elements = append(elements, map[string]any{"tag": "markdown", "content": "_🧠 正在思考…_", "text_size": "notation"})
	}
	if len(elements) == 0 && !r.Ended {
		elements = append(elements, map[string]any{"tag": "markdown", "element_id": "md_0", "content": "_正在处理…_"})
	}
	if stop != nil {
		elements = append(elements, stop)
	}
	status := r.Status
	if active && len(r.Interactions) > 0 {
		status = "等待确认"
		if len(r.Interactions) == 1 && r.Interactions[0].Name == "RequestOAuth" {
			status = "等待授权"
		}
	}
	if status == "" {
		status = "正在处理"
		if r.Thinking {
			status = "思考中"
		}
	}
	title := cmp.Or(r.Title, status)
	color := "blue"
	switch r.Status {
	case "已连接":
		title = r.Status
		color = "green"
	case "已取消授权", "已结束授权":
		color = "grey"
	case "连接失效", "授权已过期":
		color = "red"
	}
	config := map[string]any{"update_multi": true, "summary": map[string]string{"content": status}}
	if streaming {
		config["streaming_mode"] = true
		config["streaming_config"] = map[string]any{
			"print_frequency_ms": map[string]int{"default": 30},
			"print_step":         map[string]int{"default": 2},
			"print_strategy":     "fast",
		}
	}
	card := map[string]any{"schema": "2.0", "config": config}
	if statusRow, bodyElements, ok := compactEndedProcessBody(r, title, elements, textBlocks, controls); ok {
		config["width_mode"] = "compact"
		card["body"] = map[string]any{"elements": append([]map[string]any{statusRow}, bodyElements...)}
	} else {
		card["header"] = map[string]any{"title": map[string]string{"tag": "plain_text", "content": title}, "template": color}
		card["body"] = map[string]any{"elements": elements}
	}
	encoded, _ := json.Marshal(card)
	streamIdx, streamID, streamText := detectStreamTarget(elements, active, r.Thinking, len(r.Interactions) > 0)
	layoutKey := cardLayoutKey(config, title, color, elements, streamIdx)
	return renderedCard{
		json:            string(encoded),
		layoutKey:       layoutKey,
		streamElementID: streamID,
		streamText:      streamText,
	}
}

func compactEndedProcessBody(r contracts.Reply, title string, elements []map[string]any, textBlocks []int, controls []map[string]any) (map[string]any, []map[string]any, bool) {
	if !r.Ended || len(controls) > 0 {
		return nil, nil, false
	}
	var token, iconColor string
	bodyElements := elements
	switch r.Status {
	case "已完成":
		if len(textBlocks) > 0 {
			return nil, nil, false
		}
		token, iconColor = "yes_outlined", "green"
		title = strings.Replace(title, "已完成", "完成", 1)
	case "已停止", "已暂停":
		token, iconColor = "stop_outlined", "grey"
		if len(bodyElements) == 1 && bodyElements[0]["tag"] == "markdown" && bodyElements[0]["content"] == "已停止本轮任务。" {
			bodyElements = nil
		}
	default:
		return nil, nil, false
	}
	statusRow := map[string]any{
		"tag": "div",
		"text": map[string]any{
			"tag":       "plain_text",
			"content":   title,
			"text_size": "normal",
		},
		"icon": map[string]any{
			"tag":   "standard_icon",
			"token": token,
			"color": iconColor,
		},
	}
	return statusRow, bodyElements, true
}

func detectStreamTarget(elements []map[string]any, active, thinking, hasInteractions bool) (int, string, string) {
	if !active || thinking || hasInteractions {
		return -1, "", ""
	}
	lastIdx := len(elements) - 1
	if lastIdx >= 0 && elements[lastIdx]["tag"] == "button" {
		lastIdx--
	}
	if lastIdx < 0 {
		return -1, "", ""
	}
	el := elements[lastIdx]
	id, _ := el["element_id"].(string)
	content, _ := el["content"].(string)
	if el["tag"] != "markdown" || id == "" || content == "" {
		return -1, "", ""
	}
	return lastIdx, id, content
}

func cardLayoutKey(config map[string]any, title, color string, elements []map[string]any, streamIdx int) string {
	skeleton := make([]map[string]any, len(elements))
	for i, el := range elements {
		if i == streamIdx {
			skeleton[i] = map[string]any{"tag": el["tag"], "element_id": el["element_id"]}
			continue
		}
		skeleton[i] = el
	}
	encoded, _ := json.Marshal(map[string]any{"config": config, "title": title, "color": color, "elements": skeleton}, json.Deterministic(true))
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func trimMarkdownElements(elements []map[string]any, textIndices []int, budget int) []map[string]any {
	remaining := budget
	kept := make(map[int]string, len(textIndices))
	for i := len(textIndices) - 1; i >= 0; i-- {
		idx := textIndices[i]
		content, _ := elements[idx]["content"].(string)
		runes := []rune(content)
		if remaining <= 0 {
			continue
		}
		if len(runes) <= remaining {
			kept[idx] = content
			remaining -= len(runes)
			continue
		}
		kept[idx] = string(runes[len(runes)-remaining:])
		remaining = 0
	}
	out := make([]map[string]any, 0, len(elements)+1)
	omitted := false
	for i, el := range elements {
		if _, isText := kept[i]; isText {
			item := map[string]any{"tag": "markdown", "content": kept[i]}
			if id, ok := el["element_id"].(string); ok && id != "" {
				item["element_id"] = id
			}
			out = append(out, item)
			continue
		}
		if el["tag"] == "markdown" {
			omitted = true
			continue
		}
		out = append(out, el)
	}
	if omitted || remaining == 0 {
		out = append(out, map[string]any{"tag": "markdown", "content": strings.TrimSpace(feishuTruncatedNotice), "text_size": "notation"})
	}
	return out
}

func replyControls(r contracts.Reply) ([]map[string]any, map[string]any) {
	if r.Ended || r.Interrupted {
		return nil, nil
	}
	var stop map[string]any
	if r.StopValue != nil {
		stop = button("停止对话", "danger", *r.StopValue, false)
	}
	if stop != nil && len(r.Interactions) == 1 && r.Interactions[0].Kind == "oauth" {
		oauth := r.Interactions[0]
		return oauthElements(r.OAuthOrigin, oauth.Value, oauth.Input, stop), nil
	}
	return InteractionElements(r), stop
}

func Card(text string, thinking bool) string {
	reply := contracts.Reply{Thinking: thinking}
	if text != "" {
		reply.Blocks = []contracts.ReplyBlock{{Text: text}}
	}
	return Render(reply)
}

func ToolGroup(tools []*contracts.ReplyTool, finished bool) []map[string]any {
	return renderToolGroup(tools, finished, 0)
}

func renderToolGroup(tools []*contracts.ReplyTool, finished bool, maxListed int) []map[string]any {
	if len(tools) < 3 {
		panels := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			panels = append(panels, toolPanel(tool, false))
		}
		return panels
	}
	prior := tools
	if !finished {
		prior = tools[:len(tools)-1]
	}
	listed := prior
	omitted := 0
	if maxListed > 0 && len(prior) > maxListed {
		omitted = len(prior) - maxListed
		listed = prior[omitted:]
	}
	headers := make([]string, 0, len(listed)+1)
	if omitted > 0 {
		headers = append(headers, fmt.Sprintf("- _已省略前 %d 个工具调用_", omitted))
	}
	for _, tool := range listed {
		headers = append(headers, "- "+toolTitle(tool))
	}
	title := fmt.Sprintf("☕ **%d 个工具调用**", len(prior))
	if finished {
		title = fmt.Sprintf("☕ **%d 个工具调用（已结束）**", len(prior))
	}
	panels := []map[string]any{collapsible(title, strings.Join(headers, "\n"), false, "blue")}
	if !finished {
		panels = append(panels, toolPanel(tools[len(tools)-1], true))
	}
	return panels
}

func toolTitle(tool *contracts.ReplyTool) string {
	icon := map[string]string{"running": "⏳", "done": "✅", "error": "❌"}[tool.Status]
	var input struct {
		Command     string `json:"command"`
		FilePath    string `json:"file_path"`
		Path        string `json:"path"`
		Query       string `json:"query"`
		Pattern     string `json:"pattern"`
		URL         string `json:"url"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal([]byte(tool.Input), &input)
	summary := strings.Join(strings.Fields(cmp.Or(input.Command, input.FilePath, input.Path, input.Query, input.Pattern, input.URL, input.Description)), " ")
	title := icon + " **" + tool.Name + "**"
	if summary != "" {
		title += " — " + Snippet(summary, 80)
	}
	return title
}

func toolPanel(tool *contracts.ReplyTool, expanded bool) map[string]any {
	parts := make([]string, 0, 2)
	if tool.Input != "" {
		parts = append(parts, "**输入**\n```json\n"+Snippet(tool.Input, 600)+"\n```")
	}
	if tool.Output != "" {
		parts = append(parts, "**输出**\n```\n"+Snippet(tool.Output, 1200)+"\n```")
	}
	body := strings.Join(parts, "\n\n")
	if body == "" {
		body = "_无输出_"
	}
	color := "grey"
	if tool.Status == "error" {
		color = "red"
	}
	return collapsible(toolTitle(tool), body, expanded, color)
}

func collapsible(title, body string, expanded bool, color string) map[string]any {
	return map[string]any{"tag": "collapsible_panel", "expanded": expanded, "header": map[string]any{"title": map[string]string{"tag": "markdown", "content": title}, "vertical_align": "center", "icon": map[string]string{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"}, "icon_position": "follow_text", "icon_expanded_angle": -180}, "border": map[string]string{"color": color, "corner_radius": "5px"}, "vertical_spacing": "8px", "padding": "8px 8px 8px 8px", "elements": []map[string]string{{"tag": "markdown", "content": body, "text_size": "notation"}}}
}

func Snippet(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}
func ApprovalElements(value contracts.ActionValue, name, input string) []map[string]any {
	summary := name
	if summary == "" {
		summary = "工具调用"
	}
	if input != "" {
		summary += "\n" + Snippet(input, 4000)
	}
	allow := value
	allow.Result = "allow"
	deny := value
	deny.Result = "deny"
	return []map[string]any{
		{"tag": "markdown", "content": "**等待批准**\n" + summary},
		button("允许", "primary", allow, false),
		button("拒绝", "danger", deny, false),
	}
}

func QuestionElements(value contracts.ActionValue, questions []contracts.Question) []map[string]any {
	elements := make([]map[string]any, 0, len(questions)+2)
	formElements := make([]map[string]any, 0, len(questions)*3+1)
	for _, question := range questions {
		title := question.Title
		if title == "" {
			title = "请选择"
		}
		lines := []string{"**" + title + "**"}
		for _, option := range question.Options {
			if option.Description != "" {
				lines = append(lines, "- "+option.Label+"："+option.Description)
			}
		}
		formElements = append(formElements, map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n")})
		if len(question.Options) > 0 {
			options := make([]map[string]any, 0, len(question.Options))
			for _, option := range question.Options {
				options = append(options, map[string]any{
					"text":  map[string]any{"tag": "plain_text", "content": option.Label},
					"value": option.Label,
				})
			}
			tag := "select_static"
			placeholder := "请选择"
			if question.MultiSelect {
				tag = "multi_select_static"
				placeholder = "可多选"
			}
			formElements = append(formElements, map[string]any{
				"tag":         tag,
				"name":        question.ID,
				"placeholder": map[string]any{"tag": "plain_text", "content": placeholder},
				"options":     options,
			})
		}
		formElements = append(formElements, map[string]any{
			"tag":         "input",
			"name":        question.ID + "_custom",
			"placeholder": map[string]any{"tag": "plain_text", "content": "其他答案（可选）"},
		})
	}
	submit := value
	submit.Kind = "answer"
	formElements = append(formElements, button("提交", "primary", submit, true))
	elements = append(elements, map[string]any{"tag": "form", "name": "answers_" + value.ToolUseID, "elements": formElements})
	cancel := value
	cancel.Kind = "cancel_question"
	elements = append(elements, button("取消问卷", "default", cancel, false))
	return elements
}

func button(label, style string, value contracts.ActionValue, submit bool) map[string]any {
	spec := map[string]any{
		"tag":       "button",
		"text":      map[string]any{"tag": "plain_text", "content": label},
		"type":      style,
		"behaviors": []map[string]any{{"type": "callback", "value": value}},
	}
	if submit {
		spec["name"] = "submit"
		spec["form_action_type"] = "submit"
	}
	return spec
}
