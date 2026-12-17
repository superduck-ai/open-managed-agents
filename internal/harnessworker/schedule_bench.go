package harnessworker

import (
	"context"
	"errors"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type ScheduleDelivery struct {
	SessionUUID string
	ThreadUUID  string
	TurnUUID    string
}

func DecodeScheduleDelivery(data []byte) (ScheduleDelivery, error) {
	env, err := decodeDelivery(data)
	if err != nil {
		return ScheduleDelivery{}, err
	}
	return ScheduleDelivery{
		SessionUUID: env.Turn.SessionUUID,
		ThreadUUID:  env.Turn.ThreadUUID,
		TurnUUID:    env.Turn.UUID,
	}, nil
}

func (w *Worker) RunScheduleConsumer(ctx context.Context, wait time.Duration, handle func(context.Context, int, jetstream.Msg, []byte)) {
	w.consume(ctx, wait, handle)
}

func (w *Worker) RecordScheduleAffinity(sessionUUID, threadUUID string, isDirect bool) {
	w.recordSessionAffinity(sessionUUID, threadUUID, isDirect)
}

func HandoffScheduleDelivery(msg jetstream.Msg, runErr error) error {
	return handoffModel(msg, runErr)
}

func IsScheduleRedelivery(err error) bool {
	return errors.Is(err, errNeedsRedelivery)
}

func ScheduleHeartbeatPeriod() time.Duration {
	return heartbeatPeriod
}

func ScheduleFirstHeartbeatDelay(turnID string) time.Duration {
	return firstHeartbeatDelay(turnID)
}

func ScheduleResumesCap(limit int) int {
	slots := newResumesQuotaSlots(limit)
	if slots == nil {
		return limit
	}
	return cap(slots)
}

func (q *Queue) PublishScheduleInput(ctx context.Context, session db.Session, message cloudharness.InputMessage, dedupID string, allowDirect bool) (bool, error) {
	sender, ok := q.InputSender(session).(natsInputSender)
	if !ok {
		return false, errors.New("unexpected input sender implementation")
	}
	return sender.SendToInputQueueWithRoute(ctx, message, dedupID, allowDirect)
}

func (q *Queue) ScheduleConsumerBacklog(ctx context.Context) (uint64, int, error) {
	var totalPending uint64
	var totalAckPending int
	for _, consumer := range []jetstream.Consumer{q.turns, q.resumes, q.continuations} {
		if consumer == nil {
			continue
		}
		info, err := consumer.Info(ctx)
		if err != nil {
			return totalPending, totalAckPending, err
		}
		totalPending += info.NumPending
		totalAckPending += info.NumAckPending
	}
	return totalPending, totalAckPending, nil
}
