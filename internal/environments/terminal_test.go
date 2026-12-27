package environments

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

type terminalTestProvider struct {
	mu         sync.Mutex
	created    []e2bruntime.Resolution
	killed     chan string
	commands   []string
	commandErr error
	result     e2bruntime.CommandResult
	onCommand  func(e2bruntime.CommandRequest) (e2bruntime.CommandResult, error)
}

func newTerminalTestProvider() *terminalTestProvider {
	return &terminalTestProvider{killed: make(chan string, 4)}
}

func (*terminalTestProvider) SetTimeout(context.Context, string, time.Duration) error { return nil }

func (p *terminalTestProvider) Create(_ context.Context, _ db.Environment, _ *db.EnvironmentWork, resolution e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.created = append(p.created, resolution)
	return e2bruntime.Sandbox{ID: "sbx-terminal"}, nil
}

func (p *terminalTestProvider) Kill(_ context.Context, sandboxID string) error {
	p.killed <- sandboxID
	return nil
}

func (*terminalTestProvider) Resolve(env db.Environment, _ *db.EnvironmentWork) (e2bruntime.Resolution, error) {
	template := env.ResolvedTemplate
	if template == "" {
		template = "base"
	}
	return e2bruntime.Resolution{Template: template, Metadata: map[string]string{}, Envs: map[string]string{}}, nil
}

func (*terminalTestProvider) WriteFile(context.Context, string, string, []byte) error { return nil }

func (*terminalTestProvider) WriteFileFrom(context.Context, string, string, io.Reader) error {
	return nil
}

func (*terminalTestProvider) FileExists(context.Context, string, string) (bool, error) {
	return false, nil
}

func (p *terminalTestProvider) RunCommand(_ context.Context, _ string, request e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	p.mu.Lock()
	p.commands = append(p.commands, request.Command)
	hook := p.onCommand
	result := p.result
	commandErr := p.commandErr
	p.mu.Unlock()
	if hook != nil {
		return hook(request)
	}
	return result, commandErr
}

func (*terminalTestProvider) StartBackgroundCommand(context.Context, string, string, []byte) error {
	return errors.New("terminal must not start background commands")
}

type terminalTestPTY struct {
	request e2bruntime.PTYRequest
	input   chan string
	resized chan [2]uint32
	exit    chan int
	closed  chan struct{}
	once    sync.Once
}

func (p *terminalTestPTY) OpenPTY(_ context.Context, _ string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
	p.request = request
	request.OnData([]byte("$ "))
	return p, nil
}

func (p *terminalTestPTY) Write(_ context.Context, data []byte) error {
	p.input <- string(data)
	return nil
}

func (p *terminalTestPTY) Resize(_ context.Context, cols, rows uint32) error {
	p.resized <- [2]uint32{cols, rows}
	return nil
}

func (p *terminalTestPTY) Wait() (int, error) {
	select {
	case code := <-p.exit:
		return code, nil
	case <-p.closed:
		return -1, errors.New("closed")
	}
}

func (p *terminalTestPTY) Close() { p.once.Do(func() { close(p.closed) }) }

func newTerminalTestPTY() *terminalTestPTY {
	return &terminalTestPTY{input: make(chan string, 4), resized: make(chan [2]uint32, 4), exit: make(chan int, 1), closed: make(chan struct{})}
}

type terminalTestOptions struct {
	idle, max time.Duration
	parent    context.Context
	mode      string
}

func startTerminalTest(t *testing.T, provider *terminalTestProvider, pty *terminalTestPTY, env db.Environment, idle time.Duration) *websocket.Conn {
	return startTerminalTestWith(t, provider, pty, env, terminalTestOptions{idle: idle})
}

func startTerminalTestWith(t *testing.T, provider *terminalTestProvider, pty *terminalTestPTY, env db.Environment, options terminalTestOptions) *websocket.Conn {
	t.Helper()
	if options.max == 0 {
		options.max = time.Hour
	}
	if options.parent == nil {
		options.parent = context.Background()
	}
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{Enabled: true, IdleTimeout: options.idle, MaxDuration: options.max, MaxPerUser: 1}}
	runner := &Runner{provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	terminals := NewTerminals(runner, pty, cfg, nil)
	mode := options.mode
	if mode == "" {
		mode = terminalModeTemplate
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		terminals.serve(options.parent, conn, terminalSessionSpec{mode: mode, env: env}, terminalSizeFromQuery(r.URL.Query()))
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"?cols=120&rows=40", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readTerminalUntilExit(t *testing.T, conn *websocket.Conn) (string, int, []terminalControl) {
	t.Helper()
	var output strings.Builder
	var statuses []terminalControl
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read before exit: %v; output %q", err, output.String())
		}
		if kind == websocket.BinaryMessage {
			output.Write(data)
			continue
		}
		var control terminalControl
		if json.Unmarshal(data, &control) == nil {
			if control.Type == "status" {
				statuses = append(statuses, control)
				continue
			}
			if control.Type == "exit" && control.Code != nil {
				return output.String(), *control.Code, statuses
			}
		}
	}
}

