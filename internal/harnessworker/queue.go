package harnessworker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	TurnsStreamName                = "OMA_HARNESS_TURNS"
	TurnsConsumerName              = "oma_harness_turns"
	ResumesStreamName              = "OMA_HARNESS_RESUMES"
	ResumesConsumerName            = "oma_harness_resumes"
	ToolExecuteStreamName          = "OMA_HARNESS_TOOL_EXECUTE"
	ToolExecuteSandboxConsumerName = "oma_harness_tool_execute_sandbox"
	ToolExecuteMCPConsumerName     = "oma_harness_tool_execute_mcp"
	ToolEventsStreamName           = "OMA_HARNESS_TOOL_EVENTS"
	ToolEventsConsumerName         = "oma_harness_tool_events"
	turnsSubjectPrefix             = "oma.harness.turns.v1."
	resumesSubjectPrefix           = "oma.harness.resumes.v1."
	toolExecuteSubjectPrefix       = "oma.harness.tool.execute.v1."
	toolEventsSubjectPrefix        = "oma.harness.tool_events.v1."
	toolBatchReadySubjectPrefix    = "oma.harness.batch.v1."
	turnsWildcardSubject           = turnsSubjectPrefix + ">"
	resumesWildcardSubject         = resumesSubjectPrefix + ">"
	toolExecuteWildcardSubject     = toolExecuteSubjectPrefix + ">"
	toolExecuteSandboxFilter       = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolSandbox + ".>"
	toolExecuteMCPFilter           = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolMCP + ".>"
	toolEventsTerminalFilter       = toolEventsSubjectPrefix + "*.*.*.terminal"
	maxDeliveryMessageSize         = 1 << 20
	maxToolEventMessageSize        = 64 << 10
)

type Queue struct {
	conn               *nats.Conn
	js                 jetstream.JetStream
	turns              jetstream.Consumer
	resumes            jetstream.Consumer
	toolExecuteSandbox jetstream.Consumer
	toolExecuteMCP     jetstream.Consumer
	toolEvents         jetstream.Consumer
}

type channelSpec struct {
	stream        string
	subject       string
	filterSubject string
	consumer      string
	maxMsgSize    int32
	ackWait       time.Duration
}

var (
	turnsChannelSpec              = channelSpec{stream: TurnsStreamName, subject: turnsWildcardSubject, filterSubject: turnsWildcardSubject, consumer: TurnsConsumerName, maxMsgSize: maxDeliveryMessageSize}
	resumesChannelSpec            = channelSpec{stream: ResumesStreamName, subject: resumesWildcardSubject, filterSubject: resumesWildcardSubject, consumer: ResumesConsumerName, maxMsgSize: maxDeliveryMessageSize}
	toolExecuteSandboxChannelSpec = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteSandboxFilter, consumer: ToolExecuteSandboxConsumerName, maxMsgSize: maxDeliveryMessageSize}
	toolExecuteMCPChannelSpec     = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteMCPFilter, consumer: ToolExecuteMCPConsumerName, maxMsgSize: maxDeliveryMessageSize, ackWait: 10 * time.Second}
	toolEventsChannelSpec         = channelSpec{stream: ToolEventsStreamName, subject: toolEventsTerminalFilter, filterSubject: toolEventsTerminalFilter, consumer: ToolEventsConsumerName, maxMsgSize: maxToolEventMessageSize}
)

func turnSubject(sessionUUID, threadUUID string) string {
	return turnsSubjectPrefix + sessionUUID + "." + threadUUID
}

func resumeSubject(sessionUUID, threadUUID string) string {
	return resumesSubjectPrefix + sessionUUID + "." + threadUUID
}

func toolExecuteSubject(pool, sessionUUID, threadUUID string) string {
	return toolExecuteSubjectPrefix + pool + "." + sessionUUID + "." + threadUUID
}

func toolEventSubject(sessionUUID, threadUUID, callUUID, kind string) string {
	return toolEventsSubjectPrefix + sessionUUID + "." + threadUUID + "." + callUUID + "." + kind
}

func ToolBatchReadySubject(sessionUUID, threadUUID, messageID string) string {
	return toolBatchReadySubjectPrefix + sessionUUID + "." + threadUUID + "." + messageID + ".done"
}

func (q *Queue) PublishToolBatchReady(sessionUUID, threadUUID, messageID string) error {
	if q == nil || q.conn == nil || !canonicalUUID(sessionUUID) || !canonicalUUID(threadUUID) || messageID == "" {
		return nil
	}
	return q.conn.Publish(ToolBatchReadySubject(sessionUUID, threadUUID, messageID), nil)
}

func (q *Queue) PublishToolDelta(sessionUUID, threadUUID, callUUID string, payload []byte) error {
	if q == nil || q.conn == nil || !canonicalUUID(sessionUUID) || !canonicalUUID(threadUUID) || !canonicalUUID(callUUID) {
		return nil
	}
	return q.conn.Publish(toolEventSubject(sessionUUID, threadUUID, callUUID, "delta"), payload)
}

