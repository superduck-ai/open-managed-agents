set shell := ["bash", "-euo", "pipefail", "-c"]

default:
  @just --list

help:
  @just --list

# Generate ignored Go sources required by builds, tests, and static analysis.
generate:
  ./scripts/generate-go.sh

# Create the gitignored Docker Compose runtime config without overwriting an existing secret-bearing file.
init-compose-config:
  @compose_template="deploy/docker-compose/oma-server.yaml"; compose_local="deploy/docker-compose/oma-server.local.yaml"; \
    if [[ -e "$compose_local" || -L "$compose_local" ]]; then \
      echo "$compose_local already exists; leaving it unchanged"; \
    else \
      install -m 600 "$compose_template" "$compose_local"; \
      echo "created $compose_local with mode 0600"; \
    fi
  @mkdir -p -m 700 config/secrets
  @if [[ ! -e config/secrets/upstream-proxy-ca-key.pem && ! -L config/secrets/upstream-proxy-ca-key.pem ]]; then ./scripts/generate-upstream-proxy-ca-key.sh config/secrets/upstream-proxy-ca-key.pem; fi

server *args:
  PORT="${PORT:-38080}" ./scripts/restart-server.sh {{ args }}

restart-server *args:
  PORT="${PORT:-38080}" ./scripts/restart-server.sh {{ args }}

restart:
  ./scripts/restart-dev.sh

# Initialize the worktree development environment (name derived from the worktree).
dev-init *args:
  ./scripts/dev-init.sh {{ args }}

# Tear down the bound environment, or every orphaned one with --orphans; destructive, requires --yes.
dev-teardown *args:
  ./scripts/generate-go.sh --cached
  go run ./cmd/dev-init teardown {{ args }}

dev-recycle *args:
  ./scripts/dev-recycle.sh {{ args }}

dev-ctl *args:
  @./scripts/dev-ctl.sh {{ args }}

# Show the current worktree environment binding, addresses and init state.
slot-info *args:
  ./scripts/generate-go.sh --cached
  go run ./cmd/dev-init slot-info {{ args }}

# Open psql using the current worktree database and application schema.
[positional-arguments]
pg *args:
  @bash ./scripts/pg.sh "$@"

# Restart the Brain (oma-brain-dsh) in foreground using the bound environment when present.
restart-brain:
  ./oma-brain-dsh/scripts/restart.sh

restart-harness *args:
  bash ./scripts/restart-harness.sh {{ args }}

restart-tool-worker *args:
  bash ./scripts/restart-tool-worker.sh {{ args }}

# Restart frontend Vite dev server in foreground. Override with: PORT=4173 API_PORT=18080 just web
# Only stops listeners from this checkout; uses the next port when another checkout/process owns the requested port.
web:
  ./scripts/restart-web.sh

# Restart frontend Vite dev server in foreground. Override with: PORT=4173 API_PORT=18080 just restart-web
# Only stops listeners from this checkout; uses the next port when another checkout/process owns the requested port.
restart-web:
  ./scripts/restart-web.sh

# Restart weather MCP server in foreground. Override with: PORT=39091 WEATHER_MCP_PATH=/custom just weather-mcp

[positional-arguments]
test target="./..." *args: generate
  go test -count=1 "$@"

[positional-arguments]
test-integration target="./..." *args: generate
  go test -tags=integration -count=1 "$@"

verify-be *args:
  ./.agents/skills/verify-be/scripts/verify-be {{args}}

# Real E2B Memory Store lifetime. Skips without e2b.api_key. Uses config/config.yaml when present.
test-e2e-memory-sandbox: generate
  if [[ -z "${CONFIG_FILE:-}" && -f config/config.yaml ]]; then export CONFIG_FILE="$PWD/config/config.yaml"; fi; go test ./tests -tags e2e -count=1 -timeout 25m -run 'TestMemorySandbox'

# Regenerate DB mappers with the version pinned by go.mod's tool directive.
generate-yourbatis-mappers:
  ./scripts/generate-go.sh

# Run the repository's configured Go static-analysis and formatting checks.
lint: generate
  ./scripts/golangci-lint.sh run --config .golangci.yml ./...

dead-code: generate
  ./scripts/go-dead-code.sh

duplicates:
  ./scripts/check-duplicates.sh

