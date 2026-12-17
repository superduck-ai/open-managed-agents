package main

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestRedisResponseGate(t *testing.T) {
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	link, err := newPartitionLink(server.Addr().String(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer link.close()
	client, err := net.DialTimeout("tcp", link.addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	backend, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err = backend.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{redisBlackhole, redisSlow} {
		gate := link.blockReplies(mode)
		if _, err = client.Write([]byte("PING")); err != nil {
			t.Fatal(err)
		}
		var buf [4]byte
		if _, err = io.ReadFull(backend, buf[:]); err != nil || string(buf[:]) != "PING" {
			t.Fatal(err)
		}
		if _, err = backend.Write([]byte("+PONG\r\n")); err != nil {
			t.Fatal(err)
		}
		if err = redisPong(client, 30*time.Millisecond); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("reply leaked: %v", err)
		}
		if mode == redisBlackhole {
			link.releaseReplies()
		}
		if err = redisPong(client, time.Second); err != nil {
			t.Fatal(err)
		}
		link.releaseReplies()
		if gate.blocks.Load() != 1 {
			t.Fatal("missing proxy evidence")
		}
	}
}
