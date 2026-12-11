package e2bruntime

import (
	"container/list"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/e2b-go-sdk/envd"
)

const (
	defaultSandboxHandleCacheSize = 512
	maxSandboxHandleCacheTTL      = 60 * time.Second
	defaultConnectTimeout         = 30 * time.Second
)

type cachedSandboxHandle struct {
	sandboxID string
	sandbox   *e2b.Sandbox
	expiresAt time.Time
}

type sandboxHandleCache struct {
	mu      sync.Mutex
	maxSize int
	items   map[string]*list.Element
	order   *list.List
}

func (c *sandboxHandleCache) limit() int {
	if c.maxSize > 0 {
		return c.maxSize
	}
	return defaultSandboxHandleCacheSize
}

func (c *sandboxHandleCache) get(sandboxID string, now time.Time) (*e2b.Sandbox, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return nil, false
	}
	elem, ok := c.items[sandboxID]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(cachedSandboxHandle)
	if !now.Before(entry.expiresAt) {
		c.removeElement(elem, entry.sandboxID)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return entry.sandbox, true
}

func (c *sandboxHandleCache) put(sandboxID string, sandbox *e2b.Sandbox, now time.Time, ttl time.Duration) {
	if sandboxID == "" || sandbox == nil || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[string]*list.Element)
		c.order = list.New()
	}
	entry := cachedSandboxHandle{
		sandboxID: sandboxID,
		sandbox:   sandbox,
		expiresAt: now.Add(ttl),
	}
	if elem, ok := c.items[sandboxID]; ok {
		elem.Value = entry
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(entry)
	c.items[sandboxID] = elem
	for c.order.Len() > c.limit() {
		back := c.order.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(cachedSandboxHandle)
		c.removeElement(back, evicted.sandboxID)
	}
}

func (c *sandboxHandleCache) extendTTL(sandboxID string, now time.Time, ttl time.Duration) {
	if sandboxID == "" || ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return
	}
	elem, ok := c.items[sandboxID]
	if !ok {
		return
	}
	entry := elem.Value.(cachedSandboxHandle)
	if !now.Before(entry.expiresAt) {
		c.removeElement(elem, entry.sandboxID)
		return
	}
	entry.expiresAt = now.Add(ttl)
	elem.Value = entry
	c.order.MoveToFront(elem)
}

func (c *sandboxHandleCache) evict(sandboxID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return
	}
	elem, ok := c.items[sandboxID]
	if !ok {
		return
	}
	c.removeElement(elem, sandboxID)
}

func (c *sandboxHandleCache) evictIfSame(sandboxID string, stale *e2b.Sandbox) {
	if stale == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		return
	}
	elem, ok := c.items[sandboxID]
	if !ok {
		return
	}
	entry := elem.Value.(cachedSandboxHandle)
	if entry.sandbox != stale {
		return
	}
	c.removeElement(elem, sandboxID)
}

func (c *sandboxHandleCache) removeElement(elem *list.Element, sandboxID string) {
	c.order.Remove(elem)
	delete(c.items, sandboxID)
}

func sandboxHandleCacheTTL(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	ttl := timeout / 2
	if ttl > maxSandboxHandleCacheTTL {
		ttl = maxSandboxHandleCacheTTL
	}
	if ttl <= 0 {
		return 0
	}
	return ttl
}

func isSandboxNotFoundError(err error) bool {
	var notFound *e2b.SandboxNotFoundError
	return errors.As(err, &notFound)
}

func isNonStaleSandboxError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var cmdExit *e2b.CommandExitError
	var invalidArg *e2b.InvalidArgumentError
	var noSpace *e2b.NotEnoughSpaceError
	var fileNotFound *e2b.FileNotFoundError
	var sandboxNotFound *e2b.SandboxNotFoundError
	return errors.As(err, &cmdExit) ||
		errors.As(err, &invalidArg) ||
		errors.As(err, &noSpace) ||
		errors.As(err, &fileNotFound) ||
		errors.As(err, &sandboxNotFound)
}

func isStaleSandboxHandleError(err error) bool {
	if err == nil || isNonStaleSandboxError(err) {
		return false
	}
	var authErr *e2b.AuthenticationError
	var timeoutErr *e2b.TimeoutError
	var envdAPIErr *envd.EnvdApiError
	var rpcErr *envd.RpcError
	switch {
	case errors.As(err, &authErr), errors.As(err, &timeoutErr):
		return true
	case errors.As(err, &envdAPIErr):
		return isStaleEnvdHTTPStatus(envdAPIErr.StatusCode)
	case errors.As(err, &rpcErr):
		return rpcErr.Code == "unauthenticated" || rpcErr.Code == "unavailable"
	}
	return isStaleTransportError(err)
}

func isStaleEnvdHTTPStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isStaleTransportError(err error) bool {
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connect rpc error: 401",
		"connect rpc error: 502",
		"connect rpc error: 503",
		"connect rpc error: 504",
		"connection refused",
		"connection reset by peer",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}
