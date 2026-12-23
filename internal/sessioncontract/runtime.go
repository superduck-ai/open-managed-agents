package sessioncontract

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
)

const HarnessControlSubjectPrefix = "oma.harness.control.v1."
const CloudHarnessRuntime = "cloud_harness"
const BrainRuntime = "oma_brain_dsh"
const HarnessInputMaxBytes = 512 << 10
const HarnessImageInputMaxBytes = 4 << 20
const HarnessToolResultMaxBytes = 64 << 10
const HarnessToolResultSpillPreviewMaxBytes = 16 << 10
const HarnessToolMediaMaxBytes = 5 << 20
const HarnessMaxSubagentThreads = 25
const HarnessMaxQueuedTurnsPerSession = 64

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

func HarnessToolConcurrencySafe(name string) bool {
	switch strings.ToLower(name) {
	case "read", "grep", "glob", "web_search", "web_fetch":
		return true
	default:
		return false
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

func NeedsDocumentPreparation(blockType, sourceType, data, attachmentFileID, unavailableReason string) bool {
	if blockType != messagemedia.BlockDocument {
		return false
	}
	if attachmentFileID != "" || unavailableReason != "" {
		return false
	}
	if sourceType == messagemedia.SourceText && data != "" {
		return false
	}
	return true
}

type HarnessUserContentBlock struct {
	Type              string `json:"type"`
	Text              string `json:"text,omitempty"`
	SourceType        string `json:"source_type,omitempty"`
	MediaType         string `json:"media_type,omitempty"`
	Data              string `json:"data,omitempty"`
	FileID            string `json:"file_id,omitempty"`
	URL               string `json:"url,omitempty"`
	Title             string `json:"title,omitempty"`
	Context           string `json:"context,omitempty"`
	AttachmentFileID  string `json:"attachment_file_id,omitempty"`
	SandboxPath       string `json:"sandbox_path,omitempty"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	AttachmentSHA256  string `json:"attachment_sha256,omitempty"`
	SizeBytes         int64  `json:"size_bytes,omitempty"`
	Width             int    `json:"width,omitempty"`
	Height            int    `json:"height,omitempty"`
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

func (u HarnessUserInput) HasDocuments() bool {
	return slices.ContainsFunc(u.Blocks, func(block HarnessUserContentBlock) bool {
		return block.Type == messagemedia.BlockDocument
	})
}

func (u HarnessUserInput) HasMedia() bool {
	return u.HasImages() || u.HasDocuments()
}

type HarnessChoiceOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type HarnessChoiceQuestion struct {
	ID                   string                `json:"id"`
	Header               string                `json:"header,omitempty"`
	AlternateMultiSelect bool                  `json:"multi_select"`
	Question             string                `json:"question"`
	Options              []HarnessChoiceOption `json:"options,omitempty"`
	MultiSelect          bool                  `json:"multiSelect"`
}

func (q HarnessChoiceQuestion) IsMultiSelect() bool {
	return q.MultiSelect || q.AlternateMultiSelect
}

type HarnessChoiceQuestionnaire struct {
	Questions []HarnessChoiceQuestion
}

type HarnessChoiceResponse struct {
	ID     string `json:"custom_tool_use_id"`
	Failed bool   `json:"is_error"`
	Text   string `json:"-"`
}

func ParseHarnessChoiceQuestionnaire(payload json.RawMessage) (HarnessChoiceQuestionnaire, error) {
	var input struct {
		Questions []HarnessChoiceQuestion `json:"questions"`
	}
	if err := json.Unmarshal(payload, &input); err != nil {
		return HarnessChoiceQuestionnaire{}, err
	}
	if len(input.Questions) == 0 {
		return HarnessChoiceQuestionnaire{}, errors.New("cloud harness requires at least one question")
	}
	questionIDs := make(map[string]struct{}, len(input.Questions))
	for _, question := range input.Questions {
		if strings.TrimSpace(question.ID) == "" || strings.TrimSpace(question.Question) == "" {
			return HarnessChoiceQuestionnaire{}, errors.New("questions require non-empty ids and text")
		}
		if _, duplicate := questionIDs[question.ID]; duplicate {
			return HarnessChoiceQuestionnaire{}, errors.New("question ids must be unique")
		}
		questionIDs[question.ID] = struct{}{}
		labels := make(map[string]struct{}, len(question.Options))
		for _, option := range question.Options {
			label := strings.TrimSpace(option.Label)
			if label == "" {
				return HarnessChoiceQuestionnaire{}, errors.New("question options must have labels")
			}
			if _, duplicate := labels[label]; duplicate {
				return HarnessChoiceQuestionnaire{}, errors.New("question options must be distinct")
			}
			labels[label] = struct{}{}
		}
	}
	return HarnessChoiceQuestionnaire{Questions: input.Questions}, nil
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
	hasDocument := false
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
		case messagemedia.BlockDocument:
			block, err := messagemedia.ParseBlock(raw)
			if err != nil {
				return HarnessUserInput{}, err
			}
			if err := messagemedia.ValidateInline(block); err != nil {
				return HarnessUserInput{}, err
			}
			hasDocument = true
			entry := HarnessUserContentBlock{
				Type:       messagemedia.BlockDocument,
				SourceType: block.Source.Type,
				MediaType:  block.InlineMediaType(),
				Data:       block.Source.Data,
				FileID:     block.Source.FileID,
				URL:        block.Source.URL,
			}
			if block.Title != nil {
				entry.Title = *block.Title
			}
			if block.Context != nil {
				entry.Context = *block.Context
			}
			blocks = append(blocks, entry)
		default:
			return HarnessUserInput{}, errors.New("cloud harness supports text, image, and document blocks only")
		}
	}
	if text.Len() == 0 && !hasImage && !hasDocument {
		return HarnessUserInput{}, errors.New("cloud harness requires nonempty text, image, or document content")
	}
	if !hasImage && !hasDocument {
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

type harnessChoiceAnswer struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom"`
}

type harnessChoiceAnswerForm struct {
	Answers []harnessChoiceAnswer `json:"answers"`
}

func decodeHarnessChoiceAnswerForm(text string) (harnessChoiceAnswerForm, bool, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return harnessChoiceAnswerForm{}, false, false
	}
	var form harnessChoiceAnswerForm
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&form); err != nil || form.Answers == nil {
		return harnessChoiceAnswerForm{}, true, false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return harnessChoiceAnswerForm{}, true, false
	}
	return form, true, true
}

