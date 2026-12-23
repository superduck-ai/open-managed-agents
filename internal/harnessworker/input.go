package harnessworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	deliveryVersion        = 5
	userInputKind          = "user_input"
	choiceResponseKind     = db.HarnessChoiceResponse
	toolResultKind         = db.HarnessToolResult
	subagentResultKind     = db.HarnessSubagentResult
	budgetResumedKind      = db.HarnessBudgetResumed
	turnRecoveryKind       = db.HarnessTurnRecovery
	natsErrDupInProcess    = jetstream.ErrorCode(10158)
	publishDupRetryAttempt = 4
	publishDupRetryDelay   = 50 * time.Millisecond
)

type deliveryEnvelope struct {
	Version int               `json:"version"`
	Turn    db.HarnessTurnRef `json:"turn"`
	Kind    string            `json:"kind,omitempty"`
	Input   *textInput        `json:"input,omitempty"`
}

type textInput struct {
	GroupID    cloudharness.ThreadID `json:"group_id"`
	Text       string                `json:"text,omitempty"`
	LoadFromDB bool                  `json:"load_from_db,omitempty"`
	Metadata   json.RawMessage       `json:"metadata,omitempty"`
}

type natsInputSender struct {
	queue *Queue
	scope db.HarnessTurnRef
}

func (q *Queue) InputSender(session db.Session) cloudharness.InputSender {
	return natsInputSender{queue: q, scope: db.HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
		ThreadUUID:       session.UUID,
	}}
}

func (s natsInputSender) SendToInputQueue(ctx context.Context, message cloudharness.InputMessage, dedupID string) error {
	_, err := s.SendToInputQueueWithRoute(ctx, message, dedupID, false)
	return err
}

func (s natsInputSender) SendToInputQueueWithRoute(ctx context.Context, message cloudharness.InputMessage, dedupID string, allowDirect bool) (bool, error) {
	ref := s.scope
	ref.UUID = dedupID
	threadUUID := string(message.GroupID)
	if message.Synthetic || !canonicalUUID(threadUUID) {
		return false, errors.New("invalid harness input group or origin")
	}
	ref.ThreadUUID = threadUUID
	envelope := deliveryEnvelope{Version: deliveryVersion, Turn: ref}
	switch content := message.Content.(type) {
	case cloudharness.UserMessage:
		envelope.Kind = userInputKind
		if ref.ThreadUUID != ref.SessionUUID || len(content.Blocks) > 0 {
			envelope.Input = &textInput{GroupID: message.GroupID, LoadFromDB: true, Metadata: message.Metadata}
		} else {
			envelope.Input = &textInput{GroupID: message.GroupID, Text: content.Text, Metadata: message.Metadata}
		}
	case cloudharness.ChoiceResponse:
		envelope.Kind = choiceResponseKind
	case cloudharness.ToolResultReady:
		envelope.Kind = toolResultKind
	case cloudharness.SubagentResultReady:
		envelope.Kind = subagentResultKind
	case cloudharness.BudgetResumed:
		envelope.Kind = budgetResumedKind
	case cloudharness.TurnRecovery:
		envelope.Kind = turnRecoveryKind
	default:
		return false, errors.New("unsupported harness NATS input")
	}
	return s.queue.publishDeliveryWithRoute(ctx, envelope, allowDirect)
}

func (q *Queue) publishDeliveryWithRoute(ctx context.Context, envelope deliveryEnvelope, allowDirect bool) (bool, error) {
	if err := envelope.validate(); err != nil {
		return false, err
	}
	payload, err := marshalJSONPayload(envelope)
	if err != nil {
		return false, err
	}
	if allowDirect && q.tryDirectDispatch(ctx, envelope.Turn.SessionUUID, envelope.directRouteKind(), payload) {
		return true, nil
	}
	stream := TurnsStreamName
	subject := turnSubject(envelope.Turn.SessionUUID, envelope.Turn.ThreadUUID)
	messageID := envelope.Turn.UUID
	if kind := envelope.resumeKind(); kind != "" {
		stream = ResumesStreamName
		if envelope.interactiveResume() {
			subject = continuationSubject(envelope.Turn.SessionUUID, envelope.Turn.ThreadUUID)
		} else {
			subject = resumeSubject(envelope.Turn.SessionUUID, envelope.Turn.ThreadUUID)
		}
		messageID = kind + ":" + messageID
	}
	return false, q.publishWithDedup(ctx, stream, subject, payload, messageID)
}