complexity: go-complexity web-complexity

# Generate the stable code session JWT signing key. Example: just generate-code-session-jwt-key config/secrets/code-session-jwt-ed25519.pem
generate-code-session-jwt-key output:
  ./scripts/generate-code-session-jwt-key.sh "{{ output }}"

test-generate-code-session-jwt-key:
  ./scripts/tests/generate-code-session-jwt-key_test.sh

# Print the OpenSSH signing public key for GitHub without exposing the private key.
print-code-session-signing-public-key private_key_file: generate
  @go run ./cmd/code-session-signing-public-key "{{ private_key_file }}"

# Generate the stable CCRv2 MITM CA key. Example: just generate-upstream-proxy-ca-key config/secrets/upstream-proxy-ca-key.pem
generate-upstream-proxy-ca-key output:
  ./scripts/generate-upstream-proxy-ca-key.sh "{{ output }}"

test-generate-upstream-proxy-ca-key:
  ./scripts/tests/generate-upstream-proxy-ca-key_test.sh

# Generate a vault master KEK (base64 32 bytes). Example: just generate-vault-kek config/secrets/vault-kek
generate-vault-kek output:
  ./scripts/generate-vault-kek.sh "{{ output }}"

test-generate-vault-kek:
  ./scripts/tests/generate-vault-kek_test.sh

go-complexity: generate
  ./scripts/go-complexity.sh

web-build:
  cd web && bun run build

web-test:
  cd web && bun test

web-lint:
  cd web && bun run lint

web-complexity:
  cd web && bun run lint:complexity

web-lint-naming:
  cd web && bun run lint:naming

web-format:
  cd web && bun run format

web-format-check:
  cd web && bun run format:check

# Check every tracked file with the repository-pinned pre-commit hook.
large-files:
  ./scripts/pre-commit.sh run check-added-large-files --all-files

# Install the repository-managed pre-commit hook in the current Git clone.
hooks-install:
  ./scripts/pre-commit.sh install --install-hooks

# Run every configured pre-commit check against all tracked files.
hooks-run: generate
  ./scripts/pre-commit.sh run --all-files

[positional-arguments]
harness-bench *args: generate
  go run ./cmd/harness-bench "$@"

[positional-arguments]
harness-load *args: generate
  go run ./cmd/harness-load "$@"

model-regressions: generate
  go test -race -count=1 ./internal/harnessworker ./internal/harnesssupervisor -run '^TestQuintCounterexample'

schedule-gate: model-regressions
  go test -race -count=1 ./internal/harnessworker -run '^(TestJetStreamConsumerMaxAckPendingSupportsOverThousandInFlight|TestLargeScale256WorkerPullFanOutAndScaleChurn)$'
  go run ./cmd/harness-load -profile quick -mode all -lane mixed -check-baseline

harness-gate-pr: schedule-gate
  go test -count=1 ./cmd/harness-bench/...
  go run ./cmd/harness-bench run --profile smoke --seed 42 --timing prod-timing

harness-gate-nightly: generate
  go run ./cmd/harness-load -profile full -mode all -lane mixed -check-baseline
  go run ./cmd/harness-bench run --profile standard --seed 42 --timing prod-timing
  go run ./cmd/harness-bench run --profile infra-load --strategy quorum --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile infra-load --strategy jetstream-full --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile infra-load --strategy pg-failover --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile api-failover --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile oom --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile net-chaos --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile long-compaction --rps 6 --seed 42
  go run ./cmd/harness-bench run --profile provider-chaos --seed 42
  go run ./cmd/harness-bench run --profile chaos-load --rps 8 --seed 42

harness-gate-release shards="10": generate
  go run ./cmd/harness-bench run --profile standard --seed 42 --timing prod-timing
  go run ./cmd/harness-bench run --profile release --seed 42 --timing prod-timing --shards {{quote(shards)}}

model-check:
  bash scripts/check-harness-model.sh test

model-verify: model-check
  bash scripts/check-harness-model.sh verify

model-verify-routing:
  bash scripts/check-harness-model.sh test routing
  bash scripts/check-harness-model.sh verify routing

model-traces:
  node scripts/harness-traces.mjs run

