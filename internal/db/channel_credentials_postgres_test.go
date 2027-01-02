//go:build integration

package db

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/platform"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	localkeys "github.com/superduck-ai/open-managed-agents/internal/secrets/local"
)

type channelMigrationTarget struct{ secrets.KeyProvider }

func (p channelMigrationTarget) Name() string { return "hashicorp_vault" }

type blockingKeyProvider struct {
	secrets.KeyProvider
	mu            sync.Mutex
	blockWrap     bool
	blockUnwrap   bool
	wrapEntered   chan struct{}
	wrapRelease   chan struct{}
	unwrapEntered chan struct{}
	unwrapRelease chan struct{}
}

func (p *blockingKeyProvider) WrapDEK(ctx context.Context, dek []byte) (secrets.WrappedKey, error) {
	p.mu.Lock()
	shouldBlock := p.blockWrap
	p.blockWrap = false
	entered, release := p.wrapEntered, p.wrapRelease
	p.mu.Unlock()
	if shouldBlock {
		close(entered)
		<-release
	}
	return p.KeyProvider.WrapDEK(ctx, dek)
}

func (p *blockingKeyProvider) UnwrapDEK(ctx context.Context, wrapped secrets.WrappedKey) ([]byte, error) {
	p.mu.Lock()
	shouldBlock := p.blockUnwrap
	p.blockUnwrap = false
	entered, release := p.unwrapEntered, p.unwrapRelease
	p.mu.Unlock()
	if shouldBlock {
		close(entered)
		<-release
	}
	return p.KeyProvider.UnwrapDEK(ctx, wrapped)
}

