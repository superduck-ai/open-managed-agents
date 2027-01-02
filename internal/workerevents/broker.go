package workerevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

const (
	// StreamName 是所有 Code Session 共用的 worker 入站事件 JetStream Stream 名称。
	StreamName = "OMA_WORKER_INBOUND"
	// subjectPrefix 后拼接 Code Session ID，组成当前 v2 协议的会话级 subject。
	subjectPrefix = "oma.worker.inbound.v2."
	// streamSubject 使用 > 通配符，让共享 Stream 收集所有会话的入站事件。
	streamSubject = subjectPrefix + ">"
	// LargePayloadThreshold counts actual payload bytes, excluding envelope overhead.
	LargePayloadThreshold = storage.EventPayloadThreshold
	// MaxOffloadedPayloadBytes 是允许外置到对象存储的单个 payload 大小上限。
	// payload 不只来自 ingress 请求体（activation 历史来自 session_events），
	// 因此该契约属于 worker event 传输层，而不是 HTTP body 限制。
	MaxOffloadedPayloadBytes = 16 << 20
	LogicalRetention         = 30 * 24 * time.Hour
	// AcknowledgementStoreTTL 是事件到 ACK subject 临时映射的有效期：20 分钟。
	// received/processing 回执会续期；映射过期后依靠消息重投重建，不代表消息已完成。
	AcknowledgementStoreTTL     = 20 * time.Minute
	duplicateWindow             = 24 * time.Hour
	memoryMaxAckPending         = 1000
	maxConcurrentConsumerEnsure = 8
)

type PayloadReference struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	CleanupJobID string `json:"cleanup_job_id"`
}

type ControlGuard struct {
	InterruptEventID  string   `json:"interrupt_event_id,omitempty"`
	ThreadID          string   `json:"thread_id,omitempty"`
	BatchMessageIDs   []string `json:"batch_message_ids,omitempty"`
	WorkerEpoch       int64    `json:"worker_epoch,omitempty"`
	ToolPublicEventID string   `json:"tool_public_event_id,omitempty"`
	ToolRequestID     string   `json:"tool_request_id,omitempty"`
	ToolUseID         string   `json:"tool_use_id,omitempty"`
	InputEventID      string   `json:"input_event_id,omitempty"`
}

// EnvelopeV1 retains the Go type name used by callers while version 2 changes
// transport ownership from PostgreSQL rows to JetStream messages.
type EnvelopeV1 struct {
	Version        int               `json:"version"`
	CodeSessionID  string            `json:"code_session_id"`
	EventID        string            `json:"event_id"`
	PayloadEventID string            `json:"payload_event_id,omitempty"`
	SequenceNum    int64             `json:"sequence_num"`
	EventType      string            `json:"event_type"`
	EventSubtype   string            `json:"event_subtype,omitempty"`
	Payload        json.RawMessage   `json:"payload,omitempty"`
	PayloadRef     *PayloadReference `json:"payload_ref,omitempty"`
	ControlGuard   *ControlGuard     `json:"control_guard,omitempty"`
	ExpiresAt      time.Time         `json:"expires_at"`
}

type Delivery struct {
	Envelope      EnvelopeV1
	AckSubject    string
	Lane          string
	PublishedAt   time.Time
	DeliveryCount uint64
	TraceParent   string
}

// IsExpired 报告 now 是否已越过 envelope 的逻辑有效期。过期消息不允许静默跳过：
// 消费方必须终止对应 Code Session，该判定因此收敛在 envelope 自身。
func (e EnvelopeV1) IsExpired(now time.Time) bool {
	return !e.ExpiresAt.IsZero() && !now.Before(e.ExpiresAt)
}

// ExceedsLargePayload uses the same actual-byte threshold as durable event storage.
func ExceedsLargePayload(payloadSize int) bool {
	return payloadSize > LargePayloadThreshold
}