func Provision(ctx context.Context, connection *nats.Conn, replicas int) (*Queue, error) {
	js, err := jetstream.New(connection)
	if err != nil {
		return nil, err
	}
	turns, err := provisionChannel(ctx, js, turnsChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	resumes, err := provisionChannel(ctx, js, resumesChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	toolExecuteSandbox, err := provisionChannel(ctx, js, toolExecuteSandboxChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	toolExecuteMCP, err := provisionChannel(ctx, js, toolExecuteMCPChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	toolEvents, err := provisionChannel(ctx, js, toolEventsChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	return &Queue{
		conn:               connection,
		js:                 js,
		turns:              turns,
		resumes:            resumes,
		toolExecuteSandbox: toolExecuteSandbox,
		toolExecuteMCP:     toolExecuteMCP,
		toolEvents:         toolEvents,
	}, nil
}

func provisionChannel(ctx context.Context, js jetstream.JetStream, spec channelSpec, replicas int) (jetstream.Consumer, error) {
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: spec.stream, Subjects: []string{spec.subject}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Replicas: replicas,
		MaxBytes: 64 << 20, MaxMsgSize: spec.maxMsgSize, Duplicates: time.Hour,
	})
	if err != nil {
		return nil, err
	}
	ackWait := spec.ackWait
	if ackWait <= 0 {
		ackWait = 45 * time.Second
	}
	return js.CreateOrUpdateConsumer(ctx, spec.stream, jetstream.ConsumerConfig{
		Durable: spec.consumer, FilterSubject: spec.filterSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: ackWait, MaxRequestBatch: 1, MaxDeliver: -1,
	})
}

func Bind(ctx context.Context, connection *nats.Conn) (*Queue, error) {
	js, err := jetstream.New(connection)
	if err != nil {
		return nil, err
	}
	turns, err := js.Consumer(ctx, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		return nil, err
	}
	resumes, err := js.Consumer(ctx, ResumesStreamName, ResumesConsumerName)
	if err != nil {
		return nil, err
	}
	toolExecuteMCP, err := js.Consumer(ctx, ToolExecuteStreamName, ToolExecuteMCPConsumerName)
	if err != nil {
		return nil, err
	}
	return &Queue{conn: connection, js: js, turns: turns, resumes: resumes, toolExecuteMCP: toolExecuteMCP}, nil
}

func (q *Queue) PurgeSession(ctx context.Context, sessionUUID string) error {
	if q == nil || sessionUUID == "" {
		return nil
	}
	return q.purgeTargets(ctx,
		purgeTarget{TurnsStreamName, turnsSubjectPrefix + sessionUUID + ".>"},
		purgeTarget{ResumesStreamName, resumesSubjectPrefix + sessionUUID + ".>"},
		purgeTarget{ToolExecuteStreamName, toolExecuteSubjectPrefix + "*." + sessionUUID + ".>"},
		purgeTarget{ToolEventsStreamName, toolEventsSubjectPrefix + sessionUUID + ".>"},
	)
}

func (q *Queue) PurgeThread(ctx context.Context, sessionUUID, threadUUID string) error {
	if q == nil || sessionUUID == "" || threadUUID == "" {
		return nil
	}
	return q.purgeTargets(ctx,
		purgeTarget{TurnsStreamName, turnSubject(sessionUUID, threadUUID)},
		purgeTarget{ResumesStreamName, resumeSubject(sessionUUID, threadUUID)},
		purgeTarget{ToolExecuteStreamName, toolExecuteSubjectPrefix + "*." + sessionUUID + "." + threadUUID},
		purgeTarget{ToolEventsStreamName, toolEventsSubjectPrefix + sessionUUID + "." + threadUUID + ".>"},
	)
}

type purgeTarget struct {
	stream  string
	subject string
}

func (q *Queue) purgeTargets(ctx context.Context, targets ...purgeTarget) error {
	var purgeErr error
	for _, target := range targets {
		stream, err := q.js.Stream(ctx, target.stream)
		if err != nil {
			purgeErr = errors.Join(purgeErr, err)
			continue
		}
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(target.subject)); err != nil {
			purgeErr = errors.Join(purgeErr, err)
		}
	}
	return purgeErr
}

func fetchConsumer(ctx context.Context, consumer jetstream.Consumer, wait time.Duration) (jetstream.Msg, error) {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	batch, err := consumer.Fetch(1, jetstream.FetchContext(waitCtx))
	if err != nil {
		return nil, err
	}
	if message, ok := <-batch.Messages(); ok {
		return message, nil
	}
	if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, nil
	}
	return nil, batch.Error()
}

func fetchConsumerNoWait(consumer jetstream.Consumer) (jetstream.Msg, error) {
	batch, err := consumer.FetchNoWait(1)
	if err != nil {
		return nil, err
	}
	if message, ok := <-batch.Messages(); ok {
		return message, nil
	}
	return nil, batch.Error()
}

func (q *Queue) fetchOne(ctx context.Context, wait time.Duration) (jetstream.Msg, error) {
	for _, consumer := range []jetstream.Consumer{q.resumes, q.turns} {
		message, err := fetchConsumerNoWait(consumer)
		if err != nil || message != nil {
			return message, err
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	type fetchResult struct {
		message jetstream.Msg
		err     error
	}
	results := make(chan fetchResult, 2)
	var wg sync.WaitGroup
	for _, consumer := range []jetstream.Consumer{q.resumes, q.turns} {
		wg.Go(func() {
			message, err := fetchConsumer(waitCtx, consumer, wait)
			results <- fetchResult{message: message, err: err}
		})
	}
	var winner jetstream.Msg
	var firstErr error
	for range 2 {
		res := <-results
		if res.message != nil {
			if winner == nil {
				winner = res.message
				cancel()
			} else {
				_ = res.message.Nak()
			}
		} else if res.err != nil && firstErr == nil && !errors.Is(res.err, context.Canceled) {
			firstErr = res.err
		}
	}
	wg.Wait()
	if winner != nil {
		return winner, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ctx.Err()
	}
	return nil, firstErr
}
