package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

type affinityHTTPServer struct {
	server   *http.Server
	listener net.Listener
	addr     string
	mu       sync.RWMutex
	entries  map[string]harnessworker.AffinityEntry
}

func startAffinityHTTPServer() (*affinityHTTPServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &affinityHTTPServer{
		listener: ln,
		addr:     "http://" + ln.Addr().String(),
		entries:  make(map[string]harnessworker.AffinityEntry),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/affinity", s.handleAffinity)
	s.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = s.server.Serve(ln)
	}()
	return s, nil
}

func (s *affinityHTTPServer) Close() {
	if s == nil || s.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.server.Shutdown(ctx)
}

func (s *affinityHTTPServer) handleAffinity(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("session")
	if key == "" {
		http.Error(w, "missing session", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.mu.RLock()
		entry, ok := s.entries[key]
		s.mu.RUnlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(entry)
	case http.MethodPut:
		var entry harnessworker.AffinityEntry
		if err := json.NewDecoder(r.Body).Decode(&entry); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.entries[key] = entry
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type httpAffinityStore struct {
	baseURL string
	client  *http.Client
}

func newHTTPAffinityStore(baseURL string) *httpAffinityStore {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 256
	tr.MaxIdleConnsPerHost = 256
	tr.IdleConnTimeout = 90 * time.Second
	return &httpAffinityStore{
		baseURL: baseURL,
		client:  &http.Client{Timeout: 2 * time.Second, Transport: tr},
	}
}

func discardResponseBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func (s *httpAffinityStore) Get(ctx context.Context, sessionUUID string) (harnessworker.AffinityEntry, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/affinity?session="+sessionUUID, nil)
	if err != nil {
		return harnessworker.AffinityEntry{}, false, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return harnessworker.AffinityEntry{}, false, err
	}
	defer discardResponseBody(resp)
	if resp.StatusCode == http.StatusNotFound {
		return harnessworker.AffinityEntry{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return harnessworker.AffinityEntry{}, false, fmt.Errorf("affinity http get status %d", resp.StatusCode)
	}
	var entry harnessworker.AffinityEntry
	if err := json.NewDecoder(resp.Body).Decode(&entry); err != nil {
		return harnessworker.AffinityEntry{}, false, err
	}
	return entry, true, nil
}

func (s *httpAffinityStore) Set(ctx context.Context, sessionUUID string, entry harnessworker.AffinityEntry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.baseURL+"/affinity?session="+sessionUUID, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer discardResponseBody(resp)
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("affinity http put status %d", resp.StatusCode)
	}
	return nil
}

func openAffinityStore(ctx context.Context, redisAddr, httpAddr string) (harnessworker.AffinityStore, func(), error) {
	if redisAddr != "" {
		client := redis.NewClient(&redis.Options{Addr: redisAddr})
		if err := client.Ping(ctx).Err(); err != nil {
			_ = client.Close()
			return nil, nil, err
		}
		return harnessworker.NewRedisAffinityStore(client), func() { _ = client.Close() }, nil
	}
	if httpAddr == "" {
		return nil, nil, errors.New("missing affinity endpoint")
	}
	return newHTTPAffinityStore(httpAddr), func() {}, nil
}
