package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

type workerChildConfig struct {
	natsURL   string
	redisAddr string
	httpAddr  string
	workerID  string
	inc       string
	slots     int
	drain     time.Duration
	shortDur  time.Duration
	mediumDur time.Duration
	longDur   time.Duration
}

type childProc struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	drained chan struct{}
	name    string
}

func durationForUUID(id string, shortDur, mediumDur, longDur time.Duration) time.Duration {
	switch uuid.MustParse(id)[0] {
	case 0:
		return longDur
	case 1:
		return mediumDur
	default:
		return shortDur
	}
}

func isShortUUID(id string) bool {
	return uuid.MustParse(id)[0] >= 2
}

func firstHeartbeatWait(turnID string) time.Duration {
	delay := harnessworker.ScheduleFirstHeartbeatDelay(turnID)
	if delay <= 0 {
		return harnessworker.ScheduleHeartbeatPeriod()
	}
	return delay
}

func runWorkerChild(cfg workerChildConfig) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store, closeStore, err := openAffinityStore(ctx, cfg.redisAddr, cfg.httpAddr)
	if err != nil {
		return err
	}
	defer closeStore()

	nc, err := nats.Connect(cfg.natsURL)
	if err != nil {
		return err
	}
	defer nc.Close()

	q, err := harnessworker.Bind(ctx, nc)
	if err != nil {
		return err
	}

	w := harnessworker.New(nil, q, slog.New(slog.DiscardHandler)).
		WithWorkerID(cfg.workerID).
		WithIncarnation(cfg.inc).
		WithDrainTimeout(cfg.drain).
		WithMaxConcurrentDeliveries(cfg.slots).
		WithAffinityStore(store)

	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancel()
	}()

	var outMu sync.Mutex
	emit := func(line string) {
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = fmt.Fprintln(os.Stdout, line)
	}

	w.RunScheduleConsumer(ctx, time.Second, func(work context.Context, _ int, m jetstream.Msg, b []byte) {
		start := time.Now().UnixMicro()
		var queued int64
		var attempts uint64
		if m != nil {
			b = m.Data()
			md, mdErr := m.Metadata()
			if mdErr != nil {
				panic(mdErr)
			}
			queued = md.Timestamp.UnixMicro()
			attempts = md.NumDelivered
		}
		deliv, decErr := harnessworker.DecodeScheduleDelivery(b)
		if decErr != nil {
			panic(decErr)
		}
		emit(fmt.Sprintf("start,%s,%d,%d,%d", deliv.TurnUUID, start, queued, attempts))
		w.RecordScheduleAffinity(deliv.SessionUUID, deliv.ThreadUUID, m == nil)

		dur := durationForUUID(deliv.TurnUUID, cfg.shortDur, cfg.mediumDur, cfg.longDur)
		if !runSimulatedTurn(work, m, deliv.TurnUUID, dur, emit) {
			return
		}
		if m != nil {
			ackCtx, ackCancel := context.WithTimeout(context.Background(), 2*time.Second)
			ackErr := m.DoubleAck(ackCtx)
			ackCancel()
			if ackErr != nil {
				panic(ackErr)
			}
		}
		emit(fmt.Sprintf("done,%s,%d", deliv.TurnUUID, time.Now().UnixMicro()))
	})
	return nil
}

func runSimulatedTurn(work context.Context, m jetstream.Msg, turnID string, dur time.Duration, emit func(string)) bool {
	if dur <= time.Second {
		time.Sleep(dur)
		return true
	}
	timer := time.NewTimer(dur)
	defer timer.Stop()
	hbPeriod := harnessworker.ScheduleHeartbeatPeriod()
	tick := time.NewTicker(firstHeartbeatWait(turnID))
	defer tick.Stop()
	for {
		select {
		case <-timer.C:
			return true
		case <-work.Done():
			emit(fmt.Sprintf("cancel,%s,%d", turnID, time.Now().UnixMicro()))
			if m == nil {
				panic("long delivery routed direct")
			}
			handoffErr := harnessworker.HandoffScheduleDelivery(m, work.Err())
			if !harnessworker.IsScheduleRedelivery(handoffErr) {
				panic(handoffErr)
			}
			return false
		case <-tick.C:
			if m != nil {
				if err := m.InProgress(); err != nil {
					panic(err)
				}
			}
			tick.Reset(hbPeriod)
		}
	}
}

