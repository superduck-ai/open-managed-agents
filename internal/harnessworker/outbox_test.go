package harnessworker

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestOutboxUnavailablePublisher(t *testing.T) {
	ctx := t.Context()
	for _, q := range []*Queue{nil, {}} {
		if q.PublishSandboxProvision(ctx, testSandboxProvision()) == nil {
			t.Error("provision succeeded without broker")
		}
		if q.PublishToolExecute(ctx, testToolExecution(sessioncontract.HarnessToolPoolSandbox)) == nil {
			t.Error("tool execution succeeded without broker")
		}
		if q.PublishToolEvent(ctx, testToolEvent()) == nil {
			t.Error("tool event succeeded without broker")
		}
	}
}

func TestOutboxWrongStreamOnReplay(t *testing.T) {
	ctx := t.Context()
	q := harnessTestQueue(t)
	p := testSandboxProvision()
	if err := q.PublishSandboxProvision(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := q.js.DeleteStream(ctx, SandboxProvisionStreamName); err != nil {
		t.Fatal(err)
	}
	other, err := q.js.CreateStream(ctx, jetstream.StreamConfig{Name: "OTHER", Subjects: []string{sandboxProvisionWildcard}})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.PublishSandboxProvision(ctx, p); err == nil {
		t.Fatal("unexpected stream acknowledged replay")
	}
	info, err := other.Info(ctx)
	if err != nil || info.State.Msgs != 0 {
		t.Fatalf("unexpected stream state %v, %v", info, err)
	}
}

func TestOutboxReplayAfterAck(t *testing.T) {
	ctx := t.Context()
	q := harnessTestQueue(t)
	p := testSandboxProvision()
	publish := func() {
		t.Helper()
		if err := q.PublishSandboxProvision(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	consume := func() {
		t.Helper()
		msg, err := q.sandboxProvision.Next(jetstream.FetchMaxWait(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if err := msg.DoubleAck(ctx); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	publish()
	consume()
	publish()
	waitForSandboxProvisionStreamEmpty(t, q)
	p.Attempt++
	publish()
	consume()
	waitForSandboxProvisionStreamEmpty(t, q)
}
