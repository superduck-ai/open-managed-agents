package secrets_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	localkeys "github.com/superduck-ai/open-managed-agents/internal/secrets/local"
)

type countingRemoteProvider struct {
	name        string
	fingerprint string
	inner       secrets.KeyProvider
	unwrapCalls atomic.Int32
	onUnwrap    func(ctx context.Context, call int32) error
}

func (p *countingRemoteProvider) Name() string           { return p.name }
func (p *countingRemoteProvider) KeyFingerprint() string { return p.fingerprint }

func (p *countingRemoteProvider) WrapDEK(ctx context.Context, dek []byte) (secrets.WrappedKey, error) {
	return p.inner.WrapDEK(ctx, dek)
}

func (p *countingRemoteProvider) UnwrapDEK(ctx context.Context, wrapped secrets.WrappedKey) ([]byte, error) {
	call := p.unwrapCalls.Add(1)
	if p.onUnwrap != nil {
		if err := p.onUnwrap(ctx, call); err != nil {
			return nil, err
		}
	}
	return p.inner.UnwrapDEK(ctx, wrapped)
}

func newCountingRemoteProvider(t *testing.T, name, fingerprint string) *countingRemoteProvider {
	t.Helper()
	inner, err := localkeys.New(localkeys.KeyMaterial{Version: 1, KEK: bytes.Repeat([]byte{11}, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &countingRemoteProvider{name: name, fingerprint: fingerprint, inner: inner}
}

func TestDEKCacheFailsClosedAndNeverCachesErrors(t *testing.T) {
	remote := newCountingRemoteProvider(t, "aliyun_kms", "kms.example|cmk-1")
	failFirst := true
	remote.onUnwrap = func(_ context.Context, call int32) error {
		if failFirst && call == 1 {
			return fmt.Errorf("kms outage: %w", secrets.ErrKeyManagementUnavailable)
		}
		return nil
	}
	svc := secrets.NewServiceWithOptions(remote, []secrets.ServiceOption{
		secrets.WithDEKCache(secrets.DEKCacheConfig{MaxEntries: 16, TTL: time.Minute}),
	})
	binding := secrets.Binding{OrganizationUUID: "org", WorkspaceUUID: "ws", VaultExternalID: "v", CredentialExternalID: "c"}
	env, err := svc.Seal(t.Context(), binding, []byte("top-secret-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Open(t.Context(), binding, env); !errors.Is(err, secrets.ErrKeyManagementUnavailable) {
		t.Fatalf("first open error = %v, want ErrKeyManagementUnavailable", err)
	}
	failFirst = false
	plain, err := svc.Open(t.Context(), binding, env)
	if err != nil || string(plain) != "top-secret-key" {
		t.Fatalf("second open after transient error = (%q, %v)", string(plain), err)
	}
	if remote.unwrapCalls.Load() != 2 {
		t.Fatalf("unwrapCalls = %d, want 2 (errors must not be cached)", remote.unwrapCalls.Load())
	}
	wrongBinding := binding
	wrongBinding.WorkspaceUUID = "other-ws"
	if _, err := svc.Open(t.Context(), wrongBinding, env); err == nil {
		t.Fatal("cached DEK bypassed AAD workspace binding")
	}
	tampered := env
	tampered.Ciphertext = bytes.Clone(env.Ciphertext)
	tampered.Ciphertext[0] ^= 0xff
	if _, err := svc.Open(t.Context(), binding, tampered); err == nil {
		t.Fatal("cached DEK bypassed ciphertext authentication")
	}
}

func TestDEKCacheSingleflightCoalescesBurstAndHandlesCallerCancel(t *testing.T) {
	remote := newCountingRemoteProvider(t, "aliyun_kms", "kms.example|cmk-1")
	started := make(chan struct{})
	release := make(chan struct{})
	remote.onUnwrap = func(ctx context.Context, _ int32) error {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	svc := secrets.NewServiceWithOptions(remote, []secrets.ServiceOption{
		secrets.WithDEKCache(secrets.DEKCacheConfig{MaxEntries: 64, TTL: time.Minute}),
	})
	binding := secrets.Binding{OrganizationUUID: "org", WorkspaceUUID: "ws", VaultExternalID: "v", CredentialExternalID: "c"}
	env, err := svc.Seal(t.Context(), binding, []byte("burst-secret-value"))
	if err != nil {
		t.Fatal(err)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancelledErrCh := make(chan error, 1)
	go func() {
		_, openErr := svc.Open(cancelCtx, binding, env)
		cancelledErrCh <- openErr
	}()
	<-started

	const burst = 32
	var wg sync.WaitGroup
	errs := make(chan error, burst)
	for range burst {
		wg.Go(func() {
			plain, openErr := svc.Open(t.Context(), binding, env)
			if openErr != nil {
				errs <- openErr
				return
			}
			if string(plain) != "burst-secret-value" {
				errs <- fmt.Errorf("got %q, want burst-secret-value", string(plain))
			}
		})
	}
	cancel()
	if cancelErr := <-cancelledErrCh; !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("cancelled caller error = %v, want context.Canceled", cancelErr)
	}
	close(release)
	wg.Wait()
	close(errs)
	for openErr := range errs {
		t.Fatal(openErr)
	}
	if calls := remote.unwrapCalls.Load(); calls != 1 {
		t.Fatalf("singleflight unwrap calls = %d, want 1", calls)
	}
	plain, err := svc.Open(t.Context(), binding, env)
	if err != nil || string(plain) != "burst-secret-value" {
		t.Fatalf("post-burst cached open = (%q, %v)", string(plain), err)
	}
	if calls := remote.unwrapCalls.Load(); calls != 1 {
		t.Fatalf("cached open triggered extra KMS call: %d", calls)
	}
}

func TestDEKCacheRotationInvalidationExpiryAndLRU(t *testing.T) {
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	remote := newCountingRemoteProvider(t, "aliyun_kms", "kms.example|cmk-1")
	svc := secrets.NewServiceWithOptions(remote, []secrets.ServiceOption{
		secrets.WithDEKCache(secrets.DEKCacheConfig{MaxEntries: 2, TTL: time.Minute, Now: clock}),
	})
	binding := secrets.Binding{OrganizationUUID: "org", WorkspaceUUID: "ws", VaultExternalID: "v", CredentialExternalID: "c"}

	env1, err := svc.Seal(t.Context(), binding, []byte("secret-v1"))
	if err != nil {
		t.Fatal(err)
	}
	plain1, err := svc.Open(t.Context(), binding, env1)
	if err != nil || string(plain1) != "secret-v1" || remote.unwrapCalls.Load() != 1 {
		t.Fatalf("v1 open: %q %v calls=%d", string(plain1), err, remote.unwrapCalls.Load())
	}

	env2, err := svc.Seal(t.Context(), binding, []byte("secret-v2"))
	if err != nil {
		t.Fatal(err)
	}
	plain2, err := svc.Open(t.Context(), binding, env2)
	if err != nil || string(plain2) != "secret-v2" || remote.unwrapCalls.Load() != 2 {
		t.Fatalf("rotated secret must miss cache immediately: %q %v calls=%d", string(plain2), err, remote.unwrapCalls.Load())
	}

	svc.Invalidate(env2)
	plain2Again, err := svc.Open(t.Context(), binding, env2)
	if err != nil || string(plain2Again) != "secret-v2" || remote.unwrapCalls.Load() != 3 {
		t.Fatalf("invalidated entry must miss cache: %q %v calls=%d", string(plain2Again), err, remote.unwrapCalls.Load())
	}

	env3, err := svc.Seal(t.Context(), binding, []byte("secret-v3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Open(t.Context(), binding, env3); err != nil {
		t.Fatal(err)
	}
	if remote.unwrapCalls.Load() != 4 {
		t.Fatalf("calls after env3 = %d, want 4", remote.unwrapCalls.Load())
	}
	if _, err := svc.Open(t.Context(), binding, env1); err != nil {
		t.Fatal(err)
	}
	if remote.unwrapCalls.Load() != 5 {
		t.Fatalf("LRU eviction did not evict env1: calls = %d, want 5", remote.unwrapCalls.Load())
	}

	advance(2 * time.Minute)
	if _, err := svc.Open(t.Context(), binding, env1); err != nil {
		t.Fatal(err)
	}
	if remote.unwrapCalls.Load() != 6 {
		t.Fatalf("expired entry did not refresh: calls = %d, want 6", remote.unwrapCalls.Load())
	}
}