func readTerminalUntil(t *testing.T, conn *websocket.Conn, text string) []terminalControl {
	t.Helper()
	var output strings.Builder
	var statuses []terminalControl
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !strings.Contains(output.String(), text) {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for %q: %v; output %q", text, err, output.String())
		}
		if kind == websocket.TextMessage {
			var control terminalControl
			if json.Unmarshal(data, &control) == nil && control.Type == "status" {
				statuses = append(statuses, control)
			}
			continue
		}
		output.Write(data)
	}
	return statuses
}

func expectTerminalKill(t *testing.T, provider *terminalTestProvider) {
	t.Helper()
	select {
	case id := <-provider.killed:
		if id != "sbx-terminal" {
			t.Fatalf("killed %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("terminal sandbox was not killed")
	}
}

func TestTerminalOriginMustMatchHostOrConsole(t *testing.T) {
	terminals := NewTerminals(&Runner{}, nil, config.Config{Auth: config.AuthConfig{ConsoleURL: "https://console.example.com/app"}}, nil)
	for _, tc := range []struct {
		origin, host string
		allowed      bool
	}{
		{"", "api.example.com", false},
		{"null", "api.example.com", false},
		{"https://evil.example.net", "api.example.com", false},
		{"https://api.example.com.evil.net", "api.example.com", false},
		{"https://api.example.com", "api.example.com", true},
		{"https://console.example.com", "127.0.0.1:38080", true},
		{"HTTPS://Console.Example.com:443", "127.0.0.1:38080", true},
		{"custom://api.example.com", "api.example.com", false},
		{"https://user@api.example.com", "api.example.com", false},
		{"https://API.example.com:443", "api.example.com", true},
		{"http://api.example.com:80", "API.example.com", true},
		{"http://api.example.com:8080", "api.example.com", false},
	} {
		request := httptest.NewRequest(http.MethodGet, "/terminal", nil)
		request.Host = tc.host
		if tc.origin != "" {
			request.Header.Set("Origin", tc.origin)
		}
		if got := TerminalOriginAllowed(request, terminals.console); got != tc.allowed {
			t.Fatalf("origin %q host %q allowed = %v", tc.origin, tc.host, got)
		}
	}
}

func TestTerminalConcurrencyIsLimitedPerUser(t *testing.T) {
	terminals := NewTerminals(&Runner{}, nil, config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{MaxPerUser: 2}}, nil)
	owner := terminalOwner(auth.Principal{UserUUID: "user-1", WorkspaceUUID: "ws"})
	slot := func(user, env string) (func(), error) {
		release, _, err := terminals.acquireSession(context.Background(), terminalSlotKey{owner: user, workspaceUUID: "ws", environmentID: env}, &terminalSession{cancel: func(error) {}, done: make(chan struct{})}, terminalModeTemplate, false)
		return release, err
	}
	first, err := slot(owner, "env-1")
	if err != nil {
		t.Fatalf("first terminal rejected: %v", err)
	}
	if _, err := slot(owner, "env-2"); err != nil {
		t.Fatalf("second terminal rejected: %v", err)
	}
	if _, err := slot(owner, "env-3"); err != errTerminalLimit {
		t.Fatalf("third terminal err = %v, want %v", err, errTerminalLimit)
	}
	if _, err := slot(terminalOwner(auth.Principal{UserUUID: "user-2"}), "env-1"); err != nil {
		t.Fatalf("another user's terminal rejected: %v", err)
	}
	first()
	first()
	if _, err := slot(owner, "env-3"); err != nil {
		t.Fatalf("released slot not reusable: %v", err)
	}
	if _, err := slot(owner, "env-4"); err != errTerminalLimit {
		t.Fatalf("double release freed two slots: err = %v", err)
	}
}

func TestTerminalPreparationFailureIsShownAndSandboxKilled(t *testing.T) {
	provider := newTerminalTestProvider()
	provider.result = e2bruntime.CommandResult{ExitCode: 1, Stdout: []byte(`{"version":1,"status":"failed","duration_ms":5,"error":{"code":"install_failed","message":"pip exploded"}}`)}
	env := db.Environment{ExternalID: "env_terminal", Config: json.RawMessage(`{"type":"cloud","packages":{"type":"packages","pip":["numpy"]}}`)}
	conn := startTerminalTest(t, provider, newTerminalTestPTY(), env, time.Minute)
	output, code, statuses := readTerminalUntilExit(t, conn)
	phases := make([]string, len(statuses))
	for i, status := range statuses {
		phases[i] = status.Phase
	}
	if code != -1 || strings.Join(phases, ",") != "creating,configuring,installing" || !strings.Contains(output, "\x1b[31m") {
		t.Fatalf("code %d phases %v output %q", code, phases, output)
	}
	expectTerminalKill(t, provider)
}

func TestTerminalIdleTimeoutClosesAndKillsSandbox(t *testing.T) {
	provider := newTerminalTestProvider()
	conn := startTerminalTest(t, provider, newTerminalTestPTY(), db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}, 50*time.Millisecond)
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != -1 || !strings.Contains(output, errTerminalIdle.Error()) {
		t.Fatalf("code %d output %q", code, output)
	}
	expectTerminalKill(t, provider)
}

