//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/environments"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

type provisioningCodeSessions struct {
	*codesessions.Service
	dispatches atomic.Int32
}

func (s *provisioningCodeSessions) DispatchWorker(ctx context.Context, session db.Session, codeSessionID string) error {
	s.dispatches.Add(1)
	return s.Service.DispatchWorker(ctx, session, codeSessionID)
}

type provisioningTestProvider struct {
	*recordingRunnerProvider
	app *testApp
}

func (p *provisioningTestProvider) StartBackgroundCommand(ctx context.Context, sandboxID, command string, stdin []byte) error {
	if err := p.recordingRunnerProvider.StartBackgroundCommand(ctx, sandboxID, command, stdin); err != nil {
		return err
	}
	if len(stdin) == 0 {
		return nil
	}
	var payload struct {
		Auth []struct {
			Token string `json:"token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(stdin, &payload); err != nil {
		return err
	}
	if len(payload.Auth) == 0 {
		return errors.New("sandbox auth missing")
	}
	claims, err := p.app.credentials.VerifySandbox(payload.Auth[0].Token)
	if err != nil {
		return err
	}
	_, err = p.app.db.ClaimSandboxToolCalls(ctx, db.SandboxToolCallScope{OrganizationUUID: claims.OrganizationUUID, WorkspaceUUID: claims.WorkspaceUUID, CodeSessionID: claims.SessionID, SandboxUUID: claims.SandboxUUID}, 0)
	if errors.Is(err, db.ErrToolCallSandboxPreparing) {
		return nil
	}
	return err
}

func TestBrainSandboxUsesEnvironmentLifecycle(t *testing.T) {
	for _, scenario := range []struct {
		name                 string
		prewarm, fail, vault bool
	}{
		{"failed prewarm does not dispatch", true, true, false}, {"lazy", false, false, false}, {"prewarm", true, false, false},
		{"lazy vault placeholders", false, false, true}, {"prewarm vault placeholders", true, false, true},
	} {
		prewarm := scenario.prewarm
		t.Run(scenario.name, func(t *testing.T) {
			app := newPayloadIntegrationApp(t, newFakeStore("sandbox-provisioning"))
			cfg := app.cfg
			cfg.EnvironmentRunner.AgentMode = "brain"
			cfg.EnvironmentRunner.BrainSandboxPrewarm = prewarm
			cfg.CodeSession.UpstreamProxyMITMEnabled = scenario.vault
			cfg.CodeSession.SandboxAPIBaseURL = "http://sandbox.example.test"
			agent := createAgent(t, app, `{"name":"lazy","model":"claude-opus-4-6"}`)
			env := createEnvironment(t, app, `{"name":"lazy","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)
			vaultBinding, expectedPlaceholder := "", ""
			if scenario.vault {
				vault := createVault(t, app, `{"display_name":"brain env mount"}`)
				credential := createVaultCredential(t, app, vault.ID, `{"auth":{"type":"environment_variable","secret_name":"VAULT_TEST","secret_value":"synthetic-mount-canary","networking":{"type":"unrestricted"}}}`)
				var auth struct {
					Placeholder string `json:"placeholder"`
				}
				if err := json.Unmarshal(credential.Auth, &auth); err != nil {
					t.Fatal(err)
				}
				expectedPlaceholder = auth.Placeholder
				vaultBinding = `,"vault_ids":[` + quoteJSON(vault.ID) + `]`
			}
			session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(env.ID)+vaultBinding+`}`)
			sendSessionEvents(t, app, session.ID, `{"events":[{"type":"user.message","content":[{"type":"text","text":"hello"}]}]}`, defaultTestKey)
			service := &provisioningCodeSessions{Service: codesessions.NewServiceWithCredentials(app.db, app.credentials, slog.Default()).WithWorkerEventBroker(workerevents.NewMemory())}
			var creates atomic.Int32
			providers := make([]*provisioningTestProvider, 2)
			runners := make([]*environments.Runner, 2)
			for i := range 2 {
				providers[i] = &provisioningTestProvider{recordingRunnerProvider: &recordingRunnerProvider{sandboxID: "sandbox-provisioning", beforeCreate: func() {
					creates.Add(1)
					wantDispatches := int32(1)
					if prewarm {
						wantDispatches = 0
					}
					if service.dispatches.Load() != wantDispatches {
						t.Error("unexpected worker dispatch order")
					}
				}}, app: app}
				if scenario.fail {
					providers[i].resolveErr = errors.New("prewarm unavailable")
				}
				var err error
				runners[i], err = environments.NewRunner(environments.RunnerDependencies{DB: app.db, Provider: providers[i], Config: cfg, CodeSessions: service, Skills: skillsapi.NewRuntimeResolver(app.db), FilestoreTokens: app.filestoreCredentials, Logger: slog.Default(), UpstreamProxyCACertificatePEM: runnerUpstreamProxyCAPEM(t, cfg)})
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			processed, err := runners[0].RunOnce(ctx, "deferred")
			if scenario.fail {
				if err == nil || !processed || service.dispatches.Load() != 0 {
					t.Fatalf("failed prewarm dispatched worker: processed=%t err=%v dispatches=%d", processed, err, service.dispatches.Load())
				}
				return
			}
			if err != nil || !processed {
				t.Fatalf("deferred launch: %t %v", processed, err)
			}
			if service.dispatches.Load() != 1 {
				t.Fatal("queued Work starved worker recovery dispatch")
			}
			wantCreates := int32(0)
			if prewarm {
				wantCreates = 1
			}
			if creates.Load() != wantCreates {
				t.Fatalf("initial creations: %d", creates.Load())
			}
			key, err := app.db.GetAPIKey(ctx, auth.HashAPIKey(defaultTestKey))
			if err != nil {
				t.Fatal(err)
			}
			code, err := app.db.GetCodeSessionBySessionExternalID(ctx, key.WorkspaceUUID.String(), session.ID)
			if err != nil {
				t.Fatal(err)
			}
			sandboxes := make([]db.EnvironmentSandbox, 2)
			failures := make([]error, 2)
			var calls sync.WaitGroup
			for i := range 2 {
				calls.Go(func() { sandboxes[i], _, failures[i] = runners[i].EnsureSessionSandbox(ctx, code) })
			}
			calls.Wait()
			if failures[0] != nil || failures[1] != nil || sandboxes[0].UUID == "" || sandboxes[0].UUID != sandboxes[1].UUID || sandboxes[0].State != "running" || creates.Load() != 1 {
				t.Fatalf("concurrent sandbox preparation: %v %v creates=%d", sandboxes, failures, creates.Load())
			}
			if len(providers[0].launches)+len(providers[1].launches) != 1 {
				t.Fatal("Manager started more than once")
			}
			if scenario.vault {
				for _, provider := range providers {
					for _, launch := range provider.launches {
						var payload struct {
							Startup struct {
								Environment map[string]string `json:"environment_variables"`
							} `json:"startup_context"`
						}
						if err := json.Unmarshal(launch.stdin, &payload); err != nil {
							t.Fatal(err)
						}
						if expectedPlaceholder == "" || payload.Startup.Environment["VAULT_TEST"] != expectedPlaceholder {
							t.Fatal("Vault placeholder missing from Brain sandbox startup")
						}
						if strings.Contains(string(launch.stdin), "synthetic-mount-canary") {
							t.Fatal("Vault secret entered sandbox startup")
						}
					}
				}
			}
			_, _, err = runners[1].EnsureSessionSandbox(ctx, code)
			if err != nil || creates.Load() != 1 {
				t.Fatalf("warm reuse: %v creates=%d", err, creates.Load())
			}
			assertBrainSandboxCredentialLifecycle(t, app, service.Service, code, providers)
			response := doSessionRequest(t, app, http.MethodDelete, "/v1/sessions/"+session.ID, nil, defaultTestKey, true)
			response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Fatalf("delete session: %d", response.StatusCode)
			}
			if _, _, err := runners[0].EnsureSessionSandbox(ctx, code); err == nil {
				t.Fatal("deleted session provisioned sandbox")
			}
		})
	}
}
