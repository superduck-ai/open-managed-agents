package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"syscall"
	"time"
)

const sseProfile = "sse-recovery"

type sseEvidence struct {
	FromPID, ToPID                            int
	Cursor, ClientCursor                      string
	ClientAfter                               int
	CatchUpMS                                 int64
	Live, Before, Replay, After, ClientReplay int
	Disconnected                              bool
}

func (p *sseEvidence) valid() bool {
	return p != nil && p.FromPID > 0 && p.ToPID > 0 && p.FromPID != p.ToPID && p.Disconnected && p.Cursor != "" && p.CatchUpMS >= 0 && p.Before > 0 && p.Replay > 0 && p.After > 0 && p.Live == p.Before+p.Replay+p.After && p.ClientCursor != "" && p.ClientCursor != p.Cursor && p.ClientReplay > 0 && p.ClientReplay == p.Before-1 && p.ClientAfter == p.Live-p.Before
}

func (s *stack) configurePeer(settings map[string]any) error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	if err = l.Close(); err != nil {
		return err
	}
	s.peerURL = "http://" + addr
	peer := maps.Clone(settings)
	peer["server"] = map[string]string{"addr": addr}
	return writeJSON(s.configPath("peer"), peer)
}

type sseWatch struct {
	proof                              sseEvidence
	path, anchor                       string
	live, peer, resumed, client, retry *sseFeed
	disconnect                         context.CancelFunc
}

type sseFeed struct {
	frames  chan sseFrame
	pending map[string]bool
	seen    map[string]bool
	events  []event
}
type sseFrame struct {
	e   event
	at  time.Time
	err error
}

func (a *api) openFeed(ctx context.Context, path, cursor string) (*sseFeed, error) {
	r, err := a.request(ctx, path+"/events/stream", cursor, nil)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") {
		r.Body.Close()
		return nil, errors.New("missing SSE response")
	}
	f := &sseFeed{frames: make(chan sseFrame, 128), pending: map[string]bool{}, seen: map[string]bool{cursor: true}}
	go func() {
		defer r.Body.Close()
		defer close(f.frames)
		err := scanSSE(r.Body, func(e event) error {
			select {
			case f.frames <- sseFrame{e: e, at: time.Now()}:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		select {
		case f.frames <- sseFrame{err: err}:
		case <-ctx.Done():
		}
	}()
	return f, nil
}

func scanSSE(body io.Reader, accept func(event) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(nil, 4<<20)
	var id, kind, data string
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if data == "" {
				continue
			}
			var e event
			if err := json.Unmarshal([]byte(data), &e); err != nil {
				return err
			}
			if id == "" || id != e.ID || kind == "" || kind != e.Type || kind == "event_start" || kind == "event_delta" {
				return errors.New("invalid SSE envelope")
			}
			if err := accept(e); err != nil {
				return err
			}
			id, kind, data = "", "", ""
			continue
		}
		key, v, _ := strings.Cut(line, ":")
		v = strings.TrimPrefix(v, " ")
		switch key {
		case "id":
			id = v
		case "event":
			kind = v
		case "data":
			data = v
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

func (f *sseFeed) record(e event) error {
	if f.seen[e.ID] {
		return fmt.Errorf("duplicate SSE %s %s", e.Type, e.ID)
	}
	if e.Type == "user.message" && e.Processed == nil {
		if f.pending[e.ID] {
			return errors.New("duplicate pending input")
		}
		f.pending[e.ID] = true
		return nil
	}
	delete(f.pending, e.ID)
	f.seen[e.ID] = true
	f.events = append(f.events, e)
	return nil
}

func (f *sseFeed) until(ctx context.Context, id string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return time.Time{}, fmt.Errorf("waiting for SSE %s after %d events: %w", id, len(f.events), ctx.Err())
		case frame, ok := <-f.frames:
			if !ok || frame.err != nil {
				return time.Time{}, errors.Join(errors.New("unexpected SSE disconnect"), frame.err)
			}
			if err := f.record(frame.e); err != nil {
				return time.Time{}, err
			}
			if frame.e.ID == id {
				return frame.at, nil
			}
		}
	}
}

func (f *sseFeed) untilType(ctx context.Context, kind string, limit time.Duration) (event, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return event{}, fmt.Errorf("waiting for SSE type %s after %d events: %w", kind, len(f.events), ctx.Err())
		case frame, ok := <-f.frames:
			if !ok || frame.err != nil {
				return event{}, errors.Join(errors.New("unexpected SSE disconnect"), frame.err)
			}
			if err := f.record(frame.e); err != nil {
				return event{}, err
			}
			if frame.e.Type == kind {
				return frame.e, nil
			}
		}
	}
}

func (f *sseFeed) untilIdle(ctx context.Context, limit time.Duration) (event, error) {
	return f.untilType(ctx, "session.status_idle", limit)
}

func (f *sseFeed) drainUntilDisconnect(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("expected SSE disconnect after %d events: %w", len(f.events), ctx.Err())
		case frame, ok := <-f.frames:
			if !ok {
				return nil
			}
			if frame.err != nil {
				if errors.Is(frame.err, io.ErrUnexpectedEOF) || errors.Is(frame.err, io.EOF) || errors.Is(frame.err, syscall.ECONNRESET) || errors.Is(frame.err, net.ErrClosed) {
					return nil
				}
				return fmt.Errorf("unexpected SSE disconnect error: %w", frame.err)
			}
			if err := f.record(frame.e); err != nil {
				return err
			}
		}
	}
}

