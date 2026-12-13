package cloudharness

const (
	ToolAbortedBeforeDispatchCode = "ABORTED_BEFORE_DISPATCH"
	ToolNotStartedCode            = "TOOL_NOT_STARTED"
	ToolOutcomeUnknownCode        = "TOOL_OUTCOME_UNKNOWN"

	ToolAbortedBeforeDispatchText = "ABORTED_BEFORE_DISPATCH: Tool call aborted before dispatch."
	ToolNotStartedText            = "TOOL_NOT_STARTED: The tool call was interrupted before execution started. Retry it if it is still needed."
	ToolOutcomeUnknownText        = "TOOL_OUTCOME_UNKNOWN: The tool call was interrupted after dispatch and its outcome is unknown. Decide whether to retry from the tool semantics: retry only if the operation is read-only or idempotent; if it may have side effects, first verify external state or ask the user. Do not retry blindly."
)