func TestTerminalDisconnectKillsSandbox(t *testing.T) {
	provider := newTerminalTestProvider()
	conn := startTerminalTest(t, provider, newTerminalTestPTY(), db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}, time.Minute)
	readTerminalUntil(t, conn, "$ ")
	_ = conn.Close()
	expectTerminalKill(t, provider)
}

type blockingTerminalProvider struct {
	*terminalTestProvider
	created chan struct{}
}

func (p *blockingTerminalProvider) Create(ctx context.Context, env db.Environment, work *db.EnvironmentWork, resolution e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	close(p.created)
	<-ctx.Done()
	return e2bruntime.Sandbox{}, ctx.Err()
}

func TestTerminalDisconnectDuringPreparationCancelsIt(t *testing.T) {
	provider := &blockingTerminalProvider{terminalTestProvider: newTerminalTestProvider(), created: make(chan struct{})}
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{Enabled: true, IdleTimeout: time.Minute, MaxDuration: time.Hour, MaxPerUser: 1}}
	terminals := NewTerminals(&Runner{provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}, newTerminalTestPTY(), cfg, nil)
	served := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		terminals.serve(context.WithoutCancel(r.Context()), conn, terminalSessionSpec{mode: terminalModeTemplate, env: db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}}, terminalSize{80, 24})
		close(served)
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	<-provider.created
	_ = conn.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("preparation kept running after the browser disconnected")
	}
}

func TestTerminalRelaysInputResizeAndExit(t *testing.T) {
	provider := newTerminalTestProvider()
	pty := newTerminalTestPTY()
	current := int64(7)
	env := db.Environment{Config: json.RawMessage(`{"type":"cloud","packages":{"type":"packages","pip":["numpy"]},"environment":{"MODE":"debug"}}`), BuildJobID: &current, ResolvedBuildJobID: &current, ResolvedTemplate: "tpl-built"}
	conn := startTerminalTest(t, provider, pty, env, time.Minute)
	statuses := readTerminalUntil(t, conn, "$ ")
	if len(statuses) == 0 || statuses[0].Phase != "creating" || statuses[0].Template != "tpl-built" || statuses[0].TemplateSource != "current" {
		t.Fatalf("statuses %+v", statuses)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("java -version\r")); err != nil {
		t.Fatal(err)
	}
	if got := <-pty.input; got != "java -version\r" {
		t.Fatalf("input %q", got)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":100,"rows":30}`)); err != nil {
		t.Fatal(err)
	}
	if got := <-pty.resized; got != [2]uint32{100, 30} {
		t.Fatalf("resize %v", got)
	}
	pty.exit <- 3
	if _, code, tail := readTerminalUntilExit(t, conn); code != 3 || (len(tail) > 0 && tail[len(tail)-1].Phase != "ready") {
		t.Fatalf("exit code %d tail %+v", code, tail)
	}
	expectTerminalKill(t, provider)
	resolution := provider.created[0]
	if resolution.Template != "tpl-built" || !resolution.KillOnTimeout || resolution.Timeout != time.Hour || resolution.Metadata["oma_purpose"] != "terminal" || resolution.Envs["MODE"] != "debug" {
		t.Fatalf("resolution %+v", resolution)
	}
	if pty.request.Cols != 120 || pty.request.Rows != 40 || pty.request.Timeout != time.Hour || pty.request.Envs["MODE"] != "debug" {
		t.Fatalf("pty request %+v", pty.request)
	}
	for _, command := range provider.commands {
		if strings.Contains(command, packageProvisionArgs) {
			t.Fatal("prebuilt template must not reinstall packages")
		}
	}
}

func TestTerminalSizeDefaultsInvalidValues(t *testing.T) {
	for raw, want := range map[string]terminalSize{
		"":                     {80, 24},
		"cols=0&rows=-1":       {80, 24},
		"cols=132&rows=50":     {132, 50},
		"cols=999999&rows=abc": {80, 24},
	} {
		query, _ := url.ParseQuery(raw)
		if got := terminalSizeFromQuery(query); got != want {
			t.Fatalf("%q = %+v", raw, got)
		}
	}
}

