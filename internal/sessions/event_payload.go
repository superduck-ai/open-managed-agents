package sessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

func parseRequiredRawString(raw json.RawMessage, name string) (string, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return "", fmt.Errorf("%s is required", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s must be non-empty", name)
	}
	return value, nil
}

func nullableStringOrMissing(raw json.RawMessage, name string) (*string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	return nullableStringFromRaw(raw, name)
}

func nullableStringFromRaw(raw json.RawMessage, name string) (*string, error) {
	if httpapi.IsJSONNull(raw) {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s must be a string or null", name)
	}
	return &value, nil
}

func sessionUpdateTitle(raw json.RawMessage) (*string, error) {
	title, err := nullableStringFromRaw(raw, "title")
	if err == nil && title != nil && (*title == "" || utf8.RuneCountInString(*title) > 500) {
		return nil, errSessionUpdateTitleLength
	}
	return title, err
}

func validateMetadataEntries(metadata map[string]string) error {
	delete(metadata, "_oma_runtime_user_uuid")
	return httpapi.ValidateMetadataEntryLimit(metadata, 16, "metadata may contain at most 16 entries")
}

func rawOrDefault(raw json.RawMessage, fallback string) json.RawMessage {
	if len(raw) > 0 {
		return raw
	}
	return json.RawMessage(fallback)
}

func (h *Handler) primaryOrphanToolUseIDsWithChildCopies(ctx context.Context, sessionID, threadID string, records []db.SessionEvent) (map[string]struct{}, error) {
	if strings.TrimSpace(threadID) != "" || len(records) == 0 {
		return nil, nil
	}
	workspaceID := records[0].WorkspaceUUID
	seen := make(map[string]struct{})
	toolUseIDs := make([]string, 0)
	for _, record := range records {
		if id := primaryOrphanToolProjectionUseID(record); id != "" {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			toolUseIDs = append(toolUseIDs, id)
		}
	}
	if len(toolUseIDs) == 0 {
		return nil, nil
	}
	return h.db.ChildSessionToolUseIDs(ctx, workspaceID, sessionID, toolUseIDs)
}

func primaryToolProjectionHidden(event db.SessionEvent, hiddenToolUseIDs map[string]struct{}) bool {
	if len(hiddenToolUseIDs) == 0 {
		return false
	}
	toolUseID := primaryOrphanToolProjectionUseID(event)
	if toolUseID == "" {
		return false
	}
	_, ok := hiddenToolUseIDs[toolUseID]
	return ok
}

func primaryOrphanToolProjectionUseID(event db.SessionEvent) string {
	if event.EventType == "user.tool_confirmation" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return ""
	}
	if hasSessionThreadOwnerField(payload) {
		return ""
	}
	eventType := strings.TrimSpace(event.EventType)
	if maevents.IsCrossPostedBlockingEvent(eventType) {
		// 历史数据里曾出现子线程工具事件先被无归属地写入 primary，随后又
		// 以 owner copy 写入子线程。primary 响应隐藏这种 orphan projection。
		return sessionToolUseID(payload)
	}
	if !isToolResultOrConfirmationEvent(eventType) {
		return ""
	}
	// Claude Code 的 tool_result 可能先作为无归属 primary projection 写入，
	// 再由对应的子线程 tool_use 提供真正 owner；响应层按 tool_use_id 过滤。
	return sessionToolReferenceID(payload)
}

func sessionToolUseID(payload map[string]any) string {
	return firstSessionPayloadString(payload, "tool_use_id", "mcp_tool_use_id", "custom_tool_use_id", "id")
}

func sessionToolReferenceID(payload map[string]any) string {
	if id := firstSessionPayloadString(payload, "tool_use_id", "mcp_tool_use_id", "custom_tool_use_id"); id != "" {
		return id
	}
	for _, field := range []string{"raw_tool_result", "message"} {
		if nested, ok := payload[field].(map[string]any); ok {
			if id := firstSessionPayloadString(nested, "tool_use_id", "mcp_tool_use_id", "custom_tool_use_id"); id != "" {
				return id
			}
		}
	}
	if content, ok := payload["content"].([]any); ok {
		for _, item := range content {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if id := firstSessionPayloadString(block, "tool_use_id", "mcp_tool_use_id", "custom_tool_use_id"); id != "" {
				return id
			}
		}
	}
	return ""
}

func isToolResultOrConfirmationEvent(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case "agent.tool_result", "agent.mcp_tool_result", "agent.custom_tool_result",
		"user.tool_result", "user.custom_tool_result", "user.tool_confirmation":
		return true
	default:
		return false
	}
}