type ExpiredEvent struct {
	StreamSequence uint64
	Envelope       EnvelopeV1
	// InvalidSubject 表示无法归属合法 Session 的实际 subject。
	// ScanExpired 只在按精确序号删除成功后返回此标记，供调用方告警而不访问 PG。
	InvalidSubject bool
	// DecodeError 表示不可解析或身份不符的消息；Envelope 此时只含可信 subject
	// 中的 Session ID 和基于服务端存储时间的兜底期限，不含不可信对象引用。
	DecodeError error
}

type Subscription interface {
	Messages() <-chan Delivery
	Errors() <-chan error
	Close() error
}

type Broker interface {
	Publish(context.Context, string, EnvelopeV1) error
	Subscribe(context.Context, string) (Subscription, error)
	InProgress(ctx context.Context, ackSubject string) error
	DoubleAck(ctx context.Context, ackSubject string) error
	Nak(ctx context.Context, ackSubject string) error
	ScanExpired(context.Context, uint64, int, time.Time) ([]ExpiredEvent, uint64, error)
	PurgeSession(context.Context, string) error
}

func EventEnvelope(codeSessionID, eventID, payloadEventID string, eventType, eventSubtype string, payload json.RawMessage, expiresAt time.Time) EnvelopeV1 {
	return EnvelopeV1{
		Version:        2,
		CodeSessionID:  codeSessionID,
		EventID:        eventID,
		PayloadEventID: payloadEventID,
		EventType:      eventType,
		EventSubtype:   eventSubtype,
		Payload:        payload,
		ExpiresAt:      expiresAt,
	}
}

func Subject(codeSessionID string) (string, error) {
	if codeSessionID == "" || strings.ContainsAny(codeSessionID, ".*> \t\r\n") {
		return "", errors.New("invalid code session ID for worker event subject")
	}
	return subjectPrefix + codeSessionID, nil
}

func consumerName(codeSessionID string) string { return "oma_worker_" + codeSessionID }

type JetStreamBroker struct {
	consumerInactiveThreshold time.Duration
	maxMessageBytes           int32
	connection                *nats.Conn
	js                        jetstream.JetStream
	ensureSem                 chan struct{}
}

func NewJetStream(ctx context.Context, connection *nats.Conn, cfg config.WorkerEventStreamConfig) (*JetStreamBroker, error) {
	if cfg.ConsumerInactiveThreshold <= 0 {
		return nil, errors.New("worker event consumer inactive threshold must be positive")
	}
	if connection == nil || !connection.IsConnected() {
		return nil, nats.ErrDisconnected
	}
	js, err := jetstream.New(connection)
	if err != nil {
		return nil, fmt.Errorf("create worker event JetStream client: %w", err)
	}
	duplicates := duplicateWindow
	if cfg.MaxAge > 0 {
		duplicates = min(duplicates, cfg.MaxAge)
	}
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       StreamName,
		Subjects:   []string{streamSubject},
		Retention:  jetstream.WorkQueuePolicy,
		Discard:    jetstream.DiscardNew,
		MaxAge:     cfg.MaxAge,
		MaxBytes:   cfg.MaxBytes,
		MaxMsgSize: cfg.MaxMsgSize,
		Storage:    jetstream.FileStorage,
		Replicas:   cfg.Replicas,
		Duplicates: duplicates,
	})
	if err != nil {
		return nil, fmt.Errorf("ensure worker event stream: %w", err)
	}
	return &JetStreamBroker{
		connection:                connection,
		js:                        js,
		maxMessageBytes:           cfg.MaxMsgSize,
		consumerInactiveThreshold: cfg.ConsumerInactiveThreshold,
		ensureSem:                 make(chan struct{}, maxConcurrentConsumerEnsure),
	}, nil
}

