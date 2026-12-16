//go:build integration

package db_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type ackGate struct {
	net.Conn
	armed       atomic.Bool
	intercepted chan struct{}
	release     chan struct{}
}

func (g *ackGate) Dial(network, address string) (net.Conn, error) {
	conn, err := net.DialTimeout(network, address, 3*time.Second)
	if err != nil {
		return nil, err
	}
	g.Conn = conn
	return g, nil
}

func (g *ackGate) Read(p []byte) (int, error) {
	n, err := g.Conn.Read(p)
	if n > 0 && g.armed.CompareAndSwap(true, false) {
		close(g.intercepted)
		<-g.release
	}
	return n, err
}

func TestOutboxPublisherProcess(t *testing.T) {
	if os.Getenv("OMA_TRACE_CHILD") != "publisher" {
		return
	}
	in := json.NewDecoder(os.Stdin)
	var request publishRequest
	if err := in.Decode(&request); err != nil {
		t.Fatal(err)
	}
	wait := func(op string) {
		var command string
		if err := in.Decode(&command); err != nil || command != op {
			t.Fatalf("expected %s: %v", op, err)
		}
	}
	gate := &ackGate{intercepted: make(chan struct{}), release: make(chan struct{})}
	conn, err := nats.Connect(request.URL, nats.NoReconnect(), nats.SetCustomDialer(gate))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := t.Context()
	queue, err := harnessworker.Bind(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if err = conn.FlushTimeout(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "sending")
	wait("accept")
	gate.armed.Store(true)
	ref := request.Turn
	sender := queue.InputSender(db.Session{UUID: ref.SessionUUID, WorkspaceUUID: ref.WorkspaceUUID, OrganizationUUID: ref.OrganizationUUID})
	var content cloudharness.Input = cloudharness.ToolResultReady{}
	if request.UserInput {
		content = cloudharness.UserMessage{Text: "read"}
	}
	result := make(chan error, 1)
	go func() {
		result <- sender.SendToInputQueue(ctx, cloudharness.InputMessage{GroupID: cloudharness.ThreadID(ref.EffectiveThreadUUID()), Content: content}, request.InputUUID)
	}()
	select {
	case <-gate.intercepted:
	case err := <-result:
		t.Fatalf("publisher bypassed barrier: %v", err)
	}
	fmt.Fprintln(os.Stdout, "accepted")
	wait("pubAck")
	close(gate.release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "confirmed")
	wait("finish")
}

type publishRequest struct {
	UserInput bool              `json:"user_input"`
	URL       string            `json:"url"`
	Turn      db.HarnessTurnRef `json:"turn"`
	InputUUID string            `json:"input_uuid"`
}

type publisher struct {
	*traceProcess
	wake db.HarnessWake
}

type traceProcess struct {
	cmd *exec.Cmd
	in  *json.Encoder
	out *bufio.Scanner
}

func startPublisher(t *testing.T, url string, wake db.HarnessWake, userInput bool) (*publisher, error) {
	proc, err := startTraceProcess(t, "TestOutboxPublisherProcess", "publisher")
	if err != nil {
		return nil, err
	}
	p := &publisher{traceProcess: proc, wake: wake}
	req := publishRequest{UserInput: userInput, URL: url, Turn: wake.Turn, InputUUID: wake.InputUUID}
	if err = p.in.Encode(req); err != nil {
		return nil, err
	}
	return p, p.expect("sending")
}

func startTraceProcess(t *testing.T, test, role string) (*traceProcess, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+test+"$", "-test.count=1")
	cmd.Env = []string{"OMA_TRACE_CHILD=" + role}
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	p := &traceProcess{cmd: cmd, in: json.NewEncoder(input), out: bufio.NewScanner(output)}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return p, nil
}

func (p *traceProcess) expect(stage string) error {
	if !p.out.Scan() || p.out.Text() != stage {
		return fmt.Errorf("child expected %s, got %q: %v", stage, p.out.Text(), p.out.Err())
	}
	return nil
}

func (p *traceProcess) stop(crash bool) error {
	if crash {
		if err := p.cmd.Process.Kill(); err != nil {
			return err
		}
		err := p.cmd.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Exited() {
			return fmt.Errorf("child did not terminate by signal: %v", err)
		}
		return nil
	}
	if err := p.in.Encode("finish"); err != nil {
		return err
	}
	for p.out.Scan() {
	}
	if err := p.out.Err(); err != nil {
		return err
	}
	return p.cmd.Wait()
}

type publication struct {
	Stage string `json:"stage"`
	Gen   int    `json:"gen"`
}