func TestChannelWorkspaceCredentialKMSOutsideWorkspaceLockPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	identity := devIdentityFixture()
	if err := store.CreateDevIdentity(ctx, identity); err != nil {
		t.Fatal(err)
	}
	baseProvider, err := localkeys.New(localkeys.KeyMaterial{Version: 1, KEK: make([]byte, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	member, err := store.GetActivePlatformUserByEmail(ctx, identity.OrganizationUUID, identity.User.Email)
	if err != nil {
		t.Fatal(err)
	}
	input := platform.CreateConsoleAPIKeyInput{
		OrgUUID:         identity.OrganizationUUID,
		WorkspaceUUID:   identity.Workspaces[0].UUID,
		RuntimeUserUUID: member.UUID,
	}

	assertWorkspaceUnlocked := func(t *testing.T, phase string) {
		t.Helper()
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var displayID string
		if err := tx.QueryRowContext(ctx, `SELECT external_id FROM workspaces WHERE organization_uuid = $1 AND uuid = $2 FOR UPDATE NOWAIT`, input.OrgUUID, input.WorkspaceUUID).Scan(&displayID); err != nil {
			t.Fatalf("%s held workspaces FOR UPDATE lock during KMS RPC: %v", phase, err)
		}
	}

	blocking := &blockingKeyProvider{
		KeyProvider: baseProvider,
		blockWrap:   true,
		wrapEntered: make(chan struct{}),
		wrapRelease: make(chan struct{}),
	}
	cipher := secrets.NewService(blocking)
	createdCh := make(chan struct {
		key string
		err error
	}, 1)
	go func() {
		key, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		createdCh <- struct {
			key string
			err error
		}{key: key, err: err}
	}()
	<-blocking.wrapEntered
	assertWorkspaceUnlocked(t, "cold creation Seal")
	close(blocking.wrapRelease)
	created := <-createdCh
	if created.err != nil || !strings.HasPrefix(created.key, "sk-ant-api03-") {
		t.Fatalf("cold create failed: %v", created.err)
	}

	blocking.mu.Lock()
	blocking.blockUnwrap = true
	blocking.unwrapEntered = make(chan struct{})
	blocking.unwrapRelease = make(chan struct{})
	blocking.mu.Unlock()
	openedCh := make(chan struct {
		key string
		err error
	}, 1)
	go func() {
		key, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		openedCh <- struct {
			key string
			err error
		}{key: key, err: err}
	}()
	<-blocking.unwrapEntered
	assertWorkspaceUnlocked(t, "steady-state Open")
	close(blocking.unwrapRelease)
	opened := <-openedCh
	if opened.err != nil || opened.key != created.key {
		t.Fatalf("steady-state open = (%q, %v), want %q", opened.key, opened.err, created.key)
	}
}

func TestChannelWorkspaceCredentialsPostgreSQL(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	identity := devIdentityFixture()
	if err := store.CreateDevIdentity(ctx, identity); err != nil {
		t.Fatal(err)
	}
	otherIdentity := devIdentityFixture()
	otherIdentity.User.ExternalID, otherIdentity.User.Email = "user_channel_other", "channel-other@oma.ai"
	for i := range otherIdentity.Workspaces {
		otherIdentity.Workspaces[i].ExternalID += "_other"
	}
	if err := store.CreateDevIdentity(ctx, otherIdentity); err != nil {
		t.Fatal(err)
	}
	provider, err := localkeys.New(localkeys.KeyMaterial{Version: 1, KEK: make([]byte, 32)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cipher := secrets.NewService(provider)
	member, err := store.GetActivePlatformUserByEmail(ctx, identity.OrganizationUUID, identity.User.Email)
	if err != nil {
		t.Fatal(err)
	}
	input := platform.CreateConsoleAPIKeyInput{OrgUUID: identity.OrganizationUUID, WorkspaceUUID: identity.Workspaces[0].UUID, RuntimeUserUUID: member.UUID}
	t.Run("后台不能创建无用户的凭据", func(t *testing.T) {
		anonymous := input
		anonymous.RuntimeUserUUID = ""
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, anonymous, cipher); !errors.Is(err, ErrChannelCredentialUserRequired) {
			t.Fatalf("后台必须复用已绑定身份: %v", err)
		}
	})
	t.Run("跨组织不能签发工作区身份", func(t *testing.T) {
		wrong := input
		wrong.OrgUUID = otherIdentity.OrganizationUUID
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, wrong, cipher); !errors.Is(err, ErrNotFound) {
			t.Fatalf("另一合法组织应返回工作区不存在: %v", err)
		}
	})
	t.Run("已归档工作区不可签发凭据", func(t *testing.T) {
		archived := input
		archived.WorkspaceUUID = identity.Workspaces[1].UUID
		if _, err := database.ExecContext(ctx, `UPDATE workspaces SET archived_at=now() WHERE organization_uuid=$1 AND uuid=$2`, input.OrgUUID, archived.WorkspaceUUID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, archived, cipher); !errors.Is(err, ErrNotFound) {
			t.Fatalf("已归档工作区应返回不存在: %v", err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE workspaces SET archived_at=NULL WHERE organization_uuid=$1 AND uuid=$2`, input.OrgUUID, archived.WorkspaceUUID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("身份与 Key 写入失败时整体回滚", func(t *testing.T) {
		if _, err := database.ExecContext(ctx, `ALTER TABLE channel_workspace_credentials ADD CONSTRAINT test_reject_credentials CHECK (false) NOT VALID`); err != nil {
			t.Fatal(err)
		}
		_, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		if err == nil {
			t.Fatal("约束失败仍提交身份")
		}
		if _, err := database.ExecContext(ctx, `ALTER TABLE channel_workspace_credentials DROP CONSTRAINT test_reject_credentials`); err != nil {
			t.Fatal(err)
		}
		keys, err := store.ListConsoleAPIKeys(ctx, input.OrgUUID, &input.WorkspaceUUID)
		if err != nil || len(keys) != 0 {
			t.Fatalf("失败后存在孤立 Key，数量=%d，错误=%v", len(keys), err)
		}
	})
	var first string
	t.Run("首次创建且重试与多请求复用同一身份", func(t *testing.T) {
		var err error
		first, err = store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		if err != nil || !strings.HasPrefix(first, "sk-ant-api03-") {
			t.Fatalf("创建失败: %v", err)
		}
		var group sync.WaitGroup
		for range 4 {
			group.Go(func() {
				key, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
				if err != nil || key != first {
					t.Errorf("重复请求未复用原凭据: %v", err)
				}
			})
		}
		group.Wait()
		var encoded string
		if err := database.QueryRowContext(ctx, `SELECT envelope FROM channel_workspace_credentials WHERE organization_uuid=$1 AND workspace_uuid=$2`, input.OrgUUID, input.WorkspaceUUID).Scan(&encoded); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(encoded, first) {
			t.Fatal("数据库保存了明文 Key")
		}
		keys, err := store.ListConsoleAPIKeys(ctx, input.OrgUUID, &input.WorkspaceUUID)
		if err != nil || len(keys) != 1 {
			t.Fatalf("专用 Key 数量=%d，错误=%v", len(keys), err)
		}
	})
	t.Run("补齐旧凭据身份但不轮换或重新绑定", func(t *testing.T) {
		if _, err := database.ExecContext(ctx, `UPDATE api_keys SET runtime_user_uuid=NULL WHERE workspace_uuid=$1`, input.WorkspaceUUID); err != nil {
			t.Fatal(err)
		}
		anonymous := input
		anonymous.RuntimeUserUUID = ""
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, anonymous, cipher); !errors.Is(err, ErrChannelCredentialUserRequired) {
			t.Fatalf("旧空身份不能被后台静默使用: %v", err)
		}
		key, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		if err != nil || key != first {
			t.Fatalf("补齐身份不能轮换凭据: %v", err)
		}
		otherMember, err := store.GetActivePlatformUserByEmail(ctx, otherIdentity.OrganizationUUID, otherIdentity.User.Email)
		if err != nil {
			t.Fatal(err)
		}
		other := input
		other.RuntimeUserUUID = otherMember.UUID
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, other, cipher); err != nil {
			t.Fatal(err)
		}
		row, found, err := NewChannelCredentialMapper(store.mapperDB).Find(ctx, input.OrgUUID, input.WorkspaceUUID)
		if err != nil || !found || row.RuntimeUserUUID != member.UUID {
			t.Fatalf("既有身份不得被后续操作人覆盖: %+v, %v", row, err)
		}
		if key, err := store.EnsureChannelWorkspaceCredential(ctx, anonymous, cipher); err != nil || key != first {
			t.Fatalf("已绑定凭据应支持后台重启复用: %v", err)
		}
	})
	t.Run("迁移整份信封后只保留新 Provider 仍可读取凭据", func(t *testing.T) {
		rows, err := store.ListSecretMigrationPage(ctx, "channel_workspace_credentials", "")
		if err != nil || len(rows) != 1 {
			t.Fatalf("迁移扫描失败: %v", err)
		}
		var original secrets.Envelope
		if err := json.Unmarshal(rows[0].Document, &original); err != nil {
			t.Fatal(err)
		}
		localTarget, err := localkeys.New(localkeys.KeyMaterial{Version: 2, KEK: bytes.Repeat([]byte{2}, 32)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		target := channelMigrationTarget{KeyProvider: localTarget}
		migrated, err := secrets.NewService(target, provider).MigrateEnvelope(ctx, original)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(migrated.Ciphertext, original.Ciphertext) || !bytes.Equal(migrated.Nonce, original.Nonce) {
			t.Fatal("迁移改变业务密文")
		}
		next, err := json.Marshal(migrated)
		if err != nil {
			t.Fatal(err)
		}
		wrong := rows[0]
		wrong.OrganizationUUID = otherIdentity.OrganizationUUID
		if err := store.SaveMigratedSecret(ctx, "channel_workspace_credentials", wrong, next); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("跨组织迁移未被拒绝: %v", err)
		}
		if err := store.SaveMigratedSecret(ctx, "channel_workspace_credentials", rows[0], next); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveMigratedSecret(ctx, "channel_workspace_credentials", rows[0], next); !errors.Is(err, ErrVersionConflict) {
			t.Fatalf("过期 CAS 未被拒绝: %v", err)
		}
		cipher = secrets.NewService(target)
		key, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher)
		if err != nil || key != first {
			t.Fatalf("移除旧 Provider 后无法读取原凭据: %v", err)
		}
	})
	t.Run("不同工作区身份独立且密文不能换工作区解密", func(t *testing.T) {
		other := input
		other.WorkspaceUUID = identity.Workspaces[1].UUID
		key, err := store.EnsureChannelWorkspaceCredential(ctx, other, cipher)
		if err != nil || key == first {
			t.Fatalf("工作区凭据未隔离: %v", err)
		}
		if _, err := database.ExecContext(ctx, `UPDATE channel_workspace_credentials SET envelope=(SELECT envelope FROM channel_workspace_credentials WHERE organization_uuid=$1 AND workspace_uuid=$2) WHERE organization_uuid=$1 AND workspace_uuid=$3`, input.OrgUUID, input.WorkspaceUUID, other.WorkspaceUUID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, other, cipher); !errors.Is(err, ErrChannelCredentialUnreadable) {
			t.Fatalf("跨工作区密文应返回明确解密错误: %v", err)
		}
	})
	t.Run("停用 Key 后不自动新建", func(t *testing.T) {
		keys, err := store.ListConsoleAPIKeys(ctx, input.OrgUUID, &input.WorkspaceUUID)
		if err != nil || len(keys) != 1 {
			t.Fatal("专用 Key 未创建")
		}
		if _, err := store.UpdateConsoleAPIKeyStatus(ctx, platform.UpdateConsoleAPIKeyStatusInput{OrgUUID: input.OrgUUID, WorkspaceUUID: input.WorkspaceUUID, APIKeyID: keys[0].ID, Status: "inactive"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureChannelWorkspaceCredential(ctx, input, cipher); !errors.Is(err, ErrChannelCredentialInactive) {
			t.Fatalf("停用后未拒绝使用: %v", err)
		}
	})
}
