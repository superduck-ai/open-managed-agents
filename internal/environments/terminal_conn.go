package environments

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	terminalPingInterval = 30 * time.Second
	terminalPongWait     = 80 * time.Second
	terminalWriteTimeout = 10 * time.Second
	terminalMaxInput     = 64 << 10
)

type terminalControl struct {
	Type string `json:"type"`
	terminalSize
	Code           *int   `json:"code,omitempty"`
	Mode           string `json:"mode,omitempty"`
	Phase          string `json:"phase,omitempty"`
	Template       string `json:"template,omitempty"`
	TemplateSource string `json:"template_source,omitempty"`
	SandboxID      string `json:"sandbox_id,omitempty"`
	Reattached     bool   `json:"reattached,omitempty"`
	ConfigChanged  bool   `json:"config_changed,omitempty"`
}

type terminalFrame struct {
	kind int
	data []byte
}

type terminalMessage struct {
	kind int
	data []byte
}

type terminalConnection struct {
	conn       *websocket.Conn
	frames     chan terminalFrame
	resizes    chan terminalSize
	stop       chan struct{}
	stopOnce   sync.Once
	done       chan struct{}
	lost       context.CancelCauseFunc
	attached   atomic.Bool
	sizeMu     sync.Mutex
	latestSize terminalSize
}

func newTerminalConnection(conn *websocket.Conn, initialSize terminalSize, lost context.CancelCauseFunc) *terminalConnection {
	c := &terminalConnection{
		conn:       conn,
		frames:     make(chan terminalFrame, 64),
		resizes:    make(chan terminalSize, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		lost:       lost,
		latestSize: initialSize,
	}
	go c.writeLoop()
	return c
}

func (c *terminalConnection) currentSize() terminalSize {
	c.sizeMu.Lock()
	defer c.sizeMu.Unlock()
	return c.latestSize
}

func (c *terminalConnection) updateSize(size terminalSize) {
	c.sizeMu.Lock()
	c.latestSize = size
	c.sizeMu.Unlock()
	if !c.attached.Load() {
		return
	}
	select {
	case <-c.resizes:
	default:
	}
	select {
	case c.resizes <- size:
	default:
	}
}

func (c *terminalConnection) setAttached() {
	c.attached.Store(true)
}

func (c *terminalConnection) send(kind int, data []byte) bool {
	select {
	case c.frames <- terminalFrame{kind: kind, data: data}:
		return true
	case <-c.done:
		return false
	}
}

func (c *terminalConnection) print(format string, args ...any) {
	c.send(websocket.BinaryMessage, fmt.Appendf(nil, format+"\r\n", args...))
}

func (c *terminalConnection) notice(err error) {
	c.print("\r\n\x1b[33m%s\x1b[0m", err)
}

func (c *terminalConnection) fail(err error) {
	c.print("\x1b[31m%s\x1b[0m", err)
}

func (c *terminalConnection) exit(code int) {
	control, _ := json.Marshal(terminalControl{Type: "exit", Code: &code})
	c.send(websocket.TextMessage, control)
}

func (c *terminalConnection) status(mode, phase, template, templateSource, sandboxID string) {
	c.statusDetail(terminalControl{
		Type:           "status",
		Mode:           mode,
		Phase:          phase,
		Template:       template,
		TemplateSource: templateSource,
		SandboxID:      sandboxID,
	})
}

func (c *terminalConnection) statusDetail(control terminalControl) {
	control.Type = "status"
	encoded, _ := json.Marshal(control)
	c.send(websocket.TextMessage, encoded)
}

func (c *terminalConnection) finish() {
	c.stopOnce.Do(func() { close(c.stop) })
	<-c.done
	_ = c.conn.Close()
}

func (c *terminalConnection) write(frame terminalFrame) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(terminalWriteTimeout))
	return c.conn.WriteMessage(frame.kind, frame.data)
}

func (c *terminalConnection) writeLoop() {
	defer close(c.done)
	ping := time.NewTicker(terminalPingInterval)
	defer ping.Stop()
	for {
		select {
		case frame := <-c.frames:
			if err := c.write(frame); err != nil {
				c.abort()
				return
			}
		case <-ping.C:
			if err := c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(terminalWriteTimeout)); err != nil {
				c.abort()
				return
			}
		case <-c.stop:
			c.drain()
			return
		}
	}
}

func (c *terminalConnection) abort() {
	c.lost(errTerminalConnectionLost)
	_ = c.conn.Close()
}

func (c *terminalConnection) drain() {
	for {
		select {
		case frame := <-c.frames:
			if c.write(frame) != nil {
				return
			}
		default:
			_ = c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(terminalWriteTimeout))
			return
		}
	}
}

func (c *terminalConnection) readLoop(ctx context.Context, messages chan<- terminalMessage) {
	defer close(messages)
	defer c.lost(errTerminalDisconnected)
	c.conn.SetReadLimit(terminalMaxInput)
	alive := func() error { return c.conn.SetReadDeadline(time.Now().Add(terminalPongWait)) }
	_ = alive()
	c.conn.SetPongHandler(func(string) error { return alive() })
	for {
		kind, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = alive()
		if kind == websocket.TextMessage {
			var control terminalControl
			if json.Unmarshal(data, &control) == nil && control.Type == "resize" && control.Cols > 0 && control.Rows > 0 {
				c.updateSize(control.terminalSize)
			}
			continue
		}
		if !c.attached.Load() {
			continue
		}
		select {
		case messages <- terminalMessage{kind: kind, data: data}:
		case <-ctx.Done():
			return
		}
	}
}

func relayTerminalMessage(ctx context.Context, pty e2bruntime.PTY, message terminalMessage) error {
	if message.kind == websocket.BinaryMessage {
		return pty.Write(ctx, message.data)
	}
	return nil
}
