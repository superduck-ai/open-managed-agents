package managedagentsevents

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"slices"
	"strings"
)

const ToolPermissionRequestMetadataKey = "managed_agent_tool_permission_request"

type toolPermissionRequestMetadata struct {
	PublicEventID   string `json:"public_event_id"`
	RequestID       string `json:"request_id"`
	ToolUseID       string `json:"provider_tool_use_id"`
	SessionThreadID string `json:"session_thread_id"`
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

func ResolvePendingToolEventID(raw []byte, codeSessionID, primaryID, threadID, eventID string) (string, error) {
	references, err := PendingToolEventReferences(raw, codeSessionID, primaryID, threadID, eventID)
	if err != nil || len(references) == 0 {
		return "", err
	}
	return references[0], nil
}

func PendingToolEventReferences(raw []byte, codeSessionID, primaryID, threadID, eventID string) ([]string, error) {
	request, historyID, found, err := findPendingToolRequest(raw, codeSessionID, primaryID, threadID, eventID)
	if err != nil || !found {
		return nil, err
	}
	return []string{request.PublicEventID, historyID}, nil
}

func PendingToolProviderCallID(raw []byte, codeSessionID, primaryID, threadID, eventID string) (string, error) {
	callID, _, err := PendingToolTarget(raw, codeSessionID, primaryID, threadID, eventID)
	return callID, err
}

func PendingToolTarget(raw []byte, codeSessionID, primaryID, threadID, eventID string) (string, string, error) {
	request, _, found, err := findPendingToolRequest(raw, codeSessionID, primaryID, threadID, eventID)
	if err != nil || !found {
		return "", "", err
	}
	owner := request.SessionThreadID
	if owner == "" {
		owner = primaryID
	}
	return request.ToolUseID, owner, nil
}

func findPendingToolRequest(raw []byte, codeSessionID, primaryID, threadID, eventID string) (toolPermissionRequestMetadata, string, bool, error) {
	requests, err := pendingToolRequests(raw, primaryID, threadID)
	if err != nil {
		return toolPermissionRequestMetadata{}, "", false, err
	}
	for _, request := range requests {
		historyID := ToolUseEventID(codeSessionID, request.ToolUseID, request.SessionThreadID)
		if request.PublicEventID == eventID || historyID == eventID {
			return request, historyID, true, nil
		}
	}
	return toolPermissionRequestMetadata{}, "", false, nil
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
	ids, err := PendingToolEventIDs(raw, primaryID, threadID)
	if err != nil || len(ids) == 0 {
		return raw, err
	}
	var metadata map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &metadata); err != nil {
		return nil, err
	}
	for _, id := range ids {
		delete(metadata, ToolPermissionRequestMetadataKey+":"+id)
	}
	if value, ok := metadata[ToolPermissionRequestMetadataKey]; ok {
		var request toolPermissionRequestMetadata
		if err := jsonv2.Unmarshal(value, &request); err != nil {
			return nil, err
		}
		if slices.Contains(ids, request.PublicEventID) {
			delete(metadata, ToolPermissionRequestMetadataKey)
		}
	}
	return jsonv2.Marshal(metadata)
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