func (b *bench) watchSession(ctx context.Context, path string) (*sseWatch, error) {
	if err := b.start(ctx, "peer"); err != nil {
		return nil, err
	}
	history, err := b.eventHistory(ctx, path)
	if err != nil || len(history) == 0 || history[len(history)-1].Type != "session.status_idle" {
		return nil, errors.Join(err, errors.New("missing SSE anchor"))
	}
	w := &sseWatch{path: path, anchor: history[len(history)-1].ID}
	for pid, p := range b.children {
		switch p.name {
		case "peer":
			w.proof.FromPID = pid
		case "server":
			w.proof.ToPID = pid
		}
	}
	peer := b.api
	peer.base = b.peerURL
	w.live, err = b.openFeed(ctx, path, w.anchor)
	if err == nil {
		w.peer, err = peer.openFeed(ctx, path, w.anchor)
	}
	if err != nil {
		return nil, err
	}
	clientCtx, disconnect := context.WithCancel(ctx)
	w.disconnect = disconnect
	w.client, err = b.openFeed(clientCtx, path, w.anchor)
	if err != nil {
		disconnect()
		return nil, err
	}
	return w, nil
}

func (w *sseWatch) detach(ctx context.Context) error {
	defer w.disconnect()
	select {
	case frame := <-w.client.frames:
		if frame.err != nil || frame.e.Type != "session.status_running" {
			return fmt.Errorf("unexpected first SSE event %s: %v", frame.e.Type, frame.err)
		}
		w.proof.ClientCursor = frame.e.ID
		return w.client.record(frame.e)
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("no running event before disconnect")
	}
}

func (w *sseWatch) failover(ctx context.Context, b *bench, at time.Time, ids []string) error {
	p := &w.proof
	p.Cursor = ids[len(ids)-1]
	observed, err := w.live.until(ctx, p.Cursor)
	if err != nil {
		return err
	}
	p.CatchUpMS = observed.Sub(at).Milliseconds()
	if _, err = w.peer.until(ctx, p.Cursor); err != nil {
		return err
	}
	p.Before = len(w.peer.events)
	proc := b.children[p.FromPID]
	if proc == nil || proc.name != "peer" {
		return errors.New("missing peer API")
	}
	if err = proc.stop(); err != nil {
		return err
	}
	delete(b.children, p.FromPID)
	select {
	case frame := <-w.peer.frames:
		if !errors.Is(frame.err, io.ErrUnexpectedEOF) && !errors.Is(frame.err, io.EOF) {
			return fmt.Errorf("expected peer disconnect: %v", frame.err)
		}
		p.Disconnected = true
		w.retry, err = b.openFeed(ctx, w.path, p.ClientCursor)
		if err != nil {
			return err
		}
		if _, err = w.retry.until(ctx, p.Cursor); err != nil {
			return err
		}
		p.ClientReplay = len(w.retry.events)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return errors.New("peer SSE still open")
	}
}

func (w *sseWatch) resume(ctx context.Context, b *bench) error {
	history, err := b.eventHistory(ctx, w.path)
	if err != nil || len(history) == 0 || history[len(history)-1].Type != "session.status_idle" {
		return errors.Join(err, errors.New("missing takeover idle"))
	}
	w.resumed, err = b.openFeed(ctx, w.path, w.proof.Cursor)
	if err != nil {
		return err
	}
	if _, err = w.resumed.until(ctx, history[len(history)-1].ID); err != nil {
		return err
	}
	w.proof.Replay = len(w.resumed.events)
	return nil
}

func matchSSE(got, want []event) error {
	if len(got) != len(want) {
		return fmt.Errorf("SSE length %d, want %d", len(got), len(want))
	}
	for i, e := range got {
		if e.ID != want[i].ID || e.Type != want[i].Type || !slices.Equal(e.Content, want[i].Content) {
			return fmt.Errorf("SSE mismatch at %d: %s %s want %s %s", i, e.Type, e.ID, want[i].Type, want[i].ID)
		}
	}
	return nil
}

func (w *sseWatch) verify(ctx context.Context, b *bench) error {
	history, err := b.eventHistory(ctx, w.path)
	if err != nil {
		return err
	}
	anchor := slices.IndexFunc(history, func(e event) bool { return e.ID == w.anchor })
	if anchor < 0 || anchor+2 >= len(history) {
		return errors.New("invalid SSE suffix")
	}
	want := history[anchor+1:]
	last := want[len(want)-1].ID
	for _, f := range []*sseFeed{w.live, w.resumed, w.retry} {
		if _, err = f.until(ctx, last); err != nil {
			return err
		}
		if len(f.pending) > 0 {
			return errors.New("missing processed input")
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.live.frames:
		return errors.New("unexpected live frame or disconnect after idle")
	case <-w.resumed.frames:
		return errors.New("unexpected failover frame or disconnect after idle")
	case <-w.retry.frames:
		return errors.New("unexpected replay frame or disconnect after idle")
	case <-time.After(3500 * time.Millisecond):
	}
	w.proof.Live = len(w.live.events)
	w.proof.After = len(w.resumed.events) - w.proof.Replay
	w.proof.ClientAfter = len(w.retry.events) - w.proof.ClientReplay
	b.sim.log.add("observations", w.proof.Cursor, w.proof)
	return errors.Join(matchSSE(w.live.events, want), matchSSE(slices.Concat(w.peer.events, w.resumed.events), want), matchSSE(slices.Concat(w.client.events, w.retry.events), want))
}
