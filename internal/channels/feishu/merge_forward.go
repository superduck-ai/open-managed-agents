package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/channel/normalize"
	channeltypes "github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const (
	maxMergeForwardDepth        = 10
	maxMergeForwardItems        = 200
	maxMergeForwardCardRawBytes = 8192
)

var messageLookupRetryDelays = []time.Duration{200 * time.Millisecond, 500 * time.Millisecond}

func parsePostContent(rawContent, fallbackContent string, existing []channeltypes.Resource) (string, []channeltypes.Resource, error) {
	var body struct {
		Title     string          `json:"title"`
		Content   json.RawMessage `json:"content"`
		ContentV2 json.RawMessage `json:"content_v2"`
		Files     []struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
			IsFolder bool   `json:"is_folder"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(rawContent), &body); err != nil {
		return "", nil, fmt.Errorf("解析飞书富文本失败: %w", err)
	}
	content, resources := fallbackContent, existing
	if len(body.Content) > 0 || len(body.ContentV2) > 0 {
		content, resources = normalize.ParseContent("post", `{"zh_cn":`+rawContent+`}`)
	} else if content == "" {
		content, resources = normalize.ParseContent("post", rawContent)
	}
	if len(body.Files) > 0 && content == "[rich text message]" {
		content = body.Title
	}
	for _, file := range body.Files {
		kind := "file"
		if file.IsFolder {
			kind = "folder"
		}
		index := slices.IndexFunc(resources, func(resource channeltypes.Resource) bool {
			return resource.FileKey == file.FileKey && resource.Type != "image"
		})
		if index >= 0 {
			resources[index].Type = kind
			if resources[index].FileName == "" {
				resources[index].FileName = file.FileName
			}
			continue
		}
		resources = append(resources, channeltypes.Resource{Type: kind, FileKey: file.FileKey, FileName: file.FileName})
	}
	return content, resources, nil
}

func (f *Adapter) expandMergeForward(ctx context.Context, message *contracts.Message) error {
	items, err := f.fetchMessageItems(ctx, message.MessageID)
	if err != nil {
		return err
	}
	content, err := formatMergeForwardTree(ctx, message.MessageID, items, f.fetchMessageItems)
	if err != nil {
		return err
	}
	message.Content = content
	message.Resources = nil
	return nil
}

func (f *Adapter) fetchMessageItems(ctx context.Context, messageID string) ([]*larkim.Message, error) {
	var lastErr error
	for attempt := 0; attempt <= len(messageLookupRetryDelays); attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(messageLookupRetryDelays[attempt-1])
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		response, err := f.Client.Im.V1.Message.Get(ctx, larkim.NewGetMessageReqBuilder().
			MessageId(messageID).
			UserIdType("open_id").
			CardMsgContentType("user_card_content").
			WithSenderName(true).
			Build())
		if err != nil {
			lastErr = errMessageLookupFailed
			continue
		}
		if response.Success() && response.Data != nil {
			return response.Data.Items, nil
		}
		lastErr = fmt.Errorf("%w: code=%d msg=%s", errMessageLookupFailed, response.Code, response.Msg)
		if response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != 429 {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

type mergeForwardFetcher func(ctx context.Context, messageID string) ([]*larkim.Message, error)

func formatMergeForwardTree(ctx context.Context, rootID string, items []*larkim.Message, fetch mergeForwardFetcher) (string, error) {
	children := indexMergeForwardItems(rootID, items)
	if len(children[rootID]) == 0 {
		return "", fmt.Errorf("合并转发消息缺少子消息")
	}
	var (
		lines   = []string{"<forwarded_messages>"}
		visited = map[string]struct{}{rootID: {}}
		count   int
	)
	appendMergeForwardChildren(ctx, rootID, 0, children, visited, &count, &lines, fetch)
	lines = append(lines, "</forwarded_messages>")
	return strings.Join(lines, "\n"), nil
}

func indexMergeForwardItems(rootID string, items []*larkim.Message) map[string][]*larkim.Message {
	children := make(map[string][]*larkim.Message)
	for _, item := range items {
		if item == nil {
			continue
		}
		id := larkcore.StringValue(item.MessageId)
		if id == rootID {
			continue
		}
		parent := larkcore.StringValue(item.UpperMessageId)
		if parent == "" {
			parent = rootID
		}
		children[parent] = append(children[parent], item)
	}
	return children
}

func appendMergeForwardChildren(
	ctx context.Context,
	parentID string,
	depth int,
	children map[string][]*larkim.Message,
	visited map[string]struct{},
	count *int,
	lines *[]string,
	fetch mergeForwardFetcher,
) {
	if depth >= maxMergeForwardDepth {
		return
	}
	list := slices.Clone(children[parentID])
	slices.SortStableFunc(list, func(a, b *larkim.Message) int {
		return compareMessageTime(larkcore.StringValue(a.CreateTime), larkcore.StringValue(b.CreateTime))
	})
	indent := strings.Repeat("    ", depth)
	bodyIndent := indent + "    "
	for _, item := range list {
		if *count >= maxMergeForwardItems {
			*lines = append(*lines, indent+"[其余转发消息已省略]")
			return
		}
		*count++
		id := larkcore.StringValue(item.MessageId)
		header := formatMergeForwardHeader(item)
		if larkcore.BoolValue(item.Deleted) {
			*lines = append(*lines, indent+header+":", bodyIndent+"[已撤回消息]")
			continue
		}
		msgType := larkcore.StringValue(item.MsgType)
		if msgType == "merge_forward" {
			appendNestedMergeForward(ctx, id, header, depth, indent, bodyIndent, children, visited, count, lines, fetch)
			continue
		}
		bodyText := formatMergeForwardChildBody(msgType, item)
		if bodyText == "" {
			bodyText = "[空消息]"
		}
		*lines = append(*lines, indent+header+":")
		for line := range strings.SplitSeq(bodyText, "\n") {
			*lines = append(*lines, bodyIndent+line)
		}
	}
}

func appendNestedMergeForward(
	ctx context.Context,
	id, header string,
	depth int,
	indent, bodyIndent string,
	children map[string][]*larkim.Message,
	visited map[string]struct{},
	count *int,
	lines *[]string,
	fetch mergeForwardFetcher,
) {
	*lines = append(*lines, indent+header+":")
	if id == "" {
		*lines = append(*lines, bodyIndent+"<forwarded_messages/>")
		return
	}
	if _, seen := visited[id]; seen {
		*lines = append(*lines, bodyIndent+"<forwarded_messages/>")
		return
	}
	visited[id] = struct{}{}
	subChildren := children
	if len(children[id]) == 0 && fetch != nil {
		subItems, err := fetch(ctx, id)
		if err != nil {
			*lines = append(*lines, bodyIndent+`<forwarded_messages status="fetch_failed"/>`)
			return
		}
		subChildren = indexMergeForwardItems(id, subItems)
	}
	if len(subChildren[id]) == 0 {
		*lines = append(*lines, bodyIndent+"<forwarded_messages/>")
		return
	}
	*lines = append(*lines, bodyIndent+"<forwarded_messages>")
	appendMergeForwardChildren(ctx, id, depth+1, subChildren, visited, count, lines, fetch)
	*lines = append(*lines, bodyIndent+"</forwarded_messages>")
}

func formatMergeForwardHeader(item *larkim.Message) string {
	sender := formatMergeForwardSender(item.Sender)
	timestamp := formatMergeForwardTime(larkcore.StringValue(item.CreateTime))
	if timestamp == "" {
		return sender
	}
	return "[" + timestamp + "] " + sender
}

func formatMergeForwardSender(sender *larkim.Sender) string {
	if sender == nil {
		return "未知发送者"
	}
	if name := larkcore.StringValue(sender.SenderName); name != "" {
		return name
	}
	if id := larkcore.StringValue(sender.Id); id != "" {
		return id
	}
	return "未知发送者"
}

func formatMergeForwardTime(raw string) string {
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).In(time.FixedZone("UTC+8", 8*3600)).Format(time.RFC3339)
}

func compareMessageTime(left, right string) int {
	a, errA := strconv.ParseInt(left, 10, 64)
	b, errB := strconv.ParseInt(right, 10, 64)
	if errA != nil || errB != nil {
		return strings.Compare(left, right)
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func formatMergeForwardChildBody(msgType string, item *larkim.Message) string {
	rawBody := ""
	if item.Body != nil {
		rawBody = larkcore.StringValue(item.Body.Content)
	}
	if msgType == "interactive" {
		return formatInteractiveCardContent(rawBody)
	}
	var (
		text      string
		resources []channeltypes.Resource
	)
	if msgType == "post" {
		parsedText, parsedResources, err := parsePostContent(rawBody, "", nil)
		if err == nil {
			text, resources = parsedText, parsedResources
		} else {
			text, resources = normalize.ParseContent(msgType, rawBody)
		}
	} else {
		text, resources = normalize.ParseContent(msgType, rawBody)
	}
	mentions := slices.DeleteFunc(slices.Clone(item.Mentions), func(mention *larkim.Mention) bool {
		return mention == nil || larkcore.StringValue(mention.Key) == "" || larkcore.StringValue(mention.Name) == ""
	})
	slices.SortStableFunc(mentions, func(a, b *larkim.Mention) int {
		return len(larkcore.StringValue(b.Key)) - len(larkcore.StringValue(a.Key))
	})
	replacerArgs := make([]string, 0, len(mentions)*2)
	for _, mention := range mentions {
		replacerArgs = append(replacerArgs, larkcore.StringValue(mention.Key), "@"+larkcore.StringValue(mention.Name))
	}
	if len(replacerArgs) > 0 {
		text = strings.NewReplacer(replacerArgs...).Replace(text)
	}
	for _, resource := range resources {
		switch resource.Type {
		case "image":
			text = strings.ReplaceAll(text, "![image]("+resource.FileKey+")", "[图片]")
		case "file", "folder":
			label := "[文件]"
			if resource.FileName != "" {
				label = "[文件: " + resource.FileName + "]"
			}
			if replaced := replaceFilePlaceholder(text, resource, label); replaced != text {
				text = replaced
				continue
			}
			text += "\n" + label
		}
	}
	return strings.TrimSpace(text)
}

func formatInteractiveCardContent(rawBody string) string {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return "[interactive card]"
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return "[interactive card]"
	}
	if root, ok := parsed.(map[string]any); ok {
		if userDSL, ok := root["user_dsl"].(string); ok && strings.TrimSpace(userDSL) != "" {
			var dsl any
			if err := json.Unmarshal([]byte(userDSL), &dsl); err == nil {
				parsed = dsl
				trimmed = strings.TrimSpace(userDSL)
			}
		}
	}
	var parts []string
	collectCardText(parsed, &parts)
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	if len(trimmed) > maxMergeForwardCardRawBytes {
		trimmed = strings.ToValidUTF8(trimmed[:maxMergeForwardCardRawBytes], "") + "..."
	}
	return "<interactive_card>\n" + trimmed + "\n</interactive_card>"
}

func collectCardText(node any, out *[]string) {
	switch value := node.(type) {
	case []any:
		for _, child := range value {
			collectCardText(child, out)
		}
	case map[string]any:
		if tag, _ := value["tag"].(string); tag == "table" {
			collectCardTable(value, out)
			return
		}
		if title, ok := value["title"]; ok {
			if text, ok := title.(string); ok {
				appendCardLine(text, out)
			} else {
				collectCardText(title, out)
			}
		}
		tag, _ := value["tag"].(string)
		if tag == "plain_text" || tag == "lark_md" || tag == "markdown" {
			if content, ok := value["content"].(string); ok {
				appendCardLine(content, out)
			}
		}
		for _, key := range []string{"header", "body", "elements", "columns", "text", "fields", "actions"} {
			if child, ok := value[key]; ok {
				collectCardText(child, out)
			}
		}
	}
}

func collectCardTable(table map[string]any, out *[]string) {
	columns, _ := table["columns"].([]any)
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		entry, ok := column.(map[string]any)
		if !ok {
			continue
		}
		if label, ok := entry["display_name"].(string); ok {
			appendCardLine(label, out)
		}
		if name, ok := entry["name"].(string); ok {
			names = append(names, name)
		}
	}
	rows, _ := table["rows"].([]any)
	for _, row := range rows {
		cells, ok := row.(map[string]any)
		if !ok {
			continue
		}
		values := make([]string, 0, len(names))
		for _, name := range names {
			cell, _ := cells[name].(string)
			values = append(values, strings.TrimSpace(cell))
		}
		appendCardLine(strings.Join(values, " | "), out)
	}
}

func appendCardLine(raw string, out *[]string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return
	}
	if len(*out) > 0 && (*out)[len(*out)-1] == text {
		return
	}
	*out = append(*out, text)
}

func replaceFilePlaceholder(text string, resource channeltypes.Resource, label string) string {
	if resource.FileName != "" {
		text = strings.ReplaceAll(text, `<file key="`+resource.FileKey+`" name="`+resource.FileName+`"/>`, label)
	}
	return strings.ReplaceAll(text, `<file key="`+resource.FileKey+`"/>`, label)
}
