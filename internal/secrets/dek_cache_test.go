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
	remote.onUnwrap = func(_ context.Context, call int32) error {
		if call == 1 {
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
		t.Fatalf("first open = %v, want ErrKeyManagementUnavailable", err)
	}
	if plain, err := svc.Open(t.Context(), binding, env); err != nil || string(plain) != "top-secret-key" || remote.unwrapCalls.Load() != 2 {
		t.Fatalf("second open = (%q, %v) calls=%d", string(plain), err, remote.unwrapCalls.Load())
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
	started, release := make(chan struct{}), make(chan struct{})
	var startOnce sync.Once
	remote.onUnwrap = func(ctx context.Context, _ int32) error {
		startOnce.Do(func() { close(started) })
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
			if openErr != nil || string(plain) != "burst-secret-value" {
				errs <- fmt.Errorf("got (%q, %v)", string(plain), openErr)
			}
		})
	}
	cancel()
	if cancelErr := <-cancelledErrCh; !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("cancelled caller = %v, want context.Canceled", cancelErr)
	}
	close(release)
	wg.Wait()
	close(errs)
	for openErr := range errs {
		t.Fatal(openErr)
	}
	if plain, err := svc.Open(t.Context(), binding, env); err != nil || string(plain) != "burst-secret-value" || remote.unwrapCalls.Load() != 1 {
		t.Fatalf("post-burst = (%q, %v) calls=%d", string(plain), err, remote.unwrapCalls.Load())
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
	remote := newCountingRemoteProvider(t, "aliyun_kms", "kms.example|cmk-1")
	svc := secrets.NewServiceWithOptions(remote, []secrets.ServiceOption{
		secrets.WithDEKCache(secrets.DEKCacheConfig{MaxEntries: 2, TTL: time.Minute, Now: clock}),
	})
	binding := secrets.Binding{OrganizationUUID: "org", WorkspaceUUID: "ws", VaultExternalID: "v", CredentialExternalID: "c"}
	mustSeal := func(value string) secrets.Envelope {
		t.Helper()
		env, err := svc.Seal(t.Context(), binding, []byte(value))
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	assertOpen := func(env secrets.Envelope, want string, wantCalls int32) {
		t.Helper()
		plain, err := svc.Open(t.Context(), binding, env)
		if err != nil || string(plain) != want || remote.unwrapCalls.Load() != wantCalls {
			t.Fatalf("open = (%q, %v) calls=%d, want (%q, nil) calls=%d", string(plain), err, remote.unwrapCalls.Load(), want, wantCalls)
		}
	}

	env1, env2, env3 := mustSeal("secret-v1"), mustSeal("secret-v2"), mustSeal("secret-v3")
	assertOpen(env1, "secret-v1", 1)
	assertOpen(env2, "secret-v2", 2)
	svc.Invalidate(env2)
	assertOpen(env2, "secret-v2", 3)
	assertOpen(env3, "secret-v3", 4)
	assertOpen(env1, "secret-v1", 5)

	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	assertOpen(env1, "secret-v1", 6)

	started, release := make(chan struct{}), make(chan struct{})
	remote.onUnwrap = func(_ context.Context, call int32) error {
		if call == 7 {
			close(started)
			<-release
		}
		return nil
	}
	env4 := mustSeal("secret-v4")
	done := make(chan error, 1)
	go func() {
		_, err := svc.Open(t.Context(), binding, env4)
		done <- err
	}()
	<-started
	svc.Invalidate(env4)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertOpen(env4, "secret-v4", 8)
}
