package feishu

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"regexp"
	"strings"
)

type cardDocument struct {
	Schema string         `json:"schema"`
	Header jsontext.Value `json:"header,omitempty"`
	Config struct {
		UpdateMulti bool `json:"update_multi"`
		Summary     struct {
			Content string         `json:"content"`
			Extra   jsontext.Value `json:",embed"`
		} `json:"summary"`
		Extra jsontext.Value `json:",embed"`
	} `json:"config"`
	Body struct {
		Elements []jsontext.Value `json:"elements"`
		Extra    jsontext.Value   `json:",embed"`
	} `json:"body"`
	Extra jsontext.Value `json:",embed"`
}

func cardSource(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "```") {
		return text, true
	}
	lang, body, ok := strings.Cut(text[3:], "\n")
	if !ok || strings.TrimSpace(lang) != "" && !strings.EqualFold(strings.TrimSpace(lang), "json") {
		return "", false
	}
	body, closed := strings.CutSuffix(body, "```")
	return strings.TrimSpace(body), closed
}

func parseCard(text, status string) (*cardDocument, bool) {
	raw, closed := cardSource(text)
	if !strings.HasPrefix(raw, "{") {
		return nil, false
	}
	var card cardDocument
	data := jsontext.Value(raw)
	if !closed || json.Unmarshal(data, &card) != nil {
		first := strings.TrimSpace(raw[1:])
		candidate := strings.HasPrefix(`"schema"`, first) || strings.HasPrefix(`"body"`, first) || strings.Contains(raw, `"schema"`) || strings.Contains(raw, `"body"`)
		return nil, candidate && (!closed || !data.IsValid())
	}
	if card.Schema != "2.0" || len(card.Body.Elements) == 0 {
		return nil, false
	}
	var header struct {
		Title struct {
			Content string `json:"content"`
		} `json:"title"`
	}
	if len(card.Header) > 0 && json.Unmarshal(card.Header, &header) != nil {
		return nil, false
	}
	card.Config.UpdateMulti = true
	card.Config.Summary.Content = cmp.Or(card.Config.Summary.Content, header.Title.Content, status, "已完成")
	normalized, err := json.Marshal(card)
	if err != nil || len(normalized) > 28<<10 || !new(cardBudget).valid(normalized, false) {
		return nil, false
	}
	return &card, false
}

type cardBudget struct{ components, charts int }

type cardNode struct {
	Tag       string         `json:"tag"`
	Behaviors []cardBehavior `json:"behaviors"`
	ChartSpec struct {
		Type string `json:"type"`
	} `json:"chart_spec"`
	ImageKey string                    `json:"img_key"`
	Extra    map[string]jsontext.Value `json:",embed"`
}

type cardBehavior struct {
	Type    string `json:"type"`
	URL     string `json:"url"`
	Default string `json:"default_url"`
	PC      string `json:"pc_url"`
	Android string `json:"android_url"`
	IOS     string `json:"ios_url"`
}

func (b cardBehavior) valid() bool {
	if b.Type != "open_url" || b.Default == "" && b.URL == "" {
		return false
	}
	for _, link := range []string{b.URL, b.Default, b.PC, b.Android, b.IOS} {
		if link == "" {
			continue
		}
		u, err := url.Parse(link)
		if err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http" {
			return false
		}
	}
	return true
}

func (b *cardBudget) valid(raw jsontext.Value, component bool) bool {
	if raw.Kind() != '{' {
		return false
	}
	var n cardNode
	if json.Unmarshal(raw, &n) != nil || component && n.Tag == "" {
		return false
	}
	if n.Tag != "" && !b.allow(n) {
		return false
	}
	for _, behavior := range n.Behaviors {
		if !behavior.valid() {
			return false
		}
	}
	for key, value := range n.Extra {
		switch key {
		case "callback", "action", "actions", "form_action_type":
			return false
		case "rows":
			if n.Tag == "table" {
				continue
			}
		}
		required := key == "elements" || key == "columns" && n.Tag == "column_set"
		if value.Kind() == '[' {
			var items []jsontext.Value
			if json.Unmarshal(value, &items) != nil {
				return false
			}
			for _, item := range items {
				if (required || item.Kind() == '{') && !b.valid(item, required) {
					return false
				}
			}
		} else if required || value.Kind() == '{' && !b.valid(value, false) {
			return false
		}
	}
	return true
}

var imageKey = regexp.MustCompile(`^img_[A-Za-z0-9_-]+$`)

func (b *cardBudget) allow(n cardNode) bool {
	b.components++
	if b.components > 190 {
		return false
	}
	switch n.Tag {
	case "markdown", "table", "hr", "div", "column_set", "column", "collapsible_panel", "note", "plain_text", "lark_md", "person", "person_list":
		return true
	case "img":
		return imageKey.MatchString(n.ImageKey) && n.Extra["url"] == nil
	case "button":
		return len(n.Behaviors) > 0 && n.Extra["value"] == nil && n.Extra["url"] == nil
	case "chart":
		b.charts++
		return b.charts <= 5 && strings.TrimSpace(n.ChartSpec.Type) != ""
	}
	return false
}
