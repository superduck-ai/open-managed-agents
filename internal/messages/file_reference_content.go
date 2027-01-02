package messages

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"

	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

type messageFileBlock struct {
	Type   string `json:"type"`
	Source struct {
		Type   string `json:"type"`
		FileID string `json:"file_id"`
	} `json:"source"`
	Content json.RawMessage `json:"content"`
}

type messageFileText struct {
	Type    string `json:"type"`
	Title   string `json:"title,omitempty"`
	Context string `json:"context,omitempty"`
	Content string `json:"content"`
}

type messageFileDocument struct {
	Title     string `json:"title"`
	Context   string `json:"context"`
	Citations struct {
		Enabled bool `json:"enabled"`
	} `json:"citations"`
}

type messageInlineFileSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

var (
	errDuplicateJSONKey   = errors.New("duplicate JSON key")
	errExpectedJSONObject = errors.New("expected JSON object")
)

type byteSpanReplacement struct {
	start int
	end   int
	data  []byte
}

func resolveMessageFileReferences(body []byte, load messageFileLoader) ([]byte, *httpapi.Error) {
	msgStart, msgEnd, found, err := locateTopLevelFieldSpan(body, "messages")
	if err != nil {
		return nil, fileReferenceInvalidRequestError()
	}
	if !found {
		return body, nil
	}
	resolvedMessages, changed, apiErr := spliceMessagesFileReferences(body[msgStart:msgEnd], load)
	if apiErr != nil {
		return nil, apiErr
	}
	if !changed {
		return body, nil
	}
	encoded := applyByteSpanReplacements(body, []byteSpanReplacement{{start: msgStart, end: msgEnd, data: resolvedMessages}})
	if int64(len(encoded)) > llmproviders.MaxMessagesRequestBodyBytes {
		return nil, fileReferenceTooLargeError()
	}
	return encoded, nil
}

func spliceMessagesFileReferences(raw []byte, load messageFileLoader) ([]byte, bool, *httpapi.Error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return raw, false, nil
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '[' {
		return raw, false, nil
	}
	var replacements []byteSpanReplacement
	for decoder.More() {
		itemStart := jsonValueStart(raw, int(decoder.InputOffset()))
		var item json.RawMessage
		if err := decoder.Decode(&item); err != nil {
			return raw, false, nil
		}
		itemEnd := int(decoder.InputOffset())
		contentStart, contentEnd, hasContent, spanErr := locateTopLevelFieldSpan(raw[itemStart:itemEnd], "content")
		if spanErr != nil {
			if errors.Is(spanErr, errDuplicateJSONKey) {
				return nil, false, fileReferenceInvalidRequestError()
			}
			if errors.Is(spanErr, errExpectedJSONObject) {
				return raw, false, nil
			}
			return nil, false, fileReferenceInvalidRequestError()
		}
		if !hasContent {
			continue
		}
		absStart := itemStart + contentStart
		absEnd := itemStart + contentEnd
		content, replaced, apiErr := resolveMessageFileContent(raw[absStart:absEnd], load)
		if apiErr != nil {
			return nil, false, apiErr
		}
		if replaced {
			replacements = append(replacements, byteSpanReplacement{start: absStart, end: absEnd, data: content})
		}
	}
	if _, err := decoder.Token(); err != nil {
		return raw, false, nil
	}
	if len(replacements) == 0 {
		return raw, false, nil
	}
	return applyByteSpanReplacements(raw, replacements), true, nil
}

func locateTopLevelFieldSpan(body []byte, targetKey string) (int, int, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil {
		return 0, 0, false, err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return 0, 0, false, errExpectedJSONObject
	}
	found := false
	start := 0
	end := 0
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return 0, 0, false, err
		}
		key, ok := keyToken.(string)
		if !ok {
			return 0, 0, false, errors.New("expected JSON string key")
		}
		valStart := jsonValueStart(body, int(decoder.InputOffset()))
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return 0, 0, false, err
		}
		valEnd := int(decoder.InputOffset())
		if key == targetKey {
			if found {
				return 0, 0, false, errDuplicateJSONKey
			}
			found = true
			start = valStart
			end = valEnd
		}
	}
	if _, err := decoder.Token(); err != nil {
		return 0, 0, false, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return 0, 0, false, errors.New("unexpected trailing JSON data")
	}
	return start, end, found, nil
}

