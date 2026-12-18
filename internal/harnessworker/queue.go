package harnessworker

import (
	"context"
	"errors"
	"strings"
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
	ContinuationsConsumerName      = "oma_harness_continuations"
	ToolExecuteStreamName          = "OMA_HARNESS_TOOL_EXECUTE"
	ToolExecuteSandboxConsumerName = "oma_harness_tool_execute_sandbox"
	ToolExecuteMCPConsumerName     = "oma_harness_tool_execute_mcp"
	ToolEventsStreamName           = "OMA_HARNESS_TOOL_EVENTS"
	ToolEventsConsumerName         = "oma_harness_tool_events"
	SandboxProvisionStreamName     = "OMA_HARNESS_SANDBOX_PROVISION"
	SandboxProvisionConsumerName   = "oma_harness_sandbox_provision"
	turnsSubjectPrefix             = "oma.harness.turns.v1."
	resumesSubjectPrefix           = "oma.harness.resumes.v1."
	toolExecuteSubjectPrefix       = "oma.harness.tool.execute.v1."
	toolEventsSubjectPrefix        = "oma.harness.tool_events.v1."
	sandboxProvisionSubjectPrefix  = "oma.harness.sandbox_provision.v1."
	toolBatchReadySubjectPrefix    = "oma.harness.batch.v1."
	turnsWildcardSubject           = turnsSubjectPrefix + ">"
	turnsConsumerFilter            = turnsSubjectPrefix + "*.*"
	resumesWildcardSubject         = resumesSubjectPrefix + ">"
	resumesConsumerFilter          = resumesSubjectPrefix + "*.*"
	continuationsSubjectSuffix     = ".interactive"
	continuationsConsumerFilter    = resumesConsumerFilter + continuationsSubjectSuffix
	toolExecuteWildcardSubject     = toolExecuteSubjectPrefix + ">"
	toolExecuteSandboxFilter       = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolSandbox + ".>"
	toolExecuteMCPFilter           = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolMCP + ".>"
	toolEventsTerminalFilter       = toolEventsSubjectPrefix + "*.*.*.terminal"
	sandboxProvisionWildcard       = sandboxProvisionSubjectPrefix + ">"
	maxDeliveryMessageSize         = 1 << 20
	maxToolEventMessageSize        = 64 << 10
	defaultWorkQueueAckWait        = 15 * time.Second
	globalConsumerMaxWaiting       = 2048
	globalConsumerMaxAckPending    = -1
	fetchOnePollStep               = 25 * time.Millisecond
)

type Queue struct {
	conn                  *nats.Conn
	js                    jetstream.JetStream
	controls              controlRouter
	affinity              AffinityStore
	directDispatchEnabled bool
	directTimeout         time.Duration
	turns                 jetstream.Consumer
	resumes               jetstream.Consumer
	continuations         jetstream.Consumer
	toolExecuteSandbox    jetstream.Consumer
	toolExecuteMCP        jetstream.Consumer
	toolEvents            jetstream.Consumer
	sandboxProvision      jetstream.Consumer
}

type channelSpec struct {
	stream            string
	subject           string
	filterSubject     string
	consumer          string
	legacyShardPrefix string
	maxMsgSize        int32
	ackWait           time.Duration
	maxWaiting        int
	maxAckPending     int
}

var (
	turnsChannelSpec              = channelSpec{stream: TurnsStreamName, subject: turnsWildcardSubject, filterSubject: turnsConsumerFilter, consumer: TurnsConsumerName, legacyShardPrefix: TurnsConsumerName + "_s", maxMsgSize: maxDeliveryMessageSize, maxWaiting: globalConsumerMaxWaiting, maxAckPending: globalConsumerMaxAckPending}
	resumesChannelSpec            = channelSpec{stream: ResumesStreamName, subject: resumesWildcardSubject, filterSubject: resumesConsumerFilter, consumer: ResumesConsumerName, legacyShardPrefix: ResumesConsumerName + "_s", maxMsgSize: maxDeliveryMessageSize, maxWaiting: globalConsumerMaxWaiting, maxAckPending: globalConsumerMaxAckPending}
	continuationsChannelSpec      = channelSpec{stream: ResumesStreamName, subject: resumesWildcardSubject, filterSubject: continuationsConsumerFilter, consumer: ContinuationsConsumerName, maxMsgSize: maxDeliveryMessageSize, maxWaiting: globalConsumerMaxWaiting, maxAckPending: globalConsumerMaxAckPending}
	toolExecuteSandboxChannelSpec = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteSandboxFilter, consumer: ToolExecuteSandboxConsumerName, maxMsgSize: maxDeliveryMessageSize}
	toolExecuteMCPChannelSpec     = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteMCPFilter, consumer: ToolExecuteMCPConsumerName, maxMsgSize: maxDeliveryMessageSize, ackWait: 10 * time.Second}
	toolEventsChannelSpec         = channelSpec{stream: ToolEventsStreamName, subject: toolEventsTerminalFilter, filterSubject: toolEventsTerminalFilter, consumer: ToolEventsConsumerName, maxMsgSize: maxToolEventMessageSize}
	sandboxProvisionChannelSpec   = channelSpec{stream: SandboxProvisionStreamName, subject: sandboxProvisionWildcard, filterSubject: sandboxProvisionWildcard, consumer: SandboxProvisionConsumerName, maxMsgSize: maxToolEventMessageSize, ackWait: 15 * time.Second}
)

