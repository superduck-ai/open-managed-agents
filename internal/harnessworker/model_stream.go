package harnessworker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/fantasyadapter"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type modelFactsTransport struct {
	base http.RoundTripper
	body *modelFactsBody
	open func() error
	key  string
}

type modelFactsBody struct {
	ctx context.Context
	io.ReadCloser
	tail bytes.Buffer
}

func (b *modelFactsBody) Read(data []byte) (int, error) {
	n, err := b.ReadCloser.Read(data)
	const tailLimit = 16 << 10
	b.tail.Write(data[max(0, n-tailLimit):n])
	if discard := b.tail.Len() - tailLimit; discard > 0 {
		b.tail.Next(discard)
	}
	return n, err
}

func (b *modelFactsBody) Close() error {
	if b.ctx != nil && b.ctx.Err() == nil {
		var scratch [4096]byte
		remaining := 64 << 10
		for remaining > 0 {
			n, err := b.Read(scratch[:min(len(scratch), remaining)])
			remaining -= n
			if err != nil {
				break
			}
		}
	}
	return b.ReadCloser.Close()
}

func (t *modelFactsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set(sessioncontract.HarnessModelStreamHeader, t.key)
	response, err := t.base.RoundTrip(request)
	if err == nil {
		t.body = &modelFactsBody{ctx: request.Context(), ReadCloser: response.Body}
		response.Body = t.body
		if response.StatusCode < http.StatusBadRequest || response.Header.Get("Request-Id") != "" {
			if err := t.open(); err != nil {
				_ = response.Body.Close()
				return nil, err
			}
		}
	}
	return response, err
}

func (t *modelFactsTransport) facts() (codesessions.HarnessModelFacts, error) {
	if t.body == nil {
		return codesessions.HarnessModelFacts{}, errors.New("model gateway did not respond")
	}
	data := t.body.tail.Bytes()
	marker := []byte("\n" + sessioncontract.HarnessModelFactsComment + t.key + " ")
	start := bytes.LastIndex(data, marker)
	if start < 0 {
		return codesessions.HarnessModelFacts{}, errors.New("model gateway did not return completion facts")
	}
	encoded, suffix, found := bytes.Cut(data[start+len(marker):], []byte("\n\n"))
	if !found || len(suffix) != 0 {
		return codesessions.HarnessModelFacts{}, errors.New("model gateway returned incomplete completion facts")
	}
	raw, err := base64.RawURLEncoding.DecodeString(string(encoded))
	if err != nil {
		return codesessions.HarnessModelFacts{}, err
	}
	var facts codesessions.HarnessModelFacts
	if err := json.Unmarshal(raw, &facts); err != nil {
		return codesessions.HarnessModelFacts{}, err
	}
	if facts.EndedAt.IsZero() {
		return codesessions.HarnessModelFacts{}, errors.New("model gateway did not return an end time")
	}
	return facts, nil
}

type workerModelBlock struct {
	index    int
	thinking bool
	text     strings.Builder
}

type workerBlockKey struct {
	id       string
	thinking bool
}

type workerModelStream struct {
	encoder *json.Encoder
	blocks  map[int]*workerModelBlock
	keys    map[workerBlockKey]*workerModelBlock
}

func (s *workerModelStream) observe(kind, id, delta string) error {
	rawIndex, err := strconv.Atoi(id)
	if err != nil || rawIndex < 0 || rawIndex >= 4096 {
		return errors.New("model stream has an invalid block index")
	}
	thinking := kind != codesessions.HarnessTextDelta
	if s.keys == nil {
		s.keys = make(map[workerBlockKey]*workerModelBlock)
	}
	key := workerBlockKey{id: id, thinking: thinking}
	block := s.keys[key]
	if block == nil {
		index := rawIndex
		for s.blocks[index] != nil {
			index++
			if index >= 4096 {
				return errors.New("model stream has an invalid block index")
			}
		}
		block = &workerModelBlock{index: index, thinking: thinking}
		s.blocks[index] = block
		s.keys[key] = block
	}
	frame := codesessions.HarnessModelFrame{Type: kind, Index: block.index}
	if kind == codesessions.HarnessTextDelta {
		block.text.WriteString(delta)
		frame.Text = delta
	}
	return s.encoder.Encode(frame)
}