func (b *JetStreamBroker) Publish(ctx context.Context, messageID string, envelope EnvelopeV1) (err error) {
	lane := laneForEvent(envelope)
	ctx, span := telemetry.Start(ctx, "oma.worker_event.publish",
		telemetry.AttrCodeSessionID.String(envelope.CodeSessionID),
		telemetry.AttrEventID.String(envelope.EventID),
		telemetry.AttrEventType.String(envelope.EventType),
		telemetry.AttrLane.String(lane.name()),
	)
	startedAt := time.Now()
	defer func() {
		publishMetrics.Get().workerEvent.Record(ctx, time.Since(startedAt).Seconds(), metric.WithAttributes(telemetry.AttrLane.String(lane.name()), telemetry.AttrOutcome.String(telemetry.Outcome(err))))
		telemetry.SetErrorStatus(span, err)
		span.End()
	}()
	subjectName, err := lane.subject(envelope.CodeSessionID)
	if err != nil {
		return err
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("marshal worker event envelope: %w", err)
	}
	if int64(len(body)) > int64(b.maxMessageBytes) {
		return fmt.Errorf("worker event envelope is %d bytes, limit is %d", len(body), b.maxMessageBytes)
	}
	message := nats.NewMsg(subjectName)
	message.Data = body
	message.Header.Set(nats.MsgIdHdr, messageID)
	telemetry.InjectTraceParent(ctx, message.Header.Set)
	if _, err := b.js.PublishMsg(ctx, message); err != nil {
		return fmt.Errorf("publish worker event: %w", err)
	}
	return nil
}

func (b *JetStreamBroker) Subscribe(ctx context.Context, codeSessionID string) (Subscription, error) {
	consumers := make([]jetstream.Consumer, len(deliveryLanes))
	errs := make([]error, len(deliveryLanes))
	var initGroup sync.WaitGroup
	for i, lane := range deliveryLanes {
		initGroup.Go(func() {
			consumers[i], errs[i] = b.laneConsumer(ctx, codeSessionID, lane)
		})
	}
	initGroup.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	subCtx, cancel := context.WithCancel(ctx)
	s := &jetStreamSubscription{ctx: subCtx, cancel: cancel, messages: make(chan Delivery), errors: make(chan error, 1)}
	var readers sync.WaitGroup
	for _, consumer := range consumers {
		readers.Go(func() { s.receive(consumer) })
	}
	go func() {
		readers.Wait()
		close(s.messages)
		close(s.errors)
	}()
	return s, nil
}

func (b *JetStreamBroker) laneConsumer(ctx context.Context, codeSessionID string, lane deliveryLane) (jetstream.Consumer, error) {
	filter, err := lane.subject(codeSessionID)
	if err != nil {
		return nil, err
	}
	if b.ensureSem != nil {
		select {
		case b.ensureSem <- struct{}{}:
			defer func() { <-b.ensureSem }()
		case <-ctx.Done():
			return nil, fmt.Errorf("ensure worker event consumer: %w", ctx.Err())
		}
	}
	name := lane.consumerName(codeSessionID)
	cfg := jetstream.ConsumerConfig{
		Name:              name,
		Durable:           name,
		DeliverPolicy:     jetstream.DeliverAllPolicy,
		AckPolicy:         jetstream.AckExplicitPolicy,
		FilterSubject:     filter,
		MaxDeliver:        -1,
		BackOff:           []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute},
		MaxRequestBatch:   1,
		InactiveThreshold: b.consumerInactiveThreshold,
	}
	consumer, err := b.js.CreateOrUpdateConsumer(ctx, StreamName, cfg)
	if err != nil {
		if ctx.Err() == nil && isStorageImmutableUpdateError(err) {
			if reconciled, ok := b.reconcileStorageConflictConsumer(ctx, cfg); ok {
				return reconciled, nil
			}
		}
		return nil, fmt.Errorf("ensure worker event consumer: %w", err)
	}
	return consumer, nil
}