func TestTerminalOriginMustMatchTheRequestScheme(t *testing.T) {
	for _, tc := range []struct {
		origin, forwarded string
		allowed           bool
	}{
		{"http://api.example.com", "https", false},
		{"https://api.example.com", "http", false},
		{"https://api.example.com", "https, http", true},
		{"https://api.example.com", "", true},
	} {
		request := httptest.NewRequest(http.MethodGet, "/terminal", nil)
		request.Host = "api.example.com"
		request.Header.Set("Origin", tc.origin)
		if tc.forwarded != "" {
			request.Header.Set("X-Forwarded-Proto", tc.forwarded)
		}
		if got := TerminalOriginAllowed(request, ""); got != tc.allowed {
			t.Fatalf("origin %q forwarded %q allowed = %v", tc.origin, tc.forwarded, got)
		}
	}
}

func TestTerminalHandshakeRecognizesOnlyTerminalUpgrades(t *testing.T) {
	path := "/api/console/organizations/org/workspaces/ws/environments/env_1/terminal"
	for _, tc := range []struct {
		path, origin  string
		upgrade, want bool
	}{
		{path, "https://evil.example.net", true, false},
		{path, "https://api.example.com", false, false},
		{"/api/console/organizations/org/workspaces/ws/environments/options", "https://api.example.com", true, false},
		{path, "https://api.example.com", true, true},
	} {
		request := httptest.NewRequest(http.MethodGet, tc.path, nil)
		request.Host = "api.example.com"
		request.Header.Set("Origin", tc.origin)
		if tc.upgrade {
			request.Header.Set("Connection", "Upgrade")
			request.Header.Set("Upgrade", "websocket")
		}
		if got := IsTerminalHandshake(request, ""); got != tc.want {
			t.Fatalf("%s origin %q upgrade %v = %v", tc.path, tc.origin, tc.upgrade, got)
		}
	}
}

func TestTerminalMaxDurationDeliversNoticeAndExit(t *testing.T) {
	provider := newTerminalTestProvider()
	conn := startTerminalTestWith(t, provider, newTerminalTestPTY(), db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}, terminalTestOptions{idle: time.Minute, max: 300 * time.Millisecond})
	output, code, statuses := readTerminalUntilExit(t, conn)
	if code != -1 || !strings.Contains(output, errTerminalMaxDuration.Error()) || len(statuses) == 0 || statuses[len(statuses)-1].Phase != "ready" {
		t.Fatalf("code %d statuses %+v output %q", code, statuses, output)
	}
	expectTerminalKill(t, provider)
}

func TestTerminalServerShutdownDeliversNoticeAndKillsSandbox(t *testing.T) {
	provider := newTerminalTestProvider()
	parent, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	conn := startTerminalTestWith(t, provider, newTerminalTestPTY(), db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}, terminalTestOptions{idle: time.Minute, parent: parent})
	readTerminalUntil(t, conn, "$ ")
	shutdown()
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != -1 || !strings.Contains(output, errTerminalShutdown.Error()) {
		t.Fatalf("code %d output %q", code, output)
	}
	expectTerminalKill(t, provider)
}

type floodingTerminalPTY struct {
	*terminalTestPTY
}

func (p *floodingTerminalPTY) OpenPTY(_ context.Context, _ string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
	chunk := []byte(strings.Repeat("y\n", 512<<10))
	go func() {
		for range terminalMaxOutput/len(chunk) + 2 {
			request.OnData(chunk)
		}
	}()
	return p, nil
}

func TestTerminalOutputLimitEndsTheSession(t *testing.T) {
	provider := newTerminalTestProvider()
	conn := startTerminalTestWithOpener(t, provider, &floodingTerminalPTY{newTerminalTestPTY()})
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != -1 || !strings.Contains(output, errTerminalOutputLimit.Error()) || len(output) > terminalMaxOutput+(1<<20)+4096 {
		t.Fatalf("code %d output %d bytes", code, len(output))
	}
	expectTerminalKill(t, provider)
}