func (q *Queue) WithAffinityStore(store AffinityStore) *Queue {
	if q == nil {
		return nil
	}
	q.affinity = store
	if store != nil {
		q.directDispatchEnabled = true
	}
	return q
}

func (q *Queue) WithDirectDispatch(enabled bool) *Queue {
	if q == nil {
		return nil
	}
	q.directDispatchEnabled = enabled
	return q
}

func turnSubject(sessionUUID, threadUUID string) string {
	return turnsSubjectPrefix + sessionUUID + "." + threadUUID
}

func resumeSubject(sessionUUID, threadUUID string) string {
	return resumesSubjectPrefix + sessionUUID + "." + threadUUID
}

func continuationSubject(sessionUUID, threadUUID string) string {
	return resumeSubject(sessionUUID, threadUUID) + continuationsSubjectSuffix
}

func toolExecuteSubject(pool, sessionUUID, threadUUID string) string {
	return toolExecuteSubjectPrefix + pool + "." + sessionUUID + "." + threadUUID
}

func toolEventSubject(sessionUUID, threadUUID, callUUID, kind string) string {
	return toolEventsSubjectPrefix + sessionUUID + "." + threadUUID + "." + callUUID + "." + kind
}

func sandboxProvisionSubject(sessionUUID, codeSessionUUID string) string {
	return sandboxProvisionSubjectPrefix + sessionUUID + "." + codeSessionUUID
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
	continuations, err := provisionChannel(ctx, js, continuationsChannelSpec, replicas)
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
	sandboxProvision, err := provisionChannel(ctx, js, sandboxProvisionChannelSpec, replicas)
	if err != nil {
		return nil, err
	}
	return &Queue{
		conn:               connection,
		js:                 js,
		directTimeout:      defaultDirectDispatchTimeout,
		turns:              turns,
		resumes:            resumes,
		continuations:      continuations,
		toolExecuteSandbox: toolExecuteSandbox,
		toolExecuteMCP:     toolExecuteMCP,
		toolEvents:         toolEvents,
		sandboxProvision:   sandboxProvision,
	}, nil
}

func provisionChannel(ctx context.Context, js jetstream.JetStream, spec channelSpec, replicas int) (jetstream.Consumer, error) {
	stream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: spec.stream, Subjects: []string{spec.subject}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Replicas: replicas,
		MaxBytes: 64 << 20, MaxMsgSize: spec.maxMsgSize, Duplicates: time.Hour,
	})
	if err != nil {
		return nil, err
	}
	if spec.legacyShardPrefix != "" {
		if err := deleteLegacyShardConsumers(ctx, stream, spec.legacyShardPrefix); err != nil {
			return nil, err
		}
	}
	ackWait := spec.ackWait
	if ackWait <= 0 {
		ackWait = defaultWorkQueueAckWait
	}
	cfg := jetstream.ConsumerConfig{
		Durable: spec.consumer, FilterSubject: spec.filterSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: ackWait, MaxRequestBatch: 1, MaxDeliver: -1, MaxWaiting: spec.maxWaiting, MaxAckPending: spec.maxAckPending,
	}
	consumer, err := js.CreateOrUpdateConsumer(ctx, spec.stream, cfg)
	if err == nil {
		return consumer, nil
	}
	if existing, lookupErr := js.Consumer(ctx, spec.stream, spec.consumer); lookupErr == nil {
		if info, infoErr := existing.Info(ctx); infoErr == nil && (info.Config.FilterSubject != spec.filterSubject || (spec.maxWaiting > 0 && info.Config.MaxWaiting != spec.maxWaiting) || (spec.maxAckPending != 0 && info.Config.MaxAckPending != spec.maxAckPending)) {
			_ = js.DeleteConsumer(ctx, spec.stream, spec.consumer)
			return js.CreateOrUpdateConsumer(ctx, spec.stream, cfg)
		}
	}
	return nil, err
}