func (b *JetStreamBroker) reconcileStorageConflictConsumer(ctx context.Context, desired jetstream.ConsumerConfig) (jetstream.Consumer, bool) {
	existing, err := b.js.Consumer(ctx, StreamName, desired.Name)
	if err != nil {
		return nil, false
	}
	info, err := existing.Info(ctx)
	if err != nil {
		return nil, false
	}
	if info.Config.FilterSubject != desired.FilterSubject ||
		info.Config.AckPolicy != desired.AckPolicy ||
		info.Config.DeliverPolicy != desired.DeliverPolicy {
		return nil, false
	}
	desired.MemoryStorage = info.Config.MemoryStorage
	updated, err := b.js.CreateOrUpdateConsumer(ctx, StreamName, desired)
	if err != nil {
		return nil, false
	}
	return updated, true
}

func isStorageImmutableUpdateError(err error) bool {
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "storage") {
		return false
	}
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == 10012 || apiErr.ErrorCode == 10148) {
		return true
	}
	return strings.Contains(msg, "can not be updated") || strings.Contains(msg, "cannot be updated")
}

func (b *JetStreamBroker) InProgress(_ context.Context, ackSubject string) error {
	if ackSubject == "" {
		return errAckSubjectEmpty
	}
	return b.connection.Publish(ackSubject, []byte("+WPI"))
}

func (b *JetStreamBroker) DoubleAck(ctx context.Context, ackSubject string) error {
	if ackSubject == "" {
		return errAckSubjectEmpty
	}
	if _, err := b.connection.RequestWithContext(ctx, ackSubject, []byte("+ACK")); err != nil {
		return fmt.Errorf("confirm worker event ACK: %w", err)
	}
	return nil
}

func (b *JetStreamBroker) Nak(_ context.Context, ackSubject string) error {
	if ackSubject == "" {
		return errAckSubjectEmpty
	}
	return b.connection.Publish(ackSubject, []byte("-NAK"))
}

// ScanExpired 扫描逻辑到期事件；唯一的删除副作用是移除无法归属 Session 的非法 subject。
// 合法 subject 即使正文损坏也保留。返回错误时仍返回已处理事件，避免丢失删除告警。
func (b *JetStreamBroker) ScanExpired(ctx context.Context, cursor uint64, limit int, now time.Time) ([]ExpiredEvent, uint64, error) {
	stream, err := b.js.Stream(ctx, StreamName)
	if err != nil {
		return nil, cursor, err
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return nil, cursor, err
	}
	if info.State.Msgs == 0 {
		return nil, 0, nil
	}
	sequence := cursor
	if sequence < info.State.FirstSeq || sequence > info.State.LastSeq {
		sequence = info.State.FirstSeq
	}
	expired := make([]ExpiredEvent, 0)
	for inspected := 0; inspected < limit && sequence <= info.State.LastSeq; inspected++ {
		message, getErr := stream.GetMsg(ctx, sequence, jetstream.WithGetMsgSubject(streamSubject))
		if errors.Is(getErr, jetstream.ErrMsgNotFound) {
			return expired, 0, nil
		}
		if getErr != nil {
			return expired, sequence, getErr
		}
		if message.Sequence > info.State.LastSeq {
			return expired, 0, nil
		}
		event := storedWorkerEvent(message)
		if event.InvalidSubject {
			// 用 GetMsg 实际返回的序号删除，不能使用跳过空洞之前的扫描游标。
			if err := stream.DeleteMsg(ctx, message.Sequence); err != nil {
				return expired, sequence, fmt.Errorf("delete invalid worker event at sequence %d: %w", message.Sequence, err)
			}
		}
		if event.InvalidSubject || event.DecodeError != nil || event.Envelope.IsExpired(now) {
			expired = append(expired, event)
		}
		sequence = message.Sequence + 1
	}
	if sequence > info.State.LastSeq {
		sequence = 0
	}
	return expired, sequence, nil
}

