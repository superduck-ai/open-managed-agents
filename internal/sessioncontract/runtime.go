package sessioncontract

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
)

const CloudHarnessRuntime = "cloud_harness"
const HarnessInputMaxBytes = 512 << 10
const HarnessImageInputMaxBytes = 4 << 20
const HarnessToolResultMaxBytes = 64 << 10
const HarnessToolMediaMaxBytes = 5 << 20

const HarnessAskUserQuestion = "AskUserQuestion"
const HarnessSkillTool = "skill"

const (
	HarnessToolPoolSandbox = "sandbox"
	HarnessToolPoolMCP     = "mcp"
	HarnessToolPoolHost    = "host"
)

func IsMCPToolName(name string) bool {
	return strings.HasPrefix(name, "mcp__")
}

func HarnessToolPool(name string) string {
	if IsMCPToolName(name) {
		return HarnessToolPoolMCP
	}
	switch strings.ToLower(name) {
	case "bash", "read", "write", "edit", "grep", "glob":
		return HarnessToolPoolSandbox
	default:
		return ""
	}
}

type HarnessToolMedia struct {
	MediaType        string `json:"media_type"`
	Data             string `json:"data,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
}

type HarnessToolResult struct {
	Text   string             `json:"text"`
	Media  []HarnessToolMedia `json:"media,omitempty"`
	Failed bool               `json:"failed"`
}

type HarnessUserContentBlock struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	SourceType       string `json:"source_type,omitempty"`
	MediaType        string `json:"media_type,omitempty"`
	Data             string `json:"data,omitempty"`
	FileID           string `json:"file_id,omitempty"`
	URL              string `json:"url,omitempty"`
	AttachmentSHA256 string `json:"attachment_sha256,omitempty"`
	SizeBytes        int64  `json:"size_bytes,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
}

type HarnessUserInput struct {
	Text     string
	Blocks   []HarnessUserContentBlock
	Metadata json.RawMessage
}

func (u HarnessUserInput) HasImages() bool {
	return slices.ContainsFunc(u.Blocks, func(block HarnessUserContentBlock) bool {
		return block.Type == messagemedia.BlockImage
	})
}

type HarnessChoiceOption struct {
	Label string `json:"label"`
}

type HarnessChoiceQuestion struct {
	ID                   string                `json:"id"`
	AlternateMultiSelect bool                  `json:"multi_select"`
	Question             string                `json:"question"`
	Options              []HarnessChoiceOption `json:"options"`
	MultiSelect          bool                  `json:"multiSelect"`
}

type HarnessChoiceResponse struct {
	ID     string `json:"custom_tool_use_id"`
	Failed bool   `json:"is_error"`
	Text   string `json:"-"`
}

func ParseHarnessChoiceQuestion(payload json.RawMessage) (HarnessChoiceQuestion, error) {
	var input struct {
		Questions []HarnessChoiceQuestion `json:"questions"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return HarnessChoiceQuestion{}, err
	}
	if len(input.Questions) != 1 {
		return HarnessChoiceQuestion{}, errors.New("cloud harness requires one question")
	}
	question := input.Questions[0]
	if strings.TrimSpace(question.ID) == "" || strings.TrimSpace(question.Question) == "" || question.MultiSelect || question.AlternateMultiSelect || len(question.Options) < 2 || len(question.Options) > 4 {
		return HarnessChoiceQuestion{}, errors.New("cloud harness requires a single-select question with two to four options")
	}
	labels := make(map[string]struct{}, len(question.Options))
	for _, option := range question.Options {
		label := strings.TrimSpace(option.Label)
		if label == "" {
			return HarnessChoiceQuestion{}, errors.New("question options must have labels")
		}
		if _, duplicate := labels[label]; duplicate {
			return HarnessChoiceQuestion{}, errors.New("question options must be distinct")
		}
		labels[label] = struct{}{}
	}
	return question, nil
}

func ParseHarnessChoiceResponse(payload json.RawMessage) (HarnessChoiceResponse, error) {
	var response HarnessChoiceResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return HarnessChoiceResponse{}, err
	}
	if response.ID == "" {
		return HarnessChoiceResponse{}, errors.New("cloud harness requires a custom_tool_use_id")
	}
	text, err := harnessInputText(payload, response.Failed)
	if err != nil {
		return HarnessChoiceResponse{}, err
	}
	response.Text = text
	if response.Failed && response.Text == "" {
		response.Text = "The user declined to answer."
	}
	return response, nil
}

func ParseHarnessUserInput(payload json.RawMessage) (HarnessUserInput, error) {
	var input struct {
		Content  []json.RawMessage `json:"content"`
		Metadata json.RawMessage   `json:"metadata"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return HarnessUserInput{}, err
	}
	if string(input.Metadata) == "null" {
		input.Metadata = nil
	}
	var text strings.Builder
	blocks := make([]HarnessUserContentBlock, 0, len(input.Content))
	hasImage := false
	for _, raw := range input.Content {
		var header struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &header); err != nil {
			return HarnessUserInput{}, err
		}
		switch header.Type {
		case "text":
			if text.Len() != 0 {
				text.WriteByte('\n')
			}
			text.WriteString(header.Text)
			blocks = append(blocks, HarnessUserContentBlock{Type: "text", Text: header.Text})
		case messagemedia.BlockImage:
			block, err := messagemedia.ParseBlock(raw)
			if err != nil {
				return HarnessUserInput{}, err
			}
			if err := messagemedia.ValidateInline(block); err != nil {
				return HarnessUserInput{}, err
			}
			hasImage = true
			blocks = append(blocks, HarnessUserContentBlock{
				Type:       messagemedia.BlockImage,
				SourceType: block.Source.Type,
				MediaType:  block.Source.MediaType,
				Data:       block.Source.Data,
				FileID:     block.Source.FileID,
				URL:        block.Source.URL,
			})
		default:
			return HarnessUserInput{}, errors.New("cloud harness supports text and image blocks only")
		}
	}
	if text.Len() == 0 && !hasImage {
		return HarnessUserInput{}, errors.New("cloud harness requires nonempty text or image content")
	}
	if !hasImage {
		blocks = nil
	}
	return HarnessUserInput{Text: text.String(), Blocks: blocks, Metadata: input.Metadata}, nil
}

func harnessInputText(payload json.RawMessage, allowEmpty bool) (string, error) {
	var message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(payload, &message); err != nil {
		return "", err
	}
	var text strings.Builder
	for _, block := range message.Content {
		if block.Type != "text" {
			return "", errors.New("cloud harness supports text blocks only")
		}
		if text.Len() != 0 {
			text.WriteByte('\n')
		}
		text.WriteString(block.Text)
	}
	if !allowEmpty && text.Len() == 0 {
		return "", errors.New("cloud harness requires nonempty text")
	}
	return text.String(), nil
}

func (q HarnessChoiceQuestion) Accepts(response HarnessChoiceResponse) bool {
	if response.Failed {
		return true
	}
	label := response.Text
	var form struct {
		Answers []struct {
			ID       string   `json:"id"`
			Selected []string `json:"selected"`
			Custom   string   `json:"custom"`
		} `json:"answers"`
	}
	if err := json.Unmarshal([]byte(label), &form); err == nil && len(form.Answers) == 1 {
		answer := form.Answers[0]
		if answer.ID != q.ID {
			return false
		}
		if strings.TrimSpace(answer.Custom) != "" {
			return len(answer.Selected) == 0
		}
		if len(answer.Selected) != 1 {
			return false
		}
		label = answer.Selected[0]
	}
	return slices.ContainsFunc(q.Options, func(option HarnessChoiceOption) bool { return option.Label == label })
}