func (q HarnessChoiceQuestion) acceptsAnswer(answer harnessChoiceAnswer) bool {
	if answer.Selected == nil {
		return false
	}
	seen := make(map[string]struct{}, len(answer.Selected))
	for _, label := range answer.Selected {
		if _, duplicate := seen[label]; duplicate {
			return false
		}
		if !slices.ContainsFunc(q.Options, func(option HarnessChoiceOption) bool { return option.Label == label }) {
			return false
		}
		seen[label] = struct{}{}
	}
	if !q.IsMultiSelect() {
		if len(answer.Selected) > 1 {
			return false
		}
		if len(answer.Selected) > 0 && strings.TrimSpace(answer.Custom) != "" {
			return false
		}
	}
	return true
}

func (q HarnessChoiceQuestionnaire) acceptsForm(form harnessChoiceAnswerForm) bool {
	if len(form.Answers) != len(q.Questions) {
		return false
	}
	byID := make(map[string]harnessChoiceAnswer, len(form.Answers))
	for _, answer := range form.Answers {
		if _, duplicate := byID[answer.ID]; duplicate {
			return false
		}
		byID[answer.ID] = answer
	}
	for _, question := range q.Questions {
		answer, found := byID[question.ID]
		if !found || !question.acceptsAnswer(answer) {
			return false
		}
	}
	return true
}

func (q HarnessChoiceQuestionnaire) Accepts(response HarnessChoiceResponse) bool {
	if response.Failed {
		return true
	}
	form, isObject, valid := decodeHarnessChoiceAnswerForm(response.Text)
	if isObject {
		return valid && q.acceptsForm(form)
	}
	if len(q.Questions) != 1 || q.Questions[0].IsMultiSelect() {
		return false
	}
	return slices.ContainsFunc(q.Questions[0].Options, func(option HarnessChoiceOption) bool { return option.Label == response.Text })
}