func storedWorkerEvent(message *jetstream.RawStreamMsg) ExpiredEvent {
	event := ExpiredEvent{StreamSequence: message.Sequence}
	sessionID, valid := sessionFromSubject(message.Subject)
	if !valid {
		event.InvalidSubject = true
		return event
	}
	err := json.Unmarshal(message.Data, &event.Envelope)
	if err != nil || event.Envelope.Version != 2 || event.Envelope.CodeSessionID != sessionID || event.Envelope.ExpiresAt.IsZero() {
		// JSON/time 解码错误可能包含原始字段值，不能进入运行日志。
		event.DecodeError = errInvalidStoredEnvelope
		event.Envelope = EnvelopeV1{CodeSessionID: sessionID, ExpiresAt: message.Time.Add(LogicalRetention)}
	}
	return event
}

func (b *JetStreamBroker) PurgeSession(ctx context.Context, codeSessionID string) error {
	if _, err := Subject(codeSessionID); err != nil {
		return err
	}
	stream, err := b.js.Stream(ctx, StreamName)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// 先删除 consumer；若删除失败，消息仍保留，可被 expiry 再次发现并重试。
	for _, lane := range deliveryLanes {
		if err := b.js.DeleteConsumer(ctx, StreamName, lane.consumerName(codeSessionID)); err != nil && !errors.Is(err, jetstream.ErrConsumerNotFound) {
			return err
		}
	}
	for _, lane := range deliveryLanes {
		filter, _ := lane.subject(codeSessionID)
		if err := stream.Purge(ctx, jetstream.WithPurgeSubject(filter)); err != nil {
			return err
		}
	}
	return nil
}

type jetStreamSubscription struct {
	ctx       context.Context
	cancel    context.CancelFunc
	messages  chan Delivery
	errors    chan error
	closeOnce sync.Once
}

func (s *jetStreamSubscription) Messages() <-chan Delivery { return s.messages }
func (s *jetStreamSubscription) Errors() <-chan error      { return s.errors }

func (s *jetStreamSubscription) receive(consumer jetstream.Consumer) {
	defer s.cancel()
	for s.ctx.Err() == nil {
		batch, err := consumer.Fetch(1, jetstream.FetchContext(s.ctx))
		if err != nil {
			if s.ctx.Err() == nil {
				s.report(err)
			}
			return
		}
		for message := range batch.Messages() {
			var envelope EnvelopeV1
			if err := json.Unmarshal(message.Data(), &envelope); err != nil {
				s.report(fmt.Errorf("decode worker event envelope: %w", err))
				return
			}
			metadata, err := message.Metadata()
			if err != nil {
				s.report(fmt.Errorf("read worker event metadata: %w", err))
				return
			}
			envelope.SequenceNum = int64(metadata.Sequence.Stream)
			delivery := Delivery{
				Envelope: envelope, AckSubject: message.Reply(), Lane: laneForEvent(envelope).name(), PublishedAt: metadata.Timestamp,
				DeliveryCount: metadata.NumDelivered, TraceParent: message.Headers().Get(telemetry.TraceParentHeader),
			}
			select {
			case s.messages <- delivery:
			case <-s.ctx.Done():
				_ = message.Nak()
				return
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, context.Canceled) {
			s.report(err)
			return
		}
	}
}

func (s *jetStreamSubscription) report(err error) {
	select {
	case s.errors <- err:
	default:
	}
}

func (s *jetStreamSubscription) Close() error {
	s.closeOnce.Do(s.cancel)
	return nil
}

type memoryMessage struct {
	id         uint64
	envelope   EnvelopeV1
	delivered  bool
	deliveries uint64
}

type MemoryBroker struct {
	mu            sync.Mutex
	nextID        uint64
	queues        map[string][]*memoryMessage
	subs          map[string]*memorySubscription
	ackSubjectMap map[string]*memoryMessage
	messageIDs    map[string]time.Time
	brainWork     brainWorkHub
}

func NewMemory() *MemoryBroker {
	return &MemoryBroker{
		queues: make(map[string][]*memoryMessage), subs: make(map[string]*memorySubscription),
		ackSubjectMap: make(map[string]*memoryMessage), messageIDs: make(map[string]time.Time),
	}
}

// Pending returns a point-in-time copy of unacknowledged envelopes. It is used
// by in-process diagnostics and tests without changing durable delivery state.
func (b *MemoryBroker) Pending(codeSessionID string) []EnvelopeV1 {
	b.mu.Lock()
	defer b.mu.Unlock()
	queue := append([]*memoryMessage(nil), b.queues[codeSessionID]...)
	queue = append(queue, b.queues[codeSessionID+string(replyLane)]...)
	sort.Slice(queue, func(i, j int) bool { return queue[i].id < queue[j].id })
	result := make([]EnvelopeV1, len(queue))
	for i, message := range queue {
		result[i] = message.envelope
		result[i].Payload = append(json.RawMessage(nil), message.envelope.Payload...)
		if message.envelope.PayloadRef != nil {
			reference := *message.envelope.PayloadRef
			result[i].PayloadRef = &reference
		}
	}
	return result
}

func (b *MemoryBroker) Publish(ctx context.Context, messageID string, envelope EnvelopeV1) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := Subject(envelope.CodeSessionID); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.messageIDs[messageID]; messageID != "" && exists {
		return nil
	}
	b.nextID++
	envelope.SequenceNum = int64(b.nextID)
	message := &memoryMessage{id: b.nextID, envelope: envelope}
	queueKey := envelope.CodeSessionID + string(laneForEvent(envelope))
	b.queues[queueKey] = append(b.queues[queueKey], message)
	if messageID != "" {
		now := time.Now()
		b.evictStaleMessageIDsLocked(now)
		b.messageIDs[messageID] = now
	}
	b.dispatchLocked(envelope.CodeSessionID)
	return nil
}

