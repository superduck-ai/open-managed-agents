package db

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestHarnessCancelTransport(t *testing.T) {
	cfg, err := harnessWorkerPoolConfig("postgres://localhost/test", 1)
	if err != nil {
		t.Fatal(err)
	}
	conn := cfg.ConnConfig
	rejected := errors.New("initialization failed")
	conn.Config.AfterConnect = func(context.Context, *pgconn.PgConn) error { return rejected }
	var deadline time.Time
	conn.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		deadline, _ = ctx.Deadline()
		a, b := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		return a, nil
	}
	ctx := context.Background()
	if err := cfg.BeforeConnect(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if err := conn.Config.AfterConnect(ctx, nil); err == nil {
		t.Fatal("lost initialization error")
	}
	if _, err := conn.DialFunc(ctx, "tcp", ""); err != nil || !deadline.IsZero() {
		t.Fatalf("initial dial got cancellation budget: %v %v", deadline, err)
	}
	rejected = nil
	if err := conn.Config.AfterConnect(ctx, nil); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c, err := conn.DialFunc(ctx, "tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	if deadline.Before(start) || deadline.After(time.Now().Add(cancelRequestTimeout)) {
		t.Fatalf("unexpected cancel deadline: %v", deadline)
	}
	done := make(chan error, 1)
	go func() { _, err := c.Read(make([]byte, 1)); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unbounded cancel response")
	}
	shorter, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	want, _ := shorter.Deadline()
	if _, err := conn.DialFunc(shorter, "tcp", ""); err != nil || !deadline.Equal(want) {
		t.Fatalf("caller deadline lost: %v %v", deadline, err)
	}
}