func deleteLegacyShardConsumers(ctx context.Context, stream jetstream.Stream, prefix string) error {
	lister := stream.ConsumerNames(ctx)
	var stale []string
	for name := range lister.Name() {
		if isLegacyShardConsumerName(name, prefix) {
			stale = append(stale, name)
		}
	}
	if err := lister.Err(); err != nil {
		return err
	}
	for _, name := range stale {
		if err := stream.DeleteConsumer(ctx, name); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return err
		}
	}
	return nil
}

func isLegacyShardConsumerName(name, prefix string) bool {
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok || suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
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
	continuations, err := js.Consumer(ctx, ResumesStreamName, ContinuationsConsumerName)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		continuations = nil
	} else if err != nil {
		return nil, err
	}
	toolExecuteMCP, err := js.Consumer(ctx, ToolExecuteStreamName, ToolExecuteMCPConsumerName)
	if err != nil {
		return nil, err
	}
	queue := &Queue{
		conn:           connection,
		js:             js,
		directTimeout:  defaultDirectDispatchTimeout,
		turns:          turns,
		resumes:        resumes,
		continuations:  continuations,
		toolExecuteMCP: toolExecuteMCP,
	}
	if err := queue.controls.ensureSynced(ctx, connection); err != nil {
		return nil, err
	}
	return queue, nil
}

func BindToolWorker(ctx context.Context, connection *nats.Conn) (*Queue, error) {
	js, err := jetstream.New(connection)
	if err != nil {
		return nil, err
	}
	toolExecuteSandbox, err := js.Consumer(ctx, ToolExecuteStreamName, ToolExecuteSandboxConsumerName)
	if err != nil {
		return nil, err
	}
	toolExecuteMCP, err := js.Consumer(ctx, ToolExecuteStreamName, ToolExecuteMCPConsumerName)
	if err != nil {
		return nil, err
	}
	sandboxProvision, err := js.Consumer(ctx, SandboxProvisionStreamName, SandboxProvisionConsumerName)
	if err != nil {
		return nil, err
	}
	queue := &Queue{
		conn:               connection,
		js:                 js,
		directTimeout:      defaultDirectDispatchTimeout,
		toolExecuteSandbox: toolExecuteSandbox,
		toolExecuteMCP:     toolExecuteMCP,
		sandboxProvision:   sandboxProvision,
	}
	if err := queue.controls.ensureSynced(ctx, connection); err != nil {
		return nil, err
	}
	return queue, nil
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
		purgeTarget{SandboxProvisionStreamName, sandboxProvisionSubjectPrefix + sessionUUID + ".>"},
	)
}

func (q *Queue) PurgeThread(ctx context.Context, sessionUUID, threadUUID string) error {
	if q == nil || sessionUUID == "" || threadUUID == "" {
		return nil
	}
	return q.purgeTargets(ctx,
		purgeTarget{TurnsStreamName, turnSubject(sessionUUID, threadUUID)},
		purgeTarget{ResumesStreamName, resumeSubject(sessionUUID, threadUUID)},
		purgeTarget{ResumesStreamName, continuationSubject(sessionUUID, threadUUID)},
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
			if target.stream == SandboxProvisionStreamName && errors.Is(err, jetstream.ErrStreamNotFound) {
				continue
			}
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

func (q *Queue) tryFetchAnyNoWait() (jetstream.Msg, error) {
	if q.continuations != nil {
		msg, err := fetchConsumerNoWait(q.continuations)
		if err != nil || msg != nil {
			return msg, err
		}
	}
	if q.resumes != nil {
		msg, err := fetchConsumerNoWait(q.resumes)
		if err != nil || msg != nil {
			return msg, err
		}
	}
	if q.turns != nil {
		msg, err := fetchConsumerNoWait(q.turns)
		if err != nil || msg != nil {
			return msg, err
		}
	}
	return nil, nil
}

func (q *Queue) fetchOne(ctx context.Context, wait time.Duration) (jetstream.Msg, error) {
	msg, err := q.tryFetchAnyNoWait()
	if err != nil || msg != nil {
		return msg, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(fetchOnePollStep)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ctx.Err()
			}
			return nil, nil
		case <-ticker.C:
			msg, err = q.tryFetchAnyNoWait()
			if err != nil || msg != nil {
				return msg, err
			}
		}
	}
}