type outboxState struct {
	Gen     int                 `json:"gen"`
	Pending bool                `json:"pending"`
	Pubs    map[int]publication `json:"pubs"`
	Seen    []int               `json:"seen"`
	Queued  map[int]int         `json:"queued"`
	Effects map[int]int         `json:"effects"`
	Faults  int                 `json:"faults"`
}

type outboxReplay struct {
	t          *testing.T
	fixture    *db.OutboxFixture
	broker     string
	js         jetstream.JetStream
	stream     jetstream.Stream
	consumer   jetstream.Consumer
	publishers map[int]*publisher
	wakes      []db.HarnessWake
	deliveries map[int][]jetstream.Msg
	state      outboxState
}

func TestHarnessTraceOutbox(t *testing.T) {
	db.RunHarnessTraces(t, "outbox", func(t *testing.T, source, data []byte) error {
		r := outboxReplay{t: t}
		return harnesstrace.Replay("outbox", source, data, r.apply, r.observe)
	})
}

func (r *outboxReplay) init() error {
	t := r.t
	r.fixture = db.NewOutboxFixture(t)
	broker, err := newTraceBroker(t)
	if err != nil {
		return err
	}
	r.broker, r.js = broker.url, broker.js
	ctx := t.Context()
	if r.stream, err = r.js.Stream(ctx, harnessworker.ResumesStreamName); err != nil {
		return err
	}
	r.publishers = map[int]*publisher{}
	r.deliveries = map[int][]jetstream.Msg{}
	r.state = outboxState{Seen: []int{}, Pubs: map[int]publication{1: {Stage: "idle"}, 2: {Stage: "idle"}}, Faults: 2}
	if err = r.enqueue("A"); err != nil {
		return err
	}
	r.consumer, err = r.stream.Consumer(ctx, harnessworker.ResumesConsumerNameForSession(r.wakes[0].Turn.SessionUUID))
	return err
}

func (r *outboxReplay) enqueue(tool string) error {
	wake, err := r.fixture.Enqueue(tool)
	if err != nil {
		return err
	}
	if len(r.wakes) > 0 && wake.InputUUID == r.wakes[0].InputUUID {
		return errors.New("resume UUID reused")
	}
	r.wakes = append(r.wakes, wake)
	r.state.Gen = len(r.wakes)
	return nil
}

func (r *outboxReplay) apply(c harnesstrace.Command) error {
	switch c.Op {
	case "init":
		return r.init()
	case "advance":
		return r.enqueue("C")
	case "expire":
		return r.expire()
	}
	id, err := strconv.Atoi(c.Args[0])
	if err != nil {
		return err
	}
	switch c.Op {
	case "scan":
		pending, err := r.fixture.Pending()
		if err != nil || len(pending) != 1 {
			return fmt.Errorf("pending=%d: %v", len(pending), err)
		}
		p, err := startPublisher(r.t, r.broker, pending[0], false)
		if err != nil {
			return err
		}
		r.publishers[id] = p
		r.state.Pubs[id] = publication{Stage: "sending", Gen: r.state.Gen}
	case "commit", "ack":
		return r.consume(c.Op, id)
	default:
		return r.publish(c.Op, id)
	}
	return nil
}

func (r *outboxReplay) publish(op string, id int) error {
	p := r.publishers[id]
	if p == nil {
		return errors.New("missing publisher")
	}
	state := r.state.Pubs[id]
	switch op {
	case "accept", "pubAck":
		if err := p.in.Encode(op); err != nil {
			return err
		}
		stage := "confirmed"
		if op == "accept" {
			stage = "accepted"
		}
		if err := p.expect(stage); err != nil {
			return err
		}
		state.Stage = stage
		if op == "accept" && !slices.Contains(r.state.Seen, state.Gen) {
			r.state.Seen = append(r.state.Seen, state.Gen)
			slices.Sort(r.state.Seen)
		}
	case "mark", "crash":
		if op == "mark" {
			if err := r.fixture.Mark(p.wake); err != nil {
				return err
			}
		} else {
			r.state.Faults--
		}
		if err := p.stop(op == "crash"); err != nil {
			return err
		}
		delete(r.publishers, id)
		state = publication{Stage: "idle"}
	default:
		return errors.New("unsupported publication")
	}
	r.state.Pubs[id] = state
	return nil
}

