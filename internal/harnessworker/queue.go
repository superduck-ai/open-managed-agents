package harnessworker

import (
	"context"
	"errors"
	"fmt"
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
	SandboxProvisionStreamName     = "OMA_HARNESS_SANDBOX_PROVISION"
	SandboxProvisionConsumerName   = "oma_harness_sandbox_provision"
	turnsSubjectPrefix             = "oma.harness.turns.v1."
	resumesSubjectPrefix           = "oma.harness.resumes.v1."
	toolExecuteSubjectPrefix       = "oma.harness.tool.execute.v1."
	toolEventsSubjectPrefix        = "oma.harness.tool_events.v1."
	sandboxProvisionSubjectPrefix  = "oma.harness.sandbox_provision.v1."
	toolBatchReadySubjectPrefix    = "oma.harness.batch.v1."
	turnsWildcardSubject           = turnsSubjectPrefix + ">"
	resumesWildcardSubject         = resumesSubjectPrefix + ">"
	toolExecuteWildcardSubject     = toolExecuteSubjectPrefix + ">"
	toolExecuteSandboxFilter       = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolSandbox + ".>"
	toolExecuteMCPFilter           = toolExecuteSubjectPrefix + sessioncontract.HarnessToolPoolMCP + ".>"
	toolEventsTerminalFilter       = toolEventsSubjectPrefix + "*.*.*.terminal"
	sandboxProvisionWildcard       = sandboxProvisionSubjectPrefix + ">"
	maxDeliveryMessageSize         = 1 << 20
	maxToolEventMessageSize        = 64 << 10
	fetchOnePollStep               = 25 * time.Millisecond
)

type Queue struct {
	conn               *nats.Conn
	js                 jetstream.JetStream
	workersKV          jetstream.KeyValue
	controls           controlRouter
	turnsLegacy        jetstream.Consumer
	resumesLegacy      jetstream.Consumer
	turnsShards        [AffinityShardCount]jetstream.Consumer
	resumesShards      [AffinityShardCount]jetstream.Consumer
	toolExecuteSandbox jetstream.Consumer
	toolExecuteMCP     jetstream.Consumer
	toolEvents         jetstream.Consumer
	sandboxProvision   jetstream.Consumer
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
	toolExecuteSandboxChannelSpec = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteSandboxFilter, consumer: ToolExecuteSandboxConsumerName, maxMsgSize: maxDeliveryMessageSize}
	toolExecuteMCPChannelSpec     = channelSpec{stream: ToolExecuteStreamName, subject: toolExecuteWildcardSubject, filterSubject: toolExecuteMCPFilter, consumer: ToolExecuteMCPConsumerName, maxMsgSize: maxDeliveryMessageSize, ackWait: 10 * time.Second}
	toolEventsChannelSpec         = channelSpec{stream: ToolEventsStreamName, subject: toolEventsTerminalFilter, filterSubject: toolEventsTerminalFilter, consumer: ToolEventsConsumerName, maxMsgSize: maxToolEventMessageSize}
	sandboxProvisionChannelSpec   = channelSpec{stream: SandboxProvisionStreamName, subject: sandboxProvisionWildcard, filterSubject: sandboxProvisionWildcard, consumer: SandboxProvisionConsumerName, maxMsgSize: maxToolEventMessageSize, ackWait: 15 * time.Second}
)

func shardToken(shard int) string {
	return fmt.Sprintf("s%02d", shard)
}

func TurnsShardConsumerName(shard int) string {
	return fmt.Sprintf("%s_s%02d", TurnsConsumerName, shard)
}

func ResumesShardConsumerName(shard int) string {
	return fmt.Sprintf("%s_s%02d", ResumesConsumerName, shard)
}

func TurnsConsumerNameForSession(sessionUUID string) string {
	return TurnsShardConsumerName(SessionShard(sessionUUID))
}

func ResumesConsumerNameForSession(sessionUUID string) string {
	return ResumesShardConsumerName(SessionShard(sessionUUID))
}

func turnSubject(sessionUUID, threadUUID string) string {
	return turnsSubjectPrefix + shardToken(SessionShard(sessionUUID)) + "." + sessionUUID + "." + threadUUID
}