func (s *workerModelStream) finish(final codesessions.HarnessModelFinal) error {
	if final.Facts.ErrorType == "" && final.Next != codesessions.HarnessModelCompacted {
		for _, block := range s.blocks {
			final.Blocks = append(final.Blocks, codesessions.HarnessModelBlock{Index: block.index, Thinking: block.thinking, Text: block.text.String()})
		}
		slices.SortFunc(final.Blocks, func(a, b codesessions.HarnessModelBlock) int { return a.Index - b.Index })
	}
	return s.encoder.Encode(codesessions.HarnessModelFrame{Type: codesessions.HarnessModelFinish, Result: &final})
}

func (s *workerModelStream) commit(facts codesessions.HarnessModelFacts, transition cloudharness.Transition, injected []codesessions.HarnessInjectedMessage, compact bool, preCompactionTokens int64) error {
	final := codesessions.HarnessModelFinal{
		Facts:               facts,
		InjectedMessages:    injected,
		Compact:             compact,
		PreCompactionTokens: preCompactionTokens,
	}
	if len(transition.Messages) > 0 {
		if assistant, ok := transition.Messages[0].(cloudharness.AssistantMessage); ok {
			final.Reasoning = assistant.Reasoning
		}
	}
	switch work := transition.Pending.(type) {
	case nil:
		final.Next = codesessions.HarnessModelDone
	case cloudharness.ToolWork:
		final.Calls, final.Next = work.Calls, codesessions.HarnessModelTool
	case cloudharness.UserChoiceWork:
		final.Calls, final.Next = work.Calls, codesessions.HarnessModelUserChoice
	default:
		return fmt.Errorf("unsupported model transition to %T", transition.Pending)
	}
	return s.finish(final)
}

type workerEventStream struct {
	client       *http.Client
	capture      *modelFactsTransport
	stream       workerModelStream
	writer       *io.PipeWriter
	done         chan error
	cancelEvents context.CancelFunc
	stopAfter    func() bool
	isOpened     bool
}

func (e *workerEventStream) opened() bool {
	return e.isOpened
}

func (w *Worker) startModelEventStream(ctx context.Context, claim db.HarnessTurnClaim, token string) *workerEventStream {
	client := llmproviders.NewHTTPClient(0)
	digest := sha256.Sum256([]byte(token))
	capture := &modelFactsTransport{base: client.Transport, key: "1:" + hex.EncodeToString(digest[:])}
	client.Transport = capture

	reader, writer := io.Pipe()
	eventsCtx, cancelEvents := context.WithCancel(context.WithoutCancel(ctx))
	stopAfter := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(settleTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancelEvents()
		case <-eventsCtx.Done():
		}
	})
	done := make(chan error, 1)
	stream := workerModelStream{
		encoder: json.NewEncoder(writer),
		blocks:  make(map[int]*workerModelBlock),
		keys:    make(map[workerBlockKey]*workerModelBlock),
	}
	eventStream := &workerEventStream{
		client:       client,
		capture:      capture,
		stream:       stream,
		writer:       writer,
		done:         done,
		cancelEvents: cancelEvents,
		stopAfter:    stopAfter,
	}
	capture.open = func() error {
		if eventStream.isOpened {
			return nil
		}
		eventStream.isOpened = true
		go func() {
			err := w.sendModelStream(eventsCtx, claim, token, reader)
			_ = reader.CloseWithError(err)
			done <- err
		}()
		return eventStream.stream.encoder.Encode(codesessions.HarnessModelFrame{Type: codesessions.HarnessModelOpen})
	}
	return eventStream
}

func (e *workerEventStream) close() {
	_ = e.writer.Close()
	e.stopAfter()
	e.cancelEvents()
}

func (e *workerEventStream) abort() error {
	_ = e.writer.Close()
	if !e.isOpened {
		return nil
	}
	return <-e.done
}

func (e *workerEventStream) finishAndWait(final codesessions.HarnessModelFinal) error {
	finishErr := e.stream.finish(final)
	_ = e.writer.Close()
	return errors.Join(finishErr, <-e.done)
}