func jsonValueStart(body []byte, offset int) int {
	for offset < len(body) {
		switch body[offset] {
		case ' ', '\t', '\r', '\n', ':', ',':
			offset++
		default:
			return offset
		}
	}
	return offset
}

func applyByteSpanReplacements(source []byte, replacements []byteSpanReplacement) []byte {
	delta := 0
	for _, rep := range replacements {
		delta += len(rep.data) - (rep.end - rep.start)
	}
	out := make([]byte, 0, len(source)+delta)
	cursor := 0
	for _, rep := range replacements {
		out = append(out, source[cursor:rep.start]...)
		out = append(out, rep.data...)
		cursor = rep.end
	}
	out = append(out, source[cursor:]...)
	return out
}

func marshalNoEscapeHTML(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

func resolveMessageFileContent(raw json.RawMessage, load messageFileLoader) (json.RawMessage, bool, *httpapi.Error) {
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return raw, false, nil
	}
	changed := false
	for i, raw := range blocks {
		var block messageFileBlock
		if json.Unmarshal(raw, &block) != nil {
			if (block.Type == "document" || block.Type == "image") && block.Source.Type == "file" {
				return nil, false, fileReferenceInvalidRequestError()
			}
			continue
		}
		var replacement json.RawMessage
		var replaced bool
		var err *httpapi.Error
		switch {
		case (block.Type == "document" || block.Type == "image") && block.Source.Type == "file":
			if block.Source.FileID == "" {
				return nil, false, fileReferenceInvalidRequestError()
			}
			file, loadErr := load(block.Source.FileID)
			if loadErr != nil {
				return nil, false, loadErr
			}
			replacement, err = resolvedMessageFileBlock(raw, block, file)
			replaced = true
		case block.Type == "tool_result":
			contentStart, contentEnd, hasContent, spanErr := locateTopLevelFieldSpan(raw, "content")
			if spanErr != nil {
				return nil, false, fileReferenceInvalidRequestError()
			}
			if !hasContent {
				continue
			}
			content, updated, childErr := resolveMessageFileContent(raw[contentStart:contentEnd], load)
			if childErr != nil {
				return nil, false, childErr
			}
			if updated {
				replacement = applyByteSpanReplacements(raw, []byteSpanReplacement{{start: contentStart, end: contentEnd, data: content}})
				replaced = true
			}
		}
		if err != nil {
			return nil, false, err
		}
		if replaced {
			blocks[i] = replacement
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	encoded, err := marshalNoEscapeHTML(blocks)
	if err != nil {
		return nil, false, fileReferenceInvalidRequestError()
	}
	return encoded, true, nil
}

func resolvedMessageFileBlock(raw json.RawMessage, block messageFileBlock, file messageFileContent) (json.RawMessage, *httpapi.Error) {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil {
		return nil, fileReferenceInvalidRequestError()
	}
	var source messageInlineFileSource
	switch {
	case block.Type == "document" && file.mediaType == "text/plain":
		var attributes messageFileDocument
		if json.Unmarshal(raw, &attributes) != nil {
			return nil, fileReferenceInvalidRequestError()
		}
		if !attributes.Citations.Enabled {
			document, _ := marshalNoEscapeHTML(messageFileText{Type: "document", Title: attributes.Title, Context: attributes.Context, Content: string(file.data)})
			encoded, _ := marshalNoEscapeHTML(struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{Type: "text", Text: string(document)})
			return encoded, nil
		}
		source = messageInlineFileSource{Type: "text", MediaType: "text/plain", Data: string(file.data)}
	case block.Type == "document" && file.mediaType == "application/pdf":
		source = encodedMessageFileSource(file)
	case block.Type == "image" && (file.mediaType == "image/png" || file.mediaType == "image/jpeg" || file.mediaType == "image/gif" || file.mediaType == "image/webp"):
		source = encodedMessageFileSource(file)
	default:
		return nil, fileReferenceInvalidTypeError()
	}
	envelope["source"], _ = marshalNoEscapeHTML(source)
	encoded, err := marshalNoEscapeHTML(envelope)
	if err != nil {
		return nil, fileReferenceInvalidRequestError()
	}
	return encoded, nil
}

func encodedMessageFileSource(file messageFileContent) messageInlineFileSource {
	return messageInlineFileSource{Type: "base64", MediaType: file.mediaType, Data: base64.StdEncoding.EncodeToString(file.data)}
}