func startEmbeddedJetStream(ctx context.Context, storeDir string) (*natsserver.Server, *nats.Conn, *harnessworker.Queue, error) {
	srv, err := natsserver.NewServer(&natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		NoSigs:    true,
		JetStream: true,
		StoreDir:  storeDir,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		srv.Shutdown()
		return nil, nil, nil, errors.New("embedded JetStream server did not become ready")
	}
	conn, err := nats.Connect(srv.ClientURL())
	if err != nil {
		srv.Shutdown()
		srv.WaitForShutdown()
		return nil, nil, nil, err
	}
	q, err := harnessworker.Provision(ctx, conn, 1)
	if err != nil {
		conn.Close()
		srv.Shutdown()
		srv.WaitForShutdown()
		return nil, nil, nil, err
	}
	return srv, conn, q, nil
}

func runLoadCase(ctx context.Context, cfg RunConfig, csvPath string) error {
	runDir, err := os.MkdirTemp("", "harness-load-nats-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(runDir)

	srv, conn, q, err := startEmbeddedJetStream(ctx, runDir)
	if err != nil {
		return err
	}
	defer func() {
		conn.Close()
		srv.Shutdown()
		srv.WaitForShutdown()
	}()

	httpAddr := ""
	var httpSrv *affinityHTTPServer
	if cfg.RedisAddr == "" {
		httpSrv, err = startAffinityHTTPServer()
		if err != nil {
			return err
		}
		defer httpSrv.Close()
		httpAddr = httpSrv.addr
	}
	store, closeStore, err := openAffinityStore(ctx, cfg.RedisAddr, httpAddr)
	if err != nil {
		return err
	}
	defer closeStore()
	q.WithAffinityStore(store).WithDirectDispatch(true)

	f, err := os.Create(csvPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var csvMu sync.Mutex
	writeCSV := func(format string, args ...any) {
		csvMu.Lock()
		defer csvMu.Unlock()
		_, _ = fmt.Fprintf(f, format+"\n", args...)
	}

	resumesCap := harnessworker.ScheduleResumesCap(cfg.Slots)
	writeCSV(
		"meta,%d,%d,%d,%d,%d,%d,%s,%s,%s,%d,%d,%d,%d",
		cfg.Workers, cfg.Slots, resumesCap,
		cfg.ShortDur.Milliseconds(), cfg.MediumDur.Milliseconds(), cfg.LongDur.Milliseconds(),
		cfg.Profile, cfg.Mode, cfg.Lane, cfg.Sources, cfg.Share,
		cfg.Warmup.Milliseconds(), cfg.Duration.Milliseconds(),
	)

	var pending sync.Map
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	pool := make([]*childProc, cfg.Workers)
	launch := func(idx, gen int) error {
		return launchWorkerProcess(ctx, exe, srv.ClientURL(), httpAddr, cfg, idx, gen, pool, &pending, writeCSV)
	}
	stop := func(idx int) error {
		return stopWorkerProcess(pool[idx], writeCSV)
	}

	for i := range pool {
		if err := launch(i, 0); err != nil {
			return err
		}
	}
	time.Sleep(500 * time.Millisecond)

	begin := time.Now().Add(cfg.Warmup)
	end := begin.Add(cfg.Duration)
	writeCSV("window,%d,%d", begin.UnixMicro(), end.UnixMicro())

	var sourceErrMu sync.Mutex
	var sourceErrs []error
	recordSourceErr := func(e error) {
		if e == nil {
			return
		}
		sourceErrMu.Lock()
		sourceErrs = append(sourceErrs, e)
		sourceErrMu.Unlock()
	}

	var wg sync.WaitGroup
	for i := range cfg.Sources {
		srcIdx := i
		wg.Go(func() {
			if err := runLoadSource(ctx, q, cfg, srcIdx, end, &pending, writeCSV); err != nil {
				recordSourceErr(err)
			}
		})
	}

	if cfg.Mode == "roll" {
		for i := range pool {
			delay := time.Until(begin.Add(cfg.RollStart + time.Duration(i)*cfg.RollStep))
			if delay > 0 {
				time.Sleep(delay)
			}
			if err := stop(i); err != nil {
				return err
			}
			if err := launch(i, 1); err != nil {
				return err
			}
		}
	}

	wg.Wait()
	for i := range pool {
		if err := stop(i); err != nil {
			return err
		}
	}
	if len(sourceErrs) > 0 {
		return sourceErrs[0]
	}

	pendingCount, ackPending, err := q.ScheduleConsumerBacklog(ctx)
	if err != nil {
		return err
	}
	if pendingCount != 0 || ackPending != 0 {
		return fmt.Errorf("consumers not drained: pending=%d ack_pending=%d", pendingCount, ackPending)
	}
	return nil
}

func launchWorkerProcess(
	ctx context.Context,
	exe string,
	natsURL string,
	httpAddr string,
	cfg RunConfig,
	idx int,
	gen int,
	pool []*childProc,
	pending *sync.Map,
	writeCSV func(string, ...any),
) error {
	id := fmt.Sprintf("w%d", idx)
	inc := fmt.Sprintf("g%d", gen)
	name := id + inc
	args := []string{
		"-worker",
		"-worker-nats", natsURL,
		"-worker-id", id,
		"-worker-inc", inc,
		"-slots", strconv.Itoa(cfg.Slots),
		"-drain", cfg.Drain.String(),
		"-short-dur", cfg.ShortDur.String(),
		"-medium-dur", cfg.MediumDur.String(),
		"-long-dur", cfg.LongDur.String(),
	}
	if cfg.RedisAddr != "" {
		args = append(args, "-redis", cfg.RedisAddr)
	} else {
		args = append(args, "-worker-http", httpAddr)
	}

	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	drained := make(chan struct{})
	writeCSV("launch,%s,%d", name, time.Now().UnixMicro())
	if err := cmd.Start(); err != nil {
		return err
	}
	pool[idx] = &childProc{cmd: cmd, in: in, drained: drained, name: name}
	go func() {
		defer close(drained)
		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			writeCSV("%s,%s", line, name)
			if strings.HasPrefix(line, "done,") {
				key := strings.SplitN(line, ",", 3)[1]
				if ch, ok := pending.LoadAndDelete(key); ok {
					close(ch.(chan struct{}))
				}
			}
		}
	}()
	return nil
}

func stopWorkerProcess(c *childProc, writeCSV func(string, ...any)) error {
	if c == nil {
		return nil
	}
	writeCSV("stop,%s,%d", c.name, time.Now().UnixMicro())
	if err := c.in.Close(); err != nil {
		return err
	}
	<-c.drained
	err := c.cmd.Wait()
	writeCSV("exit,%s,%d", c.name, time.Now().UnixMicro())
	return err
}

func buildSourceMessage(lane, kind string, rank int, sid, id string) cloudharness.InputMessage {
	msg := cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(sid),
		Content: cloudharness.UserMessage{Text: "x"},
	}
	if kind != "resume" {
		return msg
	}
	switch lane {
	case "same":
		msg.Content = cloudharness.ToolResultReady{}
	case "legacy":
		msg.Content = cloudharness.TurnRecovery{}
	default:
		if isShortUUID(id) {
			if rank%2 == 0 {
				msg.Content = cloudharness.ToolResultReady{}
			} else {
				msg.Content = cloudharness.ChoiceResponse{}
			}
		} else {
			msg.Content = cloudharness.TurnRecovery{}
		}
	}
	return msg
}