func startTerminalTestWithOpener(t *testing.T, provider *terminalTestProvider, opener terminalPTYOpener) *websocket.Conn {
	t.Helper()
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{Enabled: true, IdleTimeout: time.Minute, MaxDuration: time.Hour, MaxPerUser: 1}}
	terminals := NewTerminals(&Runner{provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}, opener, cfg, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		terminals.serve(context.Background(), conn, terminalSessionSpec{mode: terminalModeTemplate, env: db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}}, terminalSize{80, 24})
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestTerminalRejectionIsShownAfterUpgrade(t *testing.T) {
	terminals := NewTerminals(&Runner{}, nil, config.Config{}, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err == nil {
			terminals.reject(conn, errTerminalLimit)
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != -1 || !strings.Contains(output, errTerminalLimit.Error()) {
		t.Fatalf("code %d output %q", code, output)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("expected a normal close, got %v", err)
	}
}

func TestTerminalSendNeverBlocksAfterTheWriterFails(t *testing.T) {
	lost := make(chan error, 1)
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn := <-accepted
	out := newTerminalConnection(conn, terminalSize{Cols: 80, Rows: 24}, func(cause error) {
		select {
		case lost <- cause:
		default:
		}
	})
	_ = conn.UnderlyingConn().Close()
	sent := make(chan struct{})
	go func() {
		for range 1000 {
			out.send(websocket.BinaryMessage, []byte("x"))
		}
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("send blocked after the writer stopped")
	}
	if cause := <-lost; cause != errTerminalConnectionLost {
		t.Fatalf("lost cause %v", cause)
	}
	out.finish()
}

func TestTerminalEndingsDoNotLeakGoroutines(t *testing.T) {
	settle := func() int {
		deadline := time.Now().Add(5 * time.Second)
		count := runtime.NumGoroutine()
		for time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
			next := runtime.NumGoroutine()
			if next == count {
				return next
			}
			count = next
		}
		return count
	}
	run := func(options terminalTestOptions, end func(*testing.T, *websocket.Conn)) {
		t.Run("session", func(t *testing.T) {
			provider := newTerminalTestProvider()
			conn := startTerminalTestWith(t, provider, newTerminalTestPTY(), db.Environment{Config: json.RawMessage(`{"type":"cloud"}`)}, options)
			readTerminalUntil(t, conn, "$ ")
			end(t, conn)
			expectTerminalKill(t, provider)
			_ = conn.Close()
		})
	}
	disconnect := func(_ *testing.T, conn *websocket.Conn) { _ = conn.Close() }
	exit := func(t *testing.T, conn *websocket.Conn) { readTerminalUntilExit(t, conn) }
	run(terminalTestOptions{idle: time.Minute}, disconnect)
	baseline := settle()
	for range 5 {
		run(terminalTestOptions{idle: time.Minute}, disconnect)
		run(terminalTestOptions{idle: 50 * time.Millisecond}, exit)
		run(terminalTestOptions{idle: time.Minute, max: 200 * time.Millisecond}, exit)
	}
	if after := settle(); after > baseline+3 {
		t.Fatalf("goroutines grew from %d to %d after 15 terminals", baseline, after)
	}
}

func TestTerminalSessionTicketIsolationAndSingleUse(t *testing.T) {
	terminals := NewTerminals(&Runner{}, nil, config.Config{}, nil)
	ticket := terminals.issueTicket("ws-1", "env_1", "user-1", terminalModeLive, true, json.RawMessage(`{"type":"cloud"}`))
	if _, ok := terminals.consumeTicket(ticket, "ws-2", "env_1", "user-1"); ok {
		t.Fatal("ticket consumed from wrong workspace")
	}
	if _, ok := terminals.consumeTicket(ticket, "ws-1", "env_2", "user-1"); ok {
		t.Fatal("ticket consumed for wrong environment")
	}
	if _, ok := terminals.consumeTicket(ticket, "ws-1", "env_1", "user-2"); ok {
		t.Fatal("ticket consumed by wrong user")
	}
	got, ok := terminals.consumeTicket(ticket, "ws-1", "env_1", "user-1")
	if !ok || got.mode != terminalModeLive || !got.fresh || string(got.config) != `{"type":"cloud"}` {
		t.Fatalf("ticket = %+v, ok = %v", got, ok)
	}
	if _, ok := terminals.consumeTicket(ticket, "ws-1", "env_1", "user-1"); ok {
		t.Fatal("ticket reused")
	}
}

func TestTerminalLiveModeStreamsStepsAndOpensShellAfterInitFailure(t *testing.T) {
	provider := newTerminalTestProvider()
	provider.onCommand = func(req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
		if strings.Contains(req.Command, "bad-script") {
			if req.OnStderr != nil {
				req.OnStderr([]byte("script boom\n"))
			}
			return e2bruntime.CommandResult{ExitCode: 2}, nil
		}
		if req.OnStdout != nil {
			req.OnStdout([]byte("step ok\n"))
		}
		return e2bruntime.CommandResult{ExitCode: 0}, nil
	}
	pty := newTerminalTestPTY()
	built := int64(9)
	env := db.Environment{
		ExternalID:         "env_live",
		BuildJobID:         &built,
		ResolvedBuildJobID: &built,
		ResolvedTemplate:   "tpl-old",
		Config: json.RawMessage(`{
			"type":"cloud",
			"runtimes":{"java":"17","maven":"3.8"},
			"packages":{"type":"packages","npm":["cowsay@latest"]},
			"init_script":"bad-script",
			"environment":{"FOO":"bar"}
		}`),
	}
	conn := startTerminalTestWith(t, provider, pty, env, terminalTestOptions{idle: time.Minute, mode: terminalModeLive})
	statuses := readTerminalUntil(t, conn, "$ ")
	if len(statuses) == 0 || statuses[0].Mode != terminalModeLive {
		t.Fatalf("live statuses = %+v", statuses)
	}
	if provider.created[0].Template != "base" {
		t.Fatalf("live mode must start from base template, got %q", provider.created[0].Template)
	}
	if pty.request.Envs["FOO"] != "bar" {
		t.Fatalf("live pty envs = %+v", pty.request.Envs)
	}
	joined := strings.Join(provider.commands, "\n")
	for _, want := range []string{"java=java@temurin-17", "maven=maven@3.8", "npm", "cowsay@latest", "bad-script"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("live commands missing %q:\n%s", want, joined)
		}
	}
	pty.exit <- 0
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != 0 {
		t.Fatalf("exit code %d output %q", code, output)
	}
	expectTerminalKill(t, provider)
}

