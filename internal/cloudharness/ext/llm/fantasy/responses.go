package fantasy

import (
	"context"
	"io"
	"net/http"
	"sync"
)

type responseScope struct {
	base   http.RoundTripper
	mu     sync.Mutex
	bodies []*scopedBody
	closed bool
}

type scopedBody struct {
	io.Reader
	closeBody func() error
}

func (b *scopedBody) Close() error {
	return b.closeBody()
}

func scopeResponses(client *http.Client) (*http.Client, func()) {
	if client == nil {
		client = http.DefaultClient
	}
	scoped := *client
	scope := &responseScope{base: scoped.Transport}
	if scope.base == nil {
		scope.base = http.DefaultTransport
	}
	scoped.Transport = scope
	return &scoped, scope.close
}

func (s *responseScope) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	resp, err := s.base.RoundTrip(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil {
		cancel()
		return resp, err
	}
	body := resp.Body
	tracked := &scopedBody{Reader: body, closeBody: sync.OnceValue(func() error {
		cancel()
		return body.Close()
	})}
	resp.Body = tracked
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = tracked.Close()
		return nil, context.Canceled
	}
	s.bodies = append(s.bodies, tracked)
	s.mu.Unlock()
	return resp, nil
}

func (s *responseScope) close() {
	s.mu.Lock()
	s.closed = true
	bodies := s.bodies
	s.bodies = nil
	s.mu.Unlock()
	for _, body := range bodies {
		_ = body.Close()
	}
}