func runLoadSource(
	ctx context.Context,
	q *harnessworker.Queue,
	cfg RunConfig,
	srcIdx int,
	end time.Time,
	pending *sync.Map,
	writeCSV func(string, ...any),
) error {
	time.Sleep(time.Duration(srcIdx) * time.Millisecond)
	sid := uuid.NewString()
	sess := db.Session{
		UUID:             sid,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
	}
	rank := (srcIdx * 37) % cfg.Sources
	kind := "turn"
	if rank < cfg.Sources*cfg.Share/100 {
		kind = "resume"
	}
	deliveryWait := max(90*time.Second, cfg.LongDur*4)
	for k := 0; time.Now().Before(end); k++ {
		u := uuid.New()
		if kind == "resume" {
			u[0] = byte(rank % 5)
		} else {
			u[0] = 4
		}
		id := u.String()
		msg := buildSourceMessage(cfg.Lane, kind, rank, sid, id)
		ch := make(chan struct{})
		pending.Store(id, ch)
		direct := isShortUUID(id) && (k+srcIdx/2)%4 != 0
		at := time.Now().UnixMicro()
		ok, err := q.PublishScheduleInput(ctx, sess, msg, id, direct)
		if err != nil {
			pending.Delete(id)
			return err
		}
		writeCSV("send,%s,%d,%s,%t,%t,%d", id, at, kind, direct, ok, srcIdx)
		select {
		case <-ch:
		case <-time.After(deliveryWait):
			return fmt.Errorf("delivery timeout id=%s kind=%s direct=%t", id, kind, ok)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