model-traces-check:
  node --test scripts/harness-traces.test.mjs scripts/harness-search.test.mjs
  node scripts/harness-traces.mjs check

model-traces-update:
  node scripts/harness-traces.mjs update

model-traces-pg:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration -p 1 ./internal/db ./internal/harnessworker ./internal/harnesstranscript -run '^TestHarnessTrace' -v

model-search: generate
  node scripts/harness-search.mjs search

model-search-calibrate: generate
  node scripts/harness-search.mjs calibrate

model-search-replay path: generate
  node scripts/harness-search.mjs replay {{quote(path)}}

model-traces-calibrate: model-traces-pg
  node scripts/harness-trace-calibration.mjs

model-traces-outbox:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarnessTraceOutbox$' -v

model-token-batch:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_RECOVERY_BATCH=1 just test-integration ./internal/db -run '^TestHarnessRecoveryBatchPostgres$' -v

model-token-scale:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_RECOVERY_SCALE=1 just test-integration ./internal/db -run '^TestHarnessRecoveryScalePostgres$' -v

model-token-processes:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_RECOVERY_PROCESSES=4 just test-integration ./internal/db -run '^TestHarnessRecoveryProcessPostgres$' -v

model-token-mixed samples="400":
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_TOKEN_SAMPLES={{quote(samples)}} just test-integration ./internal/db -run '^TestHarnessTokenMixedPostgres$' -v

model-token-load samples="400":
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_TOKEN_SAMPLES={{quote(samples)}} just test-integration ./internal/db -run '^TestHarness(TokenLoad|TokenCycle|RecoveryLimits)Postgres$' -v

model-ledger-baseline samples="20":
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  HARNESS_LEDGER_SAMPLES={{quote(samples)}} just test-integration ./internal/db -run '^TestHarnessLedgerBaselinePostgres$' -v

model-traces-request-crash:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/harnessworker -run '^TestHarness(TraceRequestCrash|TokenRecoveryPostgres)$' -v

model-traces-soft-budget:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration -p 1 ./internal/db ./internal/harnessworker -run '^TestHarness(TraceSoftBudget|BudgetParkAfterLockPostgres)$' -v

model-traces-metering:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^(TestHarnessTraceMetering|TestHarnessMeteringGapPostgres|TestProviderCostSummaryMatchesBudgetPostgres)$' -v

model-traces-renewal:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceRenewal|(RenewAfterLock|ExpiredTarget|StartAfterLock|FinishAfterLock)Postgres)$' -v

model-traces-commit-unknown:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceCommitUnknown|UnstartedRetryBudgetPostgres|AbandonUnstartedPostgres|AbandonWhileCommittingPostgres)$' -v

model-sweep-pg:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/codesessions -run '^TestHarnessSweep' -v

model-traces-sticky:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarnessTraceStickyDispatch$' -v

model-traces-shard-outbox:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceShardOutbox|ShardOutboxConcurrentPostgres)$' -v

model-traces-compaction-queue:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceCompactionQueue|CompactionQueueConcurrentPostgres)$' -v

model-traces-budget-harness:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceBudgetHarness|BudgetConcurrentPostgres)$' -v

model-traces-subagent-wake:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceSubagentWake|SubagentWakeConcurrentPostgres)$' -v

model-traces-approval-execution:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceApprovalExecution|ApprovalExecutionConcurrentPostgres)$' -v

model-traces-queue-cancel:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceQueueCancel|QueueCancelConcurrentPostgres)$' -v

model-traces-main:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^TestHarness(TraceMain|TerminalErrorRequiresStartPostgres|StepRejectedSettlesWithoutModelStartPostgres|LLMRetryPersistenceAndResetPostgres)$' -v

model-traces-transcript-segments:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/harnesstranscript -run '^TestHarnessTraceTranscriptSegments$' -v

model-traces-execution:
  test -n "${TEST_MIGRATION_DATABASE_URL:?isolated PostgreSQL required}"
  just test-integration ./internal/db -run '^Test(HarnessTraceToolExecution|SandboxToolCallLate(OAuth|Object)Postgres)$' -v

# Audit all PostgreSQL Yourbatis SQL queries and indexes against an isolated PG 17 database.
sql-audit *args:
  go run ./cmd/oma-sql-audit {{ args }}
