//go:build integration

package environments

import (
	"errors"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/riverqueue/river"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
	"github.com/superduck-ai/yourbatis"
)

func TestRebuildPrebuildKeepsCurrentTemplateUntilReady(t *testing.T) {
	database := preparationTestDatabase(t)
	if err := riverjobs.Migrate(t.Context(), database, nil); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{EnvironmentPrebuilds: config.EnvironmentPrebuildConfig{Enabled: true, Timeout: time.Hour}}
	cfg.EnvironmentPrebuilds.Image.BaseImage = "registry.example.com/team/base:1"
	service := NewPrebuilds(database, cfg, nil)
	workers := river.NewWorkers()
	service.Register(workers)
	client, err := riverjobs.NewClient(database, nil, workers, nil)
	if err != nil {
		t.Fatal(err)
	}
	service.Configure(client)
	handler := NewHandler(cfg, database, logging.LoggerOrDefault(nil)).WithPrebuilds(service)
	env, err := handler.createEnvironment(t.Context(), db.Environment{
		UUID: uuid.NewV4().String(), ExternalID: "env_rebuild", OrganizationUUID: uuid.NewV4().String(),
		WorkspaceUUID: uuid.NewV4().String(), CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "rebuild", Provider: "e2b",
		Config:   []byte(`{"type":"cloud","packages":{"npm":["@example/demo-cli@latest"]}}`),
		Metadata: []byte(`{}`), CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RebuildPrebuild(t.Context(), env); !errors.Is(err, errPrebuildConflict) {
		t.Fatalf("rebuild while the first build is active = %v", err)
	}
	first := rebuildTestTask(t, service, env)
	resolveRebuildTestBuild(t, service, database, env, first, "tpl-1")
	env = reloadRebuildTestEnvironment(t, database, env)
	if err := service.StartOrRetryPrebuild(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	if unchanged := rebuildTestTask(t, service, reloadRebuildTestEnvironment(t, database, env)); unchanged.job.ID != first.job.ID {
		t.Fatalf("start on a ready environment enqueued job %d", unchanged.job.ID)
	}

	if err := service.RebuildPrebuild(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	env = reloadRebuildTestEnvironment(t, database, env)
	second := rebuildTestTask(t, service, env)
	if second.job.ID == first.job.ID || strings.Contains(first.job.Args.Dockerfile, "OMA_PREBUILD_NONCE") || !strings.Contains(second.job.Args.Dockerfile, "ARG OMA_PREBUILD_NONCE=") {
		t.Fatalf("only the explicit rebuild must bust layer cache: first %d, rebuild %d", first.job.ID, second.job.ID)
	}
	if choice := chooseEnvironmentTemplate(env); choice.source != templateSourcePrevious || choice.template != "tpl-1" {
		t.Fatalf("template while rebuilding = %+v", choice)
	}
	if err := service.RebuildPrebuild(t.Context(), env); !errors.Is(err, errPrebuildConflict) {
		t.Fatalf("concurrent rebuild = %v", err)
	}
	resolveRebuildTestBuild(t, service, database, env, second, "tpl-2")
	env = reloadRebuildTestEnvironment(t, database, env)
	if choice := chooseEnvironmentTemplate(env); choice.source != templateSourceCurrent || choice.template != "tpl-2" {
		t.Fatalf("template after rebuild = %+v", choice)
	}
}

func rebuildTestTask(t *testing.T, service *Prebuilds, env db.Environment) prebuildTask {
	t.Helper()
	task, err := service.loadCurrentPrebuild(t.Context(), nil, env)
	if err != nil || task.job == nil {
		t.Fatalf("load prebuild = %+v, %v", task, err)
	}
	return task
}

func resolveRebuildTestBuild(t *testing.T, service *Prebuilds, database *db.DB, env db.Environment, task prebuildTask, template string) {
	t.Helper()
	packages, err := encodePackagesSnapshot(task.job.Args.Packages)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.EnvironmentTransaction(t.Context(), func(tx *yourbatis.Tx) error {
		return database.ResolveEnvironmentPrebuildTx(t.Context(), tx, env.WorkspaceUUID, env.UUID, task.job.ID, template, packages)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.client.JobCancel(t.Context(), task.job.ID); err != nil {
		t.Fatal(err)
	}
}

func reloadRebuildTestEnvironment(t *testing.T, database *db.DB, env db.Environment) db.Environment {
	t.Helper()
	current, err := database.GetEnvironment(t.Context(), env.WorkspaceUUID, env.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	return current
}
