package cloudharness

import "errors"

var ErrUnexpectedInput = errors.New("input does not match the pending work")

type StepInput struct {
	Message InputMessage
	DedupID string
}

type Work interface {
	pendingWork()
}

type ModelWork struct {
	AutoExecuteTools bool
	UserChoiceTool   string
}

type ApprovalWork struct {
	Calls       []ToolCall
	ApprovalIDs []ToolCallID
	Approved    []ToolCall
	Results     []ToolResult
}

type UserChoiceWork struct {
	Calls       []ToolCall
	ApprovalIDs []ToolCallID
}

type ToolWork struct {
	Calls      []ToolCall
	Executed   []ToolResult
	Received   []ToolResult
	Dispatched bool
}

func (ModelWork) pendingWork()      {}
func (ApprovalWork) pendingWork()   {}
func (UserChoiceWork) pendingWork() {}
func (ToolWork) pendingWork()       {}

type Transition struct {
	Pending  Work
	Messages []Message
}
