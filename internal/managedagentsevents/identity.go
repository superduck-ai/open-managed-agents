package managedagentsevents

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

func StableAssistantEventID(codeSessionID, messageID string, contentBlockIndex int, eventType string) string {
	seed := "assistant-preview-v1\x00" + messageID + "\x00" + strconv.Itoa(contentBlockIndex) + "\x00" + eventType
	return StablePublicEventID(codeSessionID, seed)
}

func ToolUseEventID(codeSessionID, toolUseID, threadID string) string {
	seed := codeSessionID + "\x00public\x00tool_use\x00" + toolUseID
	if threadID != "" {
		seed += "\x00thread\x00" + threadID
	}
	sum := sha256.Sum256([]byte(seed))
	return "sevt_" + hex.EncodeToString(sum[:16])
}

func ClaudeTaskThreadID(codeSessionID, key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(codeSessionID) + "\x00claude-task\x00" + key))
	return "sthr_" + hex.EncodeToString(sum[:16])
}

func HarnessMessageID(codeSessionID, startID string) string {
	return StablePublicEventID(codeSessionID, startID+":message")
}

func HarnessThinkingID(codeSessionID, startID, blockID string) string {
	return StablePublicEventID(codeSessionID, startID+":thinking:"+blockID)
}

func HarnessModelRequestID(codeSessionID, turnUUID string, epoch int64) string {
	return StablePublicEventID(codeSessionID, "harness:"+turnUUID+":"+strconv.FormatInt(epoch, 10))
}

func StablePublicEventID(codeSessionID, seed string) string {
	sum := sha256.Sum256([]byte(codeSessionID + "\x00public\x00" + seed))
	return "sevt_" + hex.EncodeToString(sum[:16])
}

func DerivedPrimarySessionEventID(codeSessionID, eventID, eventType string) string {
	sum := sha256.Sum256([]byte(codeSessionID + "\x00" + eventID + "\x00" + eventType + "\x00primary"))
	return "sevt_" + hex.EncodeToString(sum[:16])
}
