package fantasy

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type streamTransport func(*http.Request) (*http.Response, error)

func (f streamTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type streamCloser struct {
	io.Reader
	count int
}

func (c *streamCloser) Close() error { c.count++; return nil }

func TestResponseScopeTracksIndividualAttempts(t *testing.T) {
	var attempts []*streamCloser
	original := &http.Client{Transport: streamTransport(func(req *http.Request) (*http.Response, error) {
		body := &streamCloser{Reader: strings.NewReader("ok")}
		attempts = append(attempts, body)
		return &http.Response{StatusCode: http.StatusOK, Body: body, Request: req}, nil
	})}
	client, finish := scopeResponses(original)
	for i := range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://bench.invalid", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			_ = resp.Body.Close()
		}
	}
	if attempts[0].count != 0 || attempts[1].count != 1 {
		t.Fatal("unexpected caller close")
	}
	finish()
	finish()
	if attempts[0].count != 1 || attempts[1].count != 1 {
		t.Fatal("expected one close per attempt")
	}
	if _, ok := original.Transport.(streamTransport); !ok {
		t.Fatal("shared client modified")
	}
}