// evictStaleMessageIDsLocked 在去重集合增长到阈值后清理超出 duplicateWindow 的消息 ID，
// 防止长驻内存 broker 的去重 map 只增不减；窗口语义与 JetStream Duplicates 对齐。
func (b *MemoryBroker) evictStaleMessageIDsLocked(now time.Time) {
	if len(b.messageIDs) < 1024 {
		return
	}
	cutoff := now.Add(-duplicateWindow)
	for id, publishedAt := range b.messageIDs {
		if publishedAt.Before(cutoff) {
			delete(b.messageIDs, id)
		}
	}
}

func (b *MemoryBroker) Subscribe(ctx context.Context, codeSessionID string) (Subscription, error) {
	if _, err := Subject(codeSessionID); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if existing := b.subs[codeSessionID]; existing != nil {
		b.undeliverLocked(codeSessionID)
		select {
		case existing.errors <- errors.New("worker event consumer was superseded"):
		default:
		}
	}
	s := &memorySubscription{broker: b, codeSessionID: codeSessionID, messages: make(chan Delivery, memoryMaxAckPending*len(deliveryLanes)), errors: make(chan error, 1), done: make(chan struct{})}
	b.subs[codeSessionID] = s
	b.dispatchLocked(codeSessionID)
	b.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-s.done:
		}
	}()
	return s, nil
}

func (b *MemoryBroker) InProgress(context.Context, string) error { return nil }

func (b *MemoryBroker) DoubleAck(_ context.Context, ackSubject string) error {
	if ackSubject == "" {
		return errAckSubjectEmpty
	}
	key, _, _ := strings.Cut(ackSubject, ".")
	b.mu.Lock()
	defer b.mu.Unlock()
	message := b.ackSubjectMap[key]
	if message == nil {
		return errMemoryAckNotFound
	}
	sessionID := message.envelope.CodeSessionID
	queueKey := sessionID + string(laneForEvent(message.envelope))
	queue := b.queues[queueKey]
	index := slices.Index(queue, message)
	if index < 0 {
		return errMemoryAckNotFound
	}
	delete(b.ackSubjectMap, key)
	b.queues[queueKey] = slices.Delete(queue, index, index+1)
	b.dispatchLocked(sessionID)
	return nil
}