func resumeSubject(sessionUUID, threadUUID string) string {
	return resumesSubjectPrefix + shardToken(SessionShard(sessionUUID)) + "." + sessionUUID + "." + threadUUID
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
	turnsShards, turnsLegacy, err := provisionShardedStream(ctx, js, TurnsStreamName, turnsSubjectPrefix, TurnsConsumerName, replicas)
	if err != nil {
		return nil, err
	}
	resumesShards, resumesLegacy, err := provisionShardedStream(ctx, js, ResumesStreamName, resumesSubjectPrefix, ResumesConsumerName, replicas)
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
	workersKV, err := provisionWorkersKV(ctx, js, replicas)
	if err != nil {
		return nil, err
	}
	return &Queue{
		conn:               connection,
		js:                 js,
		workersKV:          workersKV,
		turnsLegacy:        turnsLegacy,
		resumesLegacy:      resumesLegacy,
		turnsShards:        turnsShards,
		resumesShards:      resumesShards,
		toolExecuteSandbox: toolExecuteSandbox,
		toolExecuteMCP:     toolExecuteMCP,
		toolEvents:         toolEvents,
		sandboxProvision:   sandboxProvision,
	}, nil
}

func provisionShardedStream(
	ctx context.Context,
	js jetstream.JetStream,
	streamName string,
	subjectPrefix string,
	legacyConsumer string,
	replicas int,
) ([AffinityShardCount]jetstream.Consumer, jetstream.Consumer, error) {
	var consumers [AffinityShardCount]jetstream.Consumer
	_, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: streamName, Subjects: []string{subjectPrefix + ">"}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Replicas: replicas,
		MaxBytes: 64 << 20, MaxMsgSize: maxDeliveryMessageSize, Duplicates: time.Hour,
	})
	if err != nil {
		return consumers, nil, err
	}
	legacyFilter := subjectPrefix + "*.*"
	if existing, lookupErr := js.Consumer(ctx, streamName, legacyConsumer); lookupErr == nil {
		if info, infoErr := existing.Info(ctx); infoErr == nil && info.Config.FilterSubject != legacyFilter {
			if _, updErr := upsertWorkQueueConsumer(ctx, js, streamName, legacyConsumer, legacyFilter); updErr != nil {
				_ = js.DeleteConsumer(ctx, streamName, legacyConsumer)
			}
		}
	}
	for shard := range AffinityShardCount {
		name := fmt.Sprintf("%s_s%02d", legacyConsumer, shard)
		filter := subjectPrefix + shardToken(shard) + ".*.*"
		consumer, createErr := upsertWorkQueueConsumer(ctx, js, streamName, name, filter)
		if createErr != nil {
			return consumers, nil, createErr
		}
		consumers[shard] = consumer
	}
	legacy, legacyErr := upsertWorkQueueConsumer(ctx, js, streamName, legacyConsumer, legacyFilter)
	if legacyErr != nil {
		return consumers, nil, legacyErr
	}
	return consumers, legacy, nil
}

func upsertWorkQueueConsumer(
	ctx context.Context,
	js jetstream.JetStream,
	streamName string,
	durable string,
	filterSubject string,
) (jetstream.Consumer, error) {
	cfg := jetstream.ConsumerConfig{
		Durable: durable, FilterSubject: filterSubject, AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: 45 * time.Second, MaxRequestBatch: 1, MaxDeliver: -1,
	}
	consumer, err := js.CreateOrUpdateConsumer(ctx, streamName, cfg)
	if err == nil {
		return consumer, nil
	}
	if existing, lookupErr := js.Consumer(ctx, streamName, durable); lookupErr == nil {
		if info, infoErr := existing.Info(ctx); infoErr == nil && info.Config.FilterSubject != filterSubject {
			_ = js.DeleteConsumer(ctx, streamName, durable)
			return js.CreateOrUpdateConsumer(ctx, streamName, cfg)
		}
	}
	return nil, err
}

