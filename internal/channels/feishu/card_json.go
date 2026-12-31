package feishu

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

type cardDocument struct {
	components int
	Schema     string         `json:"schema"`
	Header     jsontext.Value `json:"header,omitempty"`
	Config     struct {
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

const (
	maxCardBytes      = 28 << 10
	maxCardComponents = 200
)

func cardSource(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "```") && !strings.HasPrefix(text, "~~~") {
		return text, true
	}
	marker := text[:1]
	opener, body, ok := strings.Cut(text, "\n")
	lang := strings.TrimLeft(opener, marker)
	size := len(opener) - len(lang)
	lang = strings.TrimSpace(lang)
	if !ok || lang != "" && !strings.EqualFold(lang, "json") {
		return "", false
	}
	if i := strings.LastIndexByte(body, '\n'); i >= 0 {
		closer := strings.TrimSpace(body[i+1:])
		if len(closer) >= size && strings.Trim(closer, marker) == "" {
			return strings.TrimSpace(body[:i]), true
		}
	}
	return strings.TrimSpace(body), false
}

func pendingCard(raw string, card *cardDocument) bool {
	if card.Schema != "" {
		return card.Schema == "2.0"
	}
	if card.Body.Elements != nil {
		return true
	}
	first := strings.TrimSpace(raw[1:])
	key, value, found := strings.Cut(first, ":")
	if !found {
		return strings.HasPrefix(`"schema"`, strings.TrimSpace(key))
	}
	return strings.TrimSpace(key) == `"schema"` && strings.HasPrefix(`"2.0"`, strings.TrimSpace(value))
}

func parseCard(text, status string) (*cardDocument, bool) {
	raw, closed := cardSource(text)
	if !strings.HasPrefix(raw, "{") {
		return nil, false
	}
	var card cardDocument
	data := jsontext.Value(raw)
	if err := json.Unmarshal(data, &card); err != nil || !closed {
		return nil, pendingCard(raw, &card) && (!closed || !data.IsValid())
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
	var budget cardBudget
	if err != nil || len(normalized) > maxCardBytes || !budget.valid(normalized, false) {
		return nil, false
	}
	card.components = budget.components
	return &card, false
}

type cardBudget struct {
	components, charts int
	ids                map[string]bool
}

type cardNode struct {
	Tag         string                    `json:"tag"`
	Behaviors   []cardBehavior            `json:"behaviors"`
	ChartSpec   chartSpec                 `json:"chart_spec"`
	AspectRatio string                    `json:"aspect_ratio"`
	ElementID   string                    `json:"element_id"`
	ImageKey    string                    `json:"img_key"`
	Extra       map[string]jsontext.Value `json:",embed"`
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
	if b.components > maxCardComponents-10 {
		return false
	}
	if n.ElementID != "" {
		if b.ids == nil {
			b.ids = make(map[string]bool)
		}
		if b.ids[n.ElementID] {
			return false
		}
		b.ids[n.ElementID] = true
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
		return b.charts <= 5 && n.ChartSpec.valid(n.AspectRatio)
	}
	return false
}

type chartSpec struct {
	Type        string         `json:"type"`
	Data        jsontext.Value `json:"data"`
	X           jsontext.Value `json:"xField"`
	Y           jsontext.Value `json:"yField"`
	SeriesField string         `json:"seriesField"`
	Series      []chartSpec    `json:"series"`
}

func (s chartSpec) valid(ratio string) bool {
	switch ratio {
	case "", "1:1", "2:1", "4:3", "16:9":
	default:
		return false
	}
	var datasets []chartData
	switch s.Data.Kind() {
	case '{':
		datasets = make([]chartData, 1)
		if json.Unmarshal(s.Data, &datasets[0]) != nil {
			return false
		}
	case '[':
		if json.Unmarshal(s.Data, &datasets) != nil || len(datasets) == 0 {
			return false
		}
	default:
		return false
	}
	for _, data := range datasets {
		if len(data.Values) == 0 {
			return false
		}
	}
	if s.Type == "common" {
		if len(s.Series) == 0 {
			return false
		}
		for _, series := range s.Series {
			if !series.validFields() {
				return false
			}
		}
		return true
	}
	return s.validFields()
}

type chartData struct {
	Values []map[string]jsontext.Value `json:"values"`
}

func (s chartSpec) validFields() bool {
	switch s.Type {
	case "line", "area", "bar", "scatter":
		return chartField(s.X) && chartField(s.Y)
	case "pie", "radar", "funnel", "linearProgress", "circularProgress", "wordCloud":
		return true
	}
	return false
}

func chartField(raw jsontext.Value) bool {
	if raw.Kind() == '"' {
		var field string
		return json.Unmarshal(raw, &field) == nil && strings.TrimSpace(field) != ""
	}
	var fields []string
	return json.Unmarshal(raw, &fields) == nil && len(fields) > 0 && !slices.ContainsFunc(fields, func(field string) bool { return strings.TrimSpace(field) == "" })
}