func (b *MemoryBroker) Nak(_ context.Context, ackSubject string) error {
	if ackSubject == "" {
		return errAckSubjectEmpty
	}
	key, delivery, _ := strings.Cut(ackSubject, ".")
	b.mu.Lock()
	defer b.mu.Unlock()
	message := b.ackSubjectMap[key]
	if message == nil || delivery != strconv.FormatUint(message.deliveries, 10) {
		return nil
	}
	message.delivered = false
	delete(b.ackSubjectMap, key)
	b.dispatchLocked(message.envelope.CodeSessionID)
	return nil
}

func (b *MemoryBroker) undeliverLocked(codeSessionID string) {
	for _, lane := range deliveryLanes {
		queue := b.queues[codeSessionID+string(lane)]
		for _, message := range queue {
			message.delivered = false
			delete(b.ackSubjectMap, b.ackKey(message))
		}
	}
}

func (b *MemoryBroker) ScanExpired(_ context.Context, cursor uint64, limit int, now time.Time) ([]ExpiredEvent, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	messages := make([]*memoryMessage, 0)
	for _, queue := range b.queues {
		messages = append(messages, queue...)
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].id < messages[j].id })
	expired := make([]ExpiredEvent, 0)
	next := uint64(0)
	inspected := 0
	for _, message := range messages {
		if message.id < cursor {
			continue
		}
		if inspected >= limit {
			return expired, next, nil
		}
		inspected++
		next = message.id + 1
		if message.envelope.IsExpired(now) {
			expired = append(expired, ExpiredEvent{StreamSequence: message.id, Envelope: message.envelope})
		}
	}
	return expired, 0, nil
}

func (b *MemoryBroker) PurgeSession(_ context.Context, codeSessionID string) error {
	if _, err := Subject(codeSessionID); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, lane := range deliveryLanes {
		queueKey := codeSessionID + string(lane)
		for _, message := range b.queues[queueKey] {
			delete(b.ackSubjectMap, b.ackKey(message))
		}
		delete(b.queues, queueKey)
	}
	return nil
}

func (b *MemoryBroker) dispatchLocked(codeSessionID string) {
	subscription := b.subs[codeSessionID]
	if subscription == nil {
		return
	}
	for _, lane := range deliveryLanes {
		queue := b.queues[codeSessionID+string(lane)]
		for _, message := range queue[:min(len(queue), memoryMaxAckPending)] {
			if !message.delivered {
				b.dispatchHeadLocked(subscription, message)
			}
		}
	}
}

func (b *MemoryBroker) dispatchHeadLocked(subscription *memorySubscription, message *memoryMessage) {
	message.delivered = true
	message.deliveries++
	key := b.ackKey(message)
	b.ackSubjectMap[key] = message
	delivery := Delivery{Envelope: message.envelope, AckSubject: key + "." + strconv.FormatUint(message.deliveries, 10)}
	select {
	case subscription.messages <- delivery:
	default:
		message.delivered = false
		delete(b.ackSubjectMap, key)
	}
}

func (b *MemoryBroker) ackKey(message *memoryMessage) string {
	return "memory-worker-event-ack-" + strconv.FormatUint(message.id, 10)
}

type memorySubscription struct {
	broker        *MemoryBroker
	codeSessionID string
	messages      chan Delivery
	errors        chan error
	done          chan struct{}
	closeOnce     sync.Once
}

func (s *memorySubscription) Messages() <-chan Delivery { return s.messages }
func (s *memorySubscription) Errors() <-chan error      { return s.errors }
func (s *memorySubscription) Close() error {
	s.closeOnce.Do(func() {
		s.broker.mu.Lock()
		if s.broker.subs[s.codeSessionID] == s {
			delete(s.broker.subs, s.codeSessionID)
			s.broker.undeliverLocked(s.codeSessionID)
		}
		close(s.done)
		s.broker.mu.Unlock()
	})
	return nil
}