func sessionEventPayloadForResponse(event db.SessionEvent, threadID string, useInputReceivedAt bool) json.RawMessage {
	if threadID == "" && event.ThreadExternalID != nil {
		threadID = *event.ThreadExternalID
	}
	return eventPayloadForResponse(event.Payload, event.ProcessedAt, threadID, sessionInputReceivedAt(event.EventType, event.CreatedAt, useInputReceivedAt))
}

func sessionInputReceivedAt(eventType string, createdAt time.Time, enabled bool) time.Time {
	if enabled && eventType == "user.message" {
		return createdAt
	}
	return time.Time{}
}

func eventPayloadForResponse(payloadRaw json.RawMessage, processedAt time.Time, threadID string, receivedAt time.Time) json.RawMessage {
	var payload map[string]any
	if err := json.Unmarshal(payloadRaw, &payload); err != nil {
		return payloadRaw
	}
	_, changed := payload["created_at"]
	delete(payload, "created_at")
	if !receivedAt.IsZero() {
		payload["received_at"] = formatEventTime(receivedAt)
		changed = true
	}

	if payload["type"] == "agent.thinking" {
		_, hasContent := payload["content"]
		_, hasMessage := payload["message"]
		if hasContent || hasMessage {
			delete(payload, "content")
			delete(payload, "message")
			changed = true
		}
	}
	if payload["type"] == "user.message" || payload["type"] == "user.tool_confirmation" {
		if processedAt.IsZero() {
			payload["processed_at"] = nil
		} else {
			payload["processed_at"] = formatEventTime(processedAt)
		}
		changed = true
	} else {
		changed = ensureSessionEventTimeField(payload, "processed_at", processedAt) || changed
	}
	threadMessage := payload["type"] == "agent.thread_message_sent" || payload["type"] == "agent.thread_message_received"
	if threadID != "" && (threadMessage || !hasSessionThreadOwnerField(payload)) && payload["session_thread_id"] != threadID {
		payload["session_thread_id"] = threadID
		changed = true
	}
	if !changed {
		return payloadRaw
	}
	raw, err := httpapi.MarshalRaw(payload)
	if err != nil {
		return payloadRaw
	}
	return raw
}

func hasSessionThreadOwnerField(payload map[string]any) bool {
	for _, field := range []string{"session_thread_id", "thread_id"} {
		if value, ok := payload[field].(string); ok && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func ensureSessionEventTimeField(payload map[string]any, field string, value time.Time) bool {
	if value.IsZero() {
		return false
	}
	if raw, ok := payload[field].(string); ok && strings.TrimSpace(raw) != "" {
		if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
			return false
		}
	}
	payload[field] = formatEventTime(value)
	return true
}

// Event times keep PostgreSQL's microsecond precision so live payloads match history.
func eventTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func formatEventTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseOrder(r *http.Request, defaultOrder string) (string, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("order"))
	if raw == "" {
		return defaultOrder, nil
	}
	if raw != "asc" && raw != "desc" {
		return "", errors.New("order must be asc or desc")
	}
	return raw, nil
}

func parseOptionalBool(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return value, nil
}

func parseOptionalPositiveInt(r *http.Request, name string) (*int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return nil, fmt.Errorf("%s must be at least 1", name)
	}
	return &value, nil
}

func parseRepeatedStatuses(r *http.Request) ([]string, error) {
	statuses := parseRepeatedQuery(r, "statuses[]", "statuses")
	for _, status := range statuses {
		switch status {
		case "rescheduling", "running", "idle", "terminated":
		default:
			return nil, errors.New("statuses must contain valid session statuses")
		}
	}
	return statuses, nil
}

func parseRepeatedQuery(r *http.Request, names ...string) []string {
	var values []string
	query := r.URL.Query()
	for _, name := range names {
		for _, value := range query[name] {
			for _, part := range strings.Split(value, ",") {
				part = strings.TrimSpace(part)
				if part != "" {
					values = append(values, part)
				}
			}
		}
	}
	return values
}

type sessionCursorPayload struct {
	CreatedAt    string `json:"created_at"`
	UUID         string `json:"uuid"`
	Direction    string `json:"direction,omitempty"`
	Order        string `json:"order,omitempty"`
	CreatedAtGT  string `json:"created_at_gt,omitempty"`
	CreatedAtGTE string `json:"created_at_gte,omitempty"`
	CreatedAtLT  string `json:"created_at_lt,omitempty"`
	CreatedAtLTE string `json:"created_at_lte,omitempty"`
}

type sessionCursorBinding struct {
	Order        string
	CreatedAtGT  *time.Time
	CreatedAtGTE *time.Time
	CreatedAtLT  *time.Time
	CreatedAtLTE *time.Time
}

func formatOptionalCursorTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func encodeSessionCursor(session db.Session, backward bool, binding sessionCursorBinding) string {
	direction := "next"
	if backward {
		direction = "prev"
	}
	data, _ := json.Marshal(sessionCursorPayload{
		CreatedAt:    session.CreatedAt.UTC().Format(time.RFC3339Nano),
		UUID:         session.UUID,
		Direction:    direction,
		Order:        binding.Order,
		CreatedAtGT:  formatOptionalCursorTime(binding.CreatedAtGT),
		CreatedAtGTE: formatOptionalCursorTime(binding.CreatedAtGTE),
		CreatedAtLT:  formatOptionalCursorTime(binding.CreatedAtLT),
		CreatedAtLTE: formatOptionalCursorTime(binding.CreatedAtLTE),
	})
	return base64.RawURLEncoding.EncodeToString(data)
}

// The server resolves the event's processing position from its ID.
type eventCursor struct {
	ExternalID string `json:"external_id"`
	Order      string `json:"order"`
}

func EncodeEventCursor(eventID, order string) string {
	data, _ := json.Marshal(eventCursor{ExternalID: eventID, Order: order})
	return base64.RawURLEncoding.EncodeToString(data)
}

func encodeThreadCursor(thread db.SessionThread) string {
	return encodeCursor(thread.CreatedAt, thread.UUID)
}

func encodeCursor(createdAt time.Time, resourceUUID string) string {
	data, _ := json.Marshal(map[string]any{"created_at": createdAt.UTC().Format(time.RFC3339Nano), "uuid": resourceUUID})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeSessionCursor(raw string, binding sessionCursorBinding) (*db.SessionPageCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("page cursor is invalid")
	}
	var payload sessionCursorPayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.CreatedAt == "" {
		return nil, errors.New("page cursor is invalid")
	}
	if _, err := uuid.Parse(payload.UUID); err != nil {
		return nil, errors.New("page cursor is invalid")
	}
	if payload.Direction != "" && payload.Direction != "next" && payload.Direction != "prev" {
		return nil, errors.New("page cursor is invalid")
	}
	if payload.Order != "" && payload.Order != binding.Order {
		return nil, errors.New("page cursor order does not match request order")
	}
	if payload.Order != "" {
		if payload.CreatedAtGT != formatOptionalCursorTime(binding.CreatedAtGT) ||
			payload.CreatedAtGTE != formatOptionalCursorTime(binding.CreatedAtGTE) ||
			payload.CreatedAtLT != formatOptionalCursorTime(binding.CreatedAtLT) ||
			payload.CreatedAtLTE != formatOptionalCursorTime(binding.CreatedAtLTE) {
			return nil, errors.New("page cursor created_at filter does not match request")
		}
	}
	createdAt, err := time.Parse(time.RFC3339Nano, payload.CreatedAt)
	if err != nil {
		return nil, errors.New("page cursor is invalid")
	}
	return &db.SessionPageCursor{
		CreatedAt: createdAt.UTC(),
		UUID:      payload.UUID,
		Backward:  payload.Direction == "prev",
	}, nil
}

func decodeEventCursor(raw, order string) (*db.SessionEventPageCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("page cursor is invalid")
	}
	var payload eventCursor
	if err := json.Unmarshal(data, &payload); err != nil || payload.ExternalID == "" {
		return nil, errors.New("page cursor is invalid")
	}
	// Cursors issued before order binding used the default ascending order.
	if payload.Order == "" {
		payload.Order = "asc"
	}
	if (payload.Order != "asc" && payload.Order != "desc") || payload.Order != order {
		return nil, errors.New("page cursor order does not match request order")
	}
	return &db.SessionEventPageCursor{ExternalID: payload.ExternalID}, nil
}

func decodeThreadCursor(raw string) (*db.SessionThreadPageCursor, error) {
	createdAt, resourceUUID, err := decodeCursor(raw)
	if err != nil || createdAt == nil {
		return nil, err
	}
	return &db.SessionThreadPageCursor{CreatedAt: *createdAt, UUID: resourceUUID}, nil
}

func decodeCursor(raw string) (*time.Time, string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, "", nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, "", errors.New("page cursor is invalid")
	}
	var payload struct {
		CreatedAt string `json:"created_at"`
		UUID      string `json:"uuid"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.CreatedAt == "" {
		return nil, "", errors.New("page cursor is invalid")
	}
	if _, err := uuid.Parse(payload.UUID); err != nil {
		return nil, "", errors.New("page cursor is invalid")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, payload.CreatedAt)
	if err != nil {
		return nil, "", errors.New("page cursor is invalid")
	}
	createdAt = createdAt.UTC()
	return &createdAt, payload.UUID, nil
}