func (r *outboxReplay) decode(data []byte, header nats.Header) (int, error) {
	var envelope struct {
		Kind string            `json:"kind"`
		Turn db.HarnessTurnRef `json:"turn"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return 0, err
	}
	for i, w := range r.wakes {
		ref := w.Turn
		ref.UUID = w.InputUUID
		if ref == envelope.Turn && envelope.Kind == w.Kind && header.Get("Nats-Msg-Id") == w.Kind+":"+w.InputUUID {
			return i + 1, nil
		}
	}
	return 0, errors.New("unexpected routing scope or deduplication identity")
}

func (r *outboxReplay) consume(op string, gen int) error {
	for len(r.deliveries[gen]) == 0 {
		msg, err := r.consumer.Next(jetstream.FetchMaxWait(2 * time.Second))
		if err != nil {
			return err
		}
		actual, err := r.decode(msg.Data(), msg.Headers())
		if err != nil {
			return err
		}
		r.deliveries[actual] = append(r.deliveries[actual], msg)
	}
	if op == "commit" {
		return r.fixture.Commit(gen)
	}
	if err := r.fixture.CheckRedelivery(r.wakes[gen-1], gen); err != nil {
		return err
	}
	msg := r.deliveries[gen][0]
	if err := msg.DoubleAck(r.t.Context()); err != nil {
		return err
	}
	r.deliveries[gen] = r.deliveries[gen][1:]
	return nil
}

func (r *outboxReplay) expire() error {
	if err := expireTraceIDs(r.t, r.js, r.stream, "oma.harness.resumes.v1.probe"); err != nil {
		return err
	}
	r.state.Seen = []int{}
	r.state.Faults--
	return nil
}

func expireTraceIDs(t *testing.T, js jetstream.JetStream, stream jetstream.Stream, subject string) error {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	info, err := stream.Info(ctx)
	if err != nil {
		return err
	}
	config := info.Config
	probe := uuid.NewString()
	send := func() (*jetstream.PubAck, error) {
		return js.Publish(ctx, subject, nil, jetstream.WithMsgID(probe), jetstream.WithExpectStream(config.Name))
	}
	first, err := send()
	if err != nil {
		return err
	}
	short := config
	short.Duplicates = 100 * time.Millisecond
	if _, err = js.UpdateStream(ctx, short); err != nil {
		return err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			ack, err := send()
			if err != nil {
				return err
			}
			if ack.Duplicate {
				continue
			}
			if ack.Sequence <= first.Sequence {
				return errors.New("probe did not advance")
			}
			for _, seq := range []uint64{first.Sequence, ack.Sequence} {
				if err = stream.DeleteMsg(ctx, seq); err != nil {
					return err
				}
			}
			if _, err = js.UpdateStream(ctx, config); err != nil {
				return err
			}

			return nil
		}
	}
}

func (r *outboxReplay) observe() (outboxState, error) {
	s := r.state
	pending, err := r.fixture.Pending()
	if err != nil {
		return s, err
	}
	if len(pending) > 1 || len(pending) == 1 && pending[0] != r.wakes[s.Gen-1] {
		return s, errors.New("wrong pending wake")
	}
	s.Pending = len(pending) == 1
	if s.Effects, err = r.fixture.Effects(); err != nil {
		return s, err
	}
	ctx := r.t.Context()
	info, err := r.stream.Info(ctx)
	if err != nil {
		return s, err
	}
	s.Queued = map[int]int{1: 0, 2: 0}
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		raw, err := r.stream.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return s, err
		}
		gen, err := r.decode(raw.Data, raw.Header)
		if err != nil {
			return s, err
		}
		s.Queued[gen]++
	}
	if uint64(s.Queued[1]+s.Queued[2]) != info.State.Msgs {
		return s, errors.New("inconsistent stream snapshot")
	}
	return s, nil
}

type traceBroker struct {
	url   string
	queue *harnessworker.Queue
	js    jetstream.JetStream
}

func newTraceBroker(t *testing.T) (traceBroker, error) {
	server, err := natsserver.NewServer(&natsserver.Options{Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir()})
	if err != nil {
		return traceBroker{}, err
	}
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		return traceBroker{}, errors.New("JetStream unavailable")
	}
	broker := server.ClientURL()
	nc, err := nats.Connect(broker)
	if err != nil {
		return traceBroker{}, err
	}
	t.Cleanup(nc.Close)
	ctx := t.Context()
	queue, err := harnessworker.Provision(ctx, nc, 1)
	if err != nil {
		return traceBroker{}, err
	}
	js, err := jetstream.New(nc)
	if err != nil {
		return traceBroker{}, err
	}
	return traceBroker{url: broker, queue: queue, js: js}, nil
}
