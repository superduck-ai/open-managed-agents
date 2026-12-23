package cloudharness

type ToolBatchSlot struct {
	ToolUUID  string
	MessageID string
	CallID    ToolCallID
	CallIndex int
}

func ValidToolBatch(slots []ToolBatchSlot, anchor string) bool {
	if len(slots) == 0 || (slots[0].MessageID == "" && len(slots) > 1) {
		return false
	}
	tools := make(map[string]bool, len(slots))
	calls := make(map[ToolCallID]bool, len(slots))
	for i, slot := range slots {
		if slot.CallIndex != i || slot.MessageID != slots[0].MessageID || slot.ToolUUID == "" || slot.CallID == "" || tools[slot.ToolUUID] || calls[slot.CallID] {
			return false
		}
		tools[slot.ToolUUID], calls[slot.CallID] = true, true
	}
	return tools[anchor]
}

type SettledToolResult struct {
	ID     string
	Result ToolResult
}

func ToolResultID(toolUUID string) string { return toolUUID + ":result" }
