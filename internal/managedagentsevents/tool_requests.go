package managedagentsevents

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
	"time"
)

const ToolPermissionRequestMetadataKey = "managed_agent_tool_permission_request"

type toolPermissionRequestMetadata struct {
	RequestedAt     time.Time `json:"requested_at,omitzero"`
	PublicEventID   string    `json:"public_event_id"`
	EventType       string    `json:"event_type"`
	RequestID       string    `json:"request_id"`
	ToolUseID       string    `json:"provider_tool_use_id"`
	SessionThreadID string    `json:"session_thread_id"`
}

// PendingToolEventIDs is shared by locked input acceptance and public status.
// An empty threadID selects all threads; requests without a thread belong to primary.
func PendingToolEventIDs(raw []byte, primaryID, threadID string) ([]string, error) {
	requests, err := pendingToolRequests(raw, primaryID, threadID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(requests))
	for _, request := range requests {
		ids = append(ids, request.PublicEventID)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

type PendingToolMatch struct {
	PublicEventID  string
	HistoryEventID string
	EventType      string
	OwnerThreadID  string
}

func ResolvePendingToolEventID(raw []byte, codeSessionID, primaryID, threadID, eventID string) (string, error) {
	match, found, err := MatchPendingToolEvent(raw, codeSessionID, primaryID, threadID, eventID)
	if err != nil || !found {
		return "", err
	}
	return match.PublicEventID, nil
}

func MatchPendingToolEvent(raw []byte, codeSessionID, primaryID, threadID, eventID string) (PendingToolMatch, bool, error) {
	requests, err := pendingToolRequests(raw, primaryID, threadID)
	if err != nil {
		return PendingToolMatch{}, false, err
	}
	for _, request := range requests {
		historyID := ToolUseEventID(codeSessionID, request.ToolUseID, request.SessionThreadID)
		if request.PublicEventID == eventID || historyID == eventID {
			owner := request.SessionThreadID
			if owner == "" {
				owner = primaryID
			}
			return PendingToolMatch{
				PublicEventID:  request.PublicEventID,
				HistoryEventID: historyID,
				EventType:      request.EventType,
				OwnerThreadID:  owner,
			}, true, nil
		}
	}
	return PendingToolMatch{}, false, nil
}

func pendingToolRequests(raw []byte, primaryID, threadID string) ([]toolPermissionRequestMetadata, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var metadata map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	requests := make([]toolPermissionRequestMetadata, 0)
	for key, value := range metadata {
		suffix, prefixed := strings.CutPrefix(key, ToolPermissionRequestMetadataKey+":")
		if key != ToolPermissionRequestMetadataKey && (!prefixed || suffix == "") {
			continue
		}
		var request toolPermissionRequestMetadata
		if err := jsonv2.Unmarshal(value, &request); err != nil {
			return nil, err
		}
		if request.PublicEventID == "" || request.RequestID == "" || request.ToolUseID == "" ||
			(prefixed && suffix != request.PublicEventID) {
			continue
		}
		if key == ToolPermissionRequestMetadataKey {
			if _, keyed := metadata[ToolPermissionRequestMetadataKey+":"+request.PublicEventID]; keyed {
				continue
			}
		}
		ownerThreadID := request.SessionThreadID
		if ownerThreadID == "" {
			ownerThreadID = primaryID
		}
		if threadID == "" || ownerThreadID == threadID {
			requests = append(requests, request)
		}
	}
	return requests, nil
}

func ClearPendingToolRequests(raw []byte, primaryID, threadID string) ([]byte, error) {
	updated, _, err := ClearPendingToolRequestsBefore(raw, primaryID, threadID, time.Time{})
	return updated, err
}

func ClearPendingToolRequestsBefore(raw []byte, primaryID, threadID string, cutoff time.Time) ([]byte, []string, error) {
	requests, err := pendingToolRequests(raw, primaryID, threadID)
	if err != nil || len(requests) == 0 {
		return raw, nil, err
	}
	ids := make([]string, 0, len(requests))
	removedRequestIDs := make([]string, 0, len(requests))
	for _, request := range requests {
		if !cutoff.IsZero() && !request.RequestedAt.IsZero() && request.RequestedAt.After(cutoff) {
			continue
		}
		ids = append(ids, request.PublicEventID)
		removedRequestIDs = append(removedRequestIDs, request.RequestID)
	}
	if len(ids) == 0 {
		return raw, nil, nil
	}
	var metadata map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &metadata); err != nil {
		return nil, nil, err
	}
	for _, id := range ids {
		delete(metadata, ToolPermissionRequestMetadataKey+":"+id)
	}
	if value, ok := metadata[ToolPermissionRequestMetadataKey]; ok {
		var request toolPermissionRequestMetadata
		if err := jsonv2.Unmarshal(value, &request); err != nil {
			return nil, nil, err
		}
		if slices.Contains(ids, request.PublicEventID) {
			delete(metadata, ToolPermissionRequestMetadataKey)
		}
	}
	updated, err := jsonv2.Marshal(metadata)
	return updated, removedRequestIDs, err
}

func SettlePendingToolRequest(raw []byte, codeSessionID, primaryID, threadID, eventID string) ([]byte, error) {
	resolved, err := ResolvePendingToolEventID(raw, codeSessionID, primaryID, threadID, eventID)
	if err != nil || resolved == "" {
		return raw, err
	}
	var metadata map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	delete(metadata, ToolPermissionRequestMetadataKey+":"+resolved)
	if value, ok := metadata[ToolPermissionRequestMetadataKey]; ok {
		var request toolPermissionRequestMetadata
		if err := jsonv2.Unmarshal(value, &request); err != nil {
			return nil, err
		}
		if request.PublicEventID == resolved {
			delete(metadata, ToolPermissionRequestMetadataKey)
		}
	}
	return jsonv2.Marshal(metadata)
}