func (w *Worker) runModelStream(ctx context.Context, claim db.HarnessTurnClaim, token string, config modelConfig, tools []fantasy.Tool, history []cloudharness.Message, inputs []cloudharness.StepInput, injected []codesessions.HarnessInjectedMessage) error {
	events := w.startModelEventStream(ctx, claim, token)
	defer events.close()

	model, reminder, err := w.model(ctx, claim.Lease.Ref.UUID, token, config, tools, events.client)
	if err != nil {
		return errors.Join(err, events.abort())
	}
	model = model.WithStreamCallbacks(fantasyadapter.StreamCallbacks{
		OnTextDelta: func(id, text string) error {
			return events.stream.observe(codesessions.HarnessTextDelta, id, text)
		},
		OnReasoningStart: func(id string, _ fantasy.ReasoningContent) error {
			return events.stream.observe(codesessions.HarnessThinkingStart, id, "")
		},
		OnReasoningEnd: func(id string, _ fantasy.ReasoningContent) error {
			return events.stream.observe(codesessions.HarnessThinkingEnd, id, "")
		},
	})
	var facts codesessions.HarnessModelFacts
	var compact bool
	var preCompactionTokens int64
	attempted, finalized := false, false
	estimatedInput := cloudharness.EstimatePromptTokens(config.prompt, history, reminder)
	task := cloudharness.ClaimedTask{
		ModelPolicy: codesessions.HarnessModelWork(claim.Subagent != nil),
		CompleteModel: func(ctx context.Context) (cloudharness.ModelCompleted, error) {
			attempted = true
			result, modelErr := model.Complete(ctx, history)
			var factsErr error
			facts, factsErr = events.capture.facts()
			if factsErr != nil {
				facts = codesessions.HarnessModelFacts{EndedAt: time.Now().UTC().Truncate(time.Microsecond), ErrorType: "incomplete_response"}
			}
			var openErr error
			if events.opened() {
				openErr = events.capture.open()
			}
			if err := errors.Join(modelErr, openErr, factsErr); err != nil {
				return cloudharness.ModelCompleted{}, err
			}
			if facts.ErrorType != "" {
				return cloudharness.ModelCompleted{}, fmt.Errorf("model gateway reported %s", facts.ErrorType)
			}
			usedTokens := stepUsedTokens(facts.Usage, result.Usage, estimatedInput, cloudharness.EstimateAssistantTokens(result.Message))
			if cloudharness.ShouldAutoCompact(config.contextWindow, usedTokens) {
				compact = true
				preCompactionTokens = usedTokens
			}
			return result, nil
		},
		CommitModel: func(_ context.Context, transition cloudharness.Transition) error {
			finalized = true
			finishErr := events.stream.commit(facts, transition, injected, compact, preCompactionTokens)
			_ = events.writer.Close()
			return errors.Join(finishErr, <-events.done)
		},
	}
	if len(inputs) > 0 {
		if _, resumed := inputs[0].Message.Content.(cloudharness.ToolResult); resumed {
			calls := make([]cloudharness.ToolCall, 0, len(inputs))
			for _, input := range inputs {
				if result, ok := input.Message.Content.(cloudharness.ToolResult); ok {
					calls = append(calls, cloudharness.ToolCall{ID: result.CallID})
				}
			}
			task.Work = cloudharness.ToolWork{Calls: calls}
		}
	}
	stepErr := stepClaimedTask(ctx, task, inputs...)
	var finishErr error
	if !finalized {
		if attempted && events.opened() && ctx.Err() == nil {
			if facts.ErrorType == "" {
				facts.ErrorType = "invalid_response"
			}
			finishErr = events.finishAndWait(codesessions.HarnessModelFinal{Facts: facts})
		} else {
			if ctx.Err() != nil {
				events.cancelEvents()
			}
			finishErr = events.abort()
		}
	}
	if err := errors.Join(stepErr, finishErr); err != nil {
		return fmt.Errorf("harness model stream: %w", err)
	}
	return nil
}

func (w *Worker) sendModelStream(ctx context.Context, claim db.HarnessTurnClaim, token string, body io.Reader) error {
	endpoint, err := url.JoinPath(w.apiURL, "v1", "code", "sessions", claim.CodeSession.ExternalID, "worker", "events")
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/x-ndjson")
	request.Header.Set(sessioncontract.HarnessModelStreamHeader, "1")
	request.Header.Set(sessioncontract.HarnessTurnHeader, claim.Lease.Ref.UUID)
	response, err := llmproviders.NewHTTPClient(0).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("harness worker event ingestion returned HTTP %d", response.StatusCode)
	}
	return nil
}