func provisionWorkersKV(ctx context.Context, js jetstream.JetStream, replicas int) (jetstream.KeyValue, error) {
	if replicas <= 0 {
		replicas = 1
	}
	return js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket:   WorkersKVBucketName,
		TTL:      workerPresenceTTL,
		Storage:  jetstream.MemoryStorage,
		Replicas: replicas,
		History:  1,
	})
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
	var turnsShards [AffinityShardCount]jetstream.Consumer
	var resumesShards [AffinityShardCount]jetstream.Consumer
	for shard := range AffinityShardCount {
		tc, tErr := js.Consumer(ctx, TurnsStreamName, TurnsShardConsumerName(shard))
		if tErr != nil {
			return nil, tErr
		}
		rc, rErr := js.Consumer(ctx, ResumesStreamName, ResumesShardConsumerName(shard))
		if rErr != nil {
			return nil, rErr
		}
		turnsShards[shard] = tc
		resumesShards[shard] = rc
	}
	turnsLegacy, err := optionalConsumer(ctx, js, TurnsStreamName, TurnsConsumerName)
	if err != nil {
		return nil, err
	}
	resumesLegacy, err := optionalConsumer(ctx, js, ResumesStreamName, ResumesConsumerName)
	if err != nil {
		return nil, err
	}
	toolExecuteMCP, err := js.Consumer(ctx, ToolExecuteStreamName, ToolExecuteMCPConsumerName)
	if err != nil {
		return nil, err
	}
	workersKV, err := js.KeyValue(ctx, WorkersKVBucketName)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		replicas := 1
		if stream, sErr := js.Stream(ctx, TurnsStreamName); sErr == nil {
			if info, iErr := stream.Info(ctx); iErr == nil && info.Config.Replicas > 0 {
				replicas = info.Config.Replicas
			}
		}
		workersKV, err = provisionWorkersKV(ctx, js, replicas)
	}
	if err != nil {
		return nil, err
	}
	queue := &Queue{
		conn:           connection,
		js:             js,
		workersKV:      workersKV,
		turnsLegacy:    turnsLegacy,
		resumesLegacy:  resumesLegacy,
		turnsShards:    turnsShards,
		resumesShards:  resumesShards,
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
		toolExecuteSandbox: toolExecuteSandbox,
		toolExecuteMCP:     toolExecuteMCP,
		sandboxProvision:   sandboxProvision,
	}
	if err := queue.controls.ensureSynced(ctx, connection); err != nil {
		return nil, err
	}
	return queue, nil
}

func optionalConsumer(ctx context.Context, js jetstream.JetStream, streamName, consumerName string) (jetstream.Consumer, error) {
	consumer, err := js.Consumer(ctx, streamName, consumerName)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, nil
	}
	return consumer, err
}

func (q *Queue) PurgeSession(ctx context.Context, sessionUUID string) error {
	if q == nil || sessionUUID == "" {
		return nil
	}
	return q.purgeTargets(ctx,
		purgeTarget{TurnsStreamName, turnsSubjectPrefix + "*." + sessionUUID + ".>"},
		purgeTarget{TurnsStreamName, turnsSubjectPrefix + sessionUUID + ".>"},
		purgeTarget{ResumesStreamName, resumesSubjectPrefix + "*." + sessionUUID + ".>"},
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
		purgeTarget{TurnsStreamName, turnsSubjectPrefix + sessionUUID + "." + threadUUID},
		purgeTarget{ResumesStreamName, resumeSubject(sessionUUID, threadUUID)},
		purgeTarget{ResumesStreamName, resumesSubjectPrefix + sessionUUID + "." + threadUUID},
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
	if q.resumesLegacy != nil {
		if msg, err := fetchConsumerNoWait(q.resumesLegacy); err != nil || msg != nil {
			return msg, err
		}
	}
	for shard := range AffinityShardCount {
		if consumer := q.resumesShards[shard]; consumer != nil {
			msg, err := fetchConsumerNoWait(consumer)
			if err != nil || msg != nil {
				return msg, err
			}
		}
	}
	if q.turnsLegacy != nil {
		if msg, err := fetchConsumerNoWait(q.turnsLegacy); err != nil || msg != nil {
			return msg, err
		}
	}
	for shard := range AffinityShardCount {
		if consumer := q.turnsShards[shard]; consumer != nil {
			msg, err := fetchConsumerNoWait(consumer)
			if err != nil || msg != nil {
				return msg, err
			}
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