func TestTerminalReplacesExistingSessionOnSameEnvironment(t *testing.T) {
	provider := newTerminalTestProvider()
	var eventsMu sync.Mutex
	var events []string
	record := func(event string) {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
	}
	var seq int
	baseProvider := &replacingTerminalProvider{terminalTestProvider: provider, record: record, seq: &seq}
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{Enabled: true, IdleTimeout: time.Minute, MaxDuration: time.Hour, MaxPerUser: 1}}
	runner := &Runner{provider: baseProvider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	var ptyMu sync.Mutex
	ptys := []*terminalTestPTY{newTerminalTestPTY(), newTerminalTestPTY()}
	ptyIndex := 0
	opener := terminalPTYOpenerFunc(func(ctx context.Context, sandboxID string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
		ptyMu.Lock()
		current := ptys[ptyIndex]
		ptyIndex++
		ptyMu.Unlock()
		return current.OpenPTY(ctx, sandboxID, request)
	})
	terminals := NewTerminals(runner, opener, cfg, nil)
	env := db.Environment{ExternalID: "env_same", WorkspaceUUID: "ws-1", Config: json.RawMessage(`{"type":"cloud"}`)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		terminals.serve(context.Background(), conn, terminalSessionSpec{owner: "user-1", mode: terminalModeTemplate, env: env}, terminalSize{80, 24})
	}))
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	first, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	readTerminalUntil(t, first, "$ ")

	second, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	readTerminalUntil(t, second, "$ ")
	output, code, _ := readTerminalUntilExit(t, first)
	if code != -1 || !strings.Contains(output, errTerminalReplaced.Error()) {
		t.Fatalf("first terminal exit = %d output = %q", code, output)
	}
	ptys[1].exit <- 0
	if _, code, _ := readTerminalUntilExit(t, second); code != 0 {
		t.Fatalf("second terminal exit = %d", code)
	}
	for _, want := range []string{"sbx-1", "sbx-2"} {
		select {
		case killed := <-provider.killed:
			if killed != want {
				t.Fatalf("killed %q, want %q", killed, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for kill %q", want)
		}
	}
	eventsMu.Lock()
	got := append([]string(nil), events...)
	eventsMu.Unlock()
	if strings.Join(got, ",") != "create:sbx-1,kill:sbx-1,create:sbx-2,kill:sbx-2" {
		t.Fatalf("sandbox lifecycle order = %v, want kill before second create", got)
	}
}

type replacingTerminalProvider struct {
	*terminalTestProvider
	record func(string)
	seq    *int
	mu     sync.Mutex
}

func (p *replacingTerminalProvider) Create(ctx context.Context, env db.Environment, work *db.EnvironmentWork, resolution e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	p.mu.Lock()
	*p.seq++
	id := "sbx-" + strconv.Itoa(*p.seq)
	p.mu.Unlock()
	p.record("create:" + id)
	_, err := p.terminalTestProvider.Create(ctx, env, work, resolution)
	return e2bruntime.Sandbox{ID: id}, err
}

func (p *replacingTerminalProvider) Kill(ctx context.Context, sandboxID string) error {
	p.record("kill:" + sandboxID)
	return p.terminalTestProvider.Kill(ctx, sandboxID)
}

type terminalPTYOpenerFunc func(context.Context, string, e2bruntime.PTYRequest) (e2bruntime.PTY, error)

func (f terminalPTYOpenerFunc) OpenPTY(ctx context.Context, sandboxID string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
	return f(ctx, sandboxID, request)
}

func TestTerminalCoalescesResizesAndIgnoresPreAttachInputDuringPreparation(t *testing.T) {
	provider := newTerminalTestProvider()
	entered := make(chan struct{})
	release := make(chan struct{})
	provider.onCommand = func(req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
		if strings.Contains(req.Command, "slow-step") {
			close(entered)
			<-release
		}
		return e2bruntime.CommandResult{ExitCode: 0}, nil
	}
	pty := newTerminalTestPTY()
	env := db.Environment{
		ExternalID: "env_resize_storm",
		Config:     json.RawMessage(`{"type":"cloud","init_script":"slow-step"}`),
	}
	conn := startTerminalTestWith(t, provider, pty, env, terminalTestOptions{idle: time.Minute, mode: terminalModeLive})
	ponged := make(chan struct{}, 1)
	conn.SetPongHandler(func(string) error {
		select {
		case ponged <- struct{}{}:
		default:
		}
		return nil
	})
	<-entered
	for i := range 80 {
		msg, _ := json.Marshal(terminalControl{Type: "resize", terminalSize: terminalSize{Cols: uint32(100 + i), Rows: 45}})
		if err := conn.WriteMessage(websocket.TextMessage, msg); err != nil {
			t.Fatalf("write resize %d: %v", i, err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte("stray")); err != nil {
			t.Fatalf("write binary %d: %v", i, err)
		}
	}
	if err := conn.WriteMessage(websocket.PingMessage, []byte("sync")); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	go func() {
		select {
		case <-ponged:
			close(release)
		case <-time.After(5 * time.Second):
		}
	}()
	readTerminalUntil(t, conn, "$ ")
	if pty.request.Cols != 179 || pty.request.Rows != 45 {
		t.Fatalf("pty opened with %dx%d, want 179x45", pty.request.Cols, pty.request.Rows)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("after\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-pty.input:
		if got != "after\n" {
			t.Fatalf("first pty write = %q, want %q", got, "after\n")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-attach write")
	}
	pty.exit <- 0
	if _, code, _ := readTerminalUntilExit(t, conn); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	expectTerminalKill(t, provider)
}

func TestTerminalRetainsOnDisconnectReattachesAndReaps(t *testing.T) {
	provider := newTerminalTestProvider()
	var timeoutsMu sync.Mutex
	var timeouts []time.Duration
	tracked := &timeoutTrackingProvider{terminalTestProvider: provider, recordTimeout: func(d time.Duration) {
		timeoutsMu.Lock()
		timeouts = append(timeouts, d)
		timeoutsMu.Unlock()
	}}
	var ptyMu sync.Mutex
	ptys := []*terminalTestPTY{newTerminalTestPTY(), newTerminalTestPTY(), newTerminalTestPTY()}
	ptyIdx := 0
	opener := terminalPTYOpenerFunc(func(ctx context.Context, sandboxID string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
		ptyMu.Lock()
		current := ptys[ptyIdx]
		ptyIdx++
		ptyMu.Unlock()
		return current.OpenPTY(ctx, sandboxID, request)
	})
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{
		Enabled:       true,
		IdleTimeout:   time.Minute,
		DetachTimeout: 120 * time.Millisecond,
		MaxDuration:   time.Hour,
		MaxPerUser:    1,
	}}
	runner := &Runner{provider: tracked, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	terminals := NewTerminals(runner, opener, cfg, nil)
	defer terminals.Shutdown()
	env := db.Environment{ExternalID: "env_retain", WorkspaceUUID: "ws-1", Config: json.RawMessage(`{"type":"cloud","init_script":"echo hi"}`)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		fresh := r.URL.Query().Get("fresh") == "true"
		terminals.serve(context.Background(), conn, terminalSessionSpec{owner: "user-1", mode: terminalModeLive, fresh: fresh, env: env}, terminalSize{80, 24})
	}))
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	first, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	readTerminalUntil(t, first, "$ ")
	if len(provider.created) != 1 {
		t.Fatalf("created = %d, want 1", len(provider.created))
	}
	initialCommands := len(provider.commands)
	_ = first.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		status := terminals.SessionStatus("user-1", "ws-1", "env_retain", env.Config)
		if status.Active && !status.Attached && status.SandboxID == "sbx-terminal" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected retained detached status, got %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := terminals.acquireSession(context.Background(), terminalSlotKey{owner: "user-1", workspaceUUID: "ws-1", environmentID: "env_other"}, &terminalSession{cancel: func(error) {}, done: make(chan struct{})}, terminalModeLive, false); err != errTerminalLimit {
		t.Fatalf("retained sandbox must still count toward MaxPerUser, got %v", err)
	}

	second, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	statuses := readTerminalUntil(t, second, "$ ")
	if len(provider.created) != 1 || len(provider.commands) != initialCommands {
		t.Fatalf("reattach must reuse sandbox without rerunning setup: created=%d commands=%d want %d", len(provider.created), len(provider.commands), initialCommands)
	}
	reattached := false
	for _, st := range statuses {
		if st.Reattached {
			reattached = true
		}
	}
	if !reattached {
		t.Fatalf("expected reattached status frame, got %+v", statuses)
	}
	_ = second.Close()
	expectTerminalKill(t, provider)
	if status := terminals.SessionStatus("user-1", "ws-1", "env_retain", env.Config); status.Active {
		t.Fatalf("expected inactive after detach timeout reap, got %+v", status)
	}
	timeoutsMu.Lock()
	gotTimeouts := append([]time.Duration(nil), timeouts...)
	timeoutsMu.Unlock()
	if len(gotTimeouts) < 2 {
		t.Fatalf("expected provider SetTimeout updates on detach and reattach, got %v", gotTimeouts)
	}
}

func TestTerminalStopAndShutdownKillRetainedSandboxesImmediately(t *testing.T) {
	provider := newTerminalTestProvider()
	cfg := config.Config{EnvironmentTerminal: config.EnvironmentTerminalConfig{
		Enabled:       true,
		IdleTimeout:   time.Minute,
		DetachTimeout: 10 * time.Minute,
		MaxDuration:   time.Hour,
		MaxPerUser:    2,
	}}
	runner := &Runner{provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	opener := terminalPTYOpenerFunc(func(ctx context.Context, sandboxID string, request e2bruntime.PTYRequest) (e2bruntime.PTY, error) {
		return newTerminalTestPTY().OpenPTY(ctx, sandboxID, request)
	})
	terminals := NewTerminals(runner, opener, cfg, nil)
	env := db.Environment{ExternalID: "env_stop", WorkspaceUUID: "ws-1", Config: json.RawMessage(`{"type":"cloud"}`)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := terminals.upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		terminals.serve(context.Background(), conn, terminalSessionSpec{owner: "user-1", mode: terminalModeTemplate, env: env}, terminalSize{80, 24})
	}))
	defer server.Close()
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	readTerminalUntil(t, conn, "$ ")
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Active || terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Attached {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for detached retention")
		}
		time.Sleep(10 * time.Millisecond)
	}
	terminals.StopSession("user-1", "ws-1", "env_stop")
	expectTerminalKill(t, provider)
	if terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Active {
		t.Fatal("retained sandbox still active after StopSession")
	}

	second, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	readTerminalUntil(t, second, "$ ")
	_ = second.Close()
	deadline = time.Now().Add(2 * time.Second)
	for !terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Active || terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Attached {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for second detached retention")
		}
		time.Sleep(10 * time.Millisecond)
	}
	terminals.Shutdown()
	expectTerminalKill(t, provider)
	if terminals.SessionStatus("user-1", "ws-1", "env_stop", env.Config).Active {
		t.Fatal("retained sandbox still active after Shutdown")
	}
}