func (q *Queue) publishWithDedup(ctx context.Context, stream, subject string, payload []byte, messageID string) error {
	if q == nil || q.js == nil {
		return errors.New("harness JetStream publisher unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var err error
	for attempt := range publishDupRetryAttempt {
		_, err = q.js.Publish(ctx, subject, payload, jetstream.WithMsgID(messageID), jetstream.WithExpectStream(stream))
		if !isDuplicateInProcessError(err) || attempt == publishDupRetryAttempt-1 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(publishDupRetryDelay):
		}
	}
	return err
}

func isDuplicateInProcessError(err error) bool {
	apiErr, ok := errors.AsType[*jetstream.APIError](err)
	return ok && apiErr.ErrorCode == natsErrDupInProcess
}

func marshalJSONPayload(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func decodeDelivery(data []byte) (deliveryEnvelope, error) {
	var envelope deliveryEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return deliveryEnvelope{}, errors.New("invalid harness delivery")
	}
	return envelope, envelope.validate()
}

func (e deliveryEnvelope) validate() error {
	ref := e.Turn
	for _, id := range []string{ref.UUID, ref.OrganizationUUID, ref.WorkspaceUUID, ref.SessionUUID, ref.ThreadUUID} {
		if !canonicalUUID(id) {
			return errors.New("invalid harness delivery scope")
		}
	}
	if e.Version != deliveryVersion {
		return fmt.Errorf("unsupported harness input version %d", e.Version)
	}
	if e.resumeKind() != "" && e.Input == nil {
		return nil
	}
	if e.Kind == userInputKind && e.validText() {
		return nil
	}
	return errors.New("invalid harness turn delivery")
}

func (e deliveryEnvelope) validText() bool {
	return e.Input != nil && e.Input.GroupID == cloudharness.ThreadID(e.Turn.ThreadUUID) &&
		(e.Input.LoadFromDB || (len(e.Input.Text) > 0 && len(e.Input.Text) <= sessioncontract.HarnessInputMaxBytes))
}

func canonicalUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func (e deliveryEnvelope) claim(queued bool) db.HarnessTurnDelivery {
	kind := e.Kind
	if kind == userInputKind {
		kind = ""
	}
	return db.HarnessTurnDelivery{InputUUID: e.Turn.UUID, Kind: kind, FromTurnsQueue: queued && e.Kind == userInputKind}
}

func (e deliveryEnvelope) interactiveResume() bool {
	switch e.Kind {
	case choiceResponseKind, toolResultKind, subagentResultKind, budgetResumedKind:
		return true
	default:
		return false
	}
}

func (e deliveryEnvelope) directRouteKind() string {
	if e.interactiveResume() {
		return directRouteContinuation
	}
	if e.resumeKind() != "" {
		return directRouteResume
	}
	return directRouteTurn
}

func (e deliveryEnvelope) resumeKind() string {
	switch e.Kind {
	case choiceResponseKind, toolResultKind, subagentResultKind, budgetResumedKind, turnRecoveryKind:
		return e.Kind
	default:
		return ""
	}
}

func (e deliveryEnvelope) stepInput(dedupID string) (cloudharness.StepInput, error) {
	if e.Input == nil {
		return cloudharness.StepInput{}, errors.New("missing harness turn input")
	}
	return cloudharness.StepInput{
		Message: cloudharness.InputMessage{
			GroupID:  e.Input.GroupID,
			Content:  cloudharness.NewUserMessage(e.Input.Text, nil),
			Metadata: e.Input.Metadata,
		},
		DedupID: dedupID,
	}, nil
}

func (e deliveryEnvelope) turnInput(ref db.HarnessTurnRef) *textInput {
	if e.Kind == turnRecoveryKind && e.Input == nil {
		return &textInput{GroupID: cloudharness.ThreadID(ref.EffectiveThreadUUID()), LoadFromDB: true}
	}
	return e.Input
}