type timeoutTrackingProvider struct {
	*terminalTestProvider
	recordTimeout func(time.Duration)
}

func (p *timeoutTrackingProvider) SetTimeout(ctx context.Context, sandboxID string, timeout time.Duration) error {
	p.recordTimeout(timeout)
	return p.terminalTestProvider.SetTimeout(ctx, sandboxID, timeout)
}

func TestTerminalPrintsEnvironmentSummaryWithoutSecretValues(t *testing.T) {
	provider := newTerminalTestProvider()
	provider.onCommand = func(req e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
		if strings.Contains(req.Command, "oma-summary") {
			return e2bruntime.CommandResult{Stdout: []byte("  java     17.0.21.1      (/opt/oma-runtimes/java/bin/java)  JAVA_HOME=/opt/oma-runtimes/java\n")}, nil
		}
		return e2bruntime.CommandResult{ExitCode: 0}, nil
	}
	pty := newTerminalTestPTY()
	env := db.Environment{
		ExternalID: "env_summary",
		Config: json.RawMessage(`{
			"type":"cloud",
			"runtimes":{"java":"17","maven":"3.8"},
			"packages":{"type":"packages","npm":["a","b"],"pip":["c"]},
			"environment":{"APP_MODE":"uat","API_TOKEN":"super-secret-value"}
		}`),
	}
	conn := startTerminalTestWith(t, provider, pty, env, terminalTestOptions{idle: time.Minute, mode: terminalModeLive})
	pty.exit <- 0
	output, code, _ := readTerminalUntilExit(t, conn)
	if code != 0 {
		t.Fatalf("exit code %d output %q", code, output)
	}
	for _, want := range []string{"Environment summary", "java     17.0.21.1", "packages  npm(2) pip(1)", "env       API_TOKEN, APP_MODE"} {
		if !strings.Contains(output, want) {
			t.Fatalf("summary output missing %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "super-secret-value") {
		t.Fatalf("summary leaked env var value:\n%s", output)
	}
	expectTerminalKill(t, provider)
}
