#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
cd "$REPO_ROOT"

REPLICA_COUNT=3
INSTANCE=""
REUSE_BUILD=0
RECIPE_ONLY=0
FROM_CLUSTER=0

for arg in "$@"; do
  case "$arg" in
    --recipe)
      RECIPE_ONLY=1
      ;;
    --from-cluster)
      FROM_CLUSTER=1
      ;;
    1|2|3)
      if [[ -n "$INSTANCE" ]]; then
        echo "Specify at most one worker instance (1, 2, or 3)" >&2
        exit 1
      fi
      INSTANCE="$arg"
      ;;
    --reuse-build)
      REUSE_BUILD=1
      ;;
    *)
      echo "Usage: restart-harness.sh [--recipe] [1|2|3] [--reuse-build]" >&2
      exit 1
      ;;
  esac
done

BINDING=.run/env.json
CONFIG_FILE="$REPO_ROOT/.run/config.yaml"
BOUND=0
if [[ -f "$BINDING" ]]; then
  CONFIG_FILE="$REPO_ROOT/.run/generated/config.yaml"
  BOUND=1
fi
export CONFIG_FILE

WORKER_RECIPE="$(bun -e '
  try {
    const cfg = Bun.YAML.parse(await Bun.file(process.env.CONFIG_FILE).text());
    const enabled = cfg?.environment_runner?.cloud_harness;
    if (enabled !== undefined && typeof enabled !== "boolean") throw new Error();
    console.log(enabled ? "restart-harness" : "restart-brain");
  } catch {
    console.error("Cannot read environment_runner.cloud_harness from " + process.env.CONFIG_FILE);
    process.exit(1);
  }
')"
if [[ "$RECIPE_ONLY" -eq 1 ]]; then
  printf '%s\n' "$WORKER_RECIPE"
  exit
fi
if [[ "$WORKER_RECIPE" != restart-harness ]]; then
  echo "Enable environment_runner.cloud_harness and restart the backend before starting the Harness Worker." >&2
  exit 1
fi

if [[ "$BOUND" -eq 1 ]]; then
  if ! grep -q '"phase": "complete"' .run/generated/state.json 2>/dev/null; then
    echo "Environment initialization is not complete; run just dev-init before starting the Harness Worker." >&2
    exit 1
  fi
  API_ROUTE="$(bun -e '
    const binding = await Bun.file(".run/env.json").json();
    if (typeof binding.name !== "string" || !binding.name) process.exit(1);
    console.log("oma-" + binding.name + "-api");
  ')"
  OMA_API_URL="$(portless get "$API_ROUTE" --no-worktree)"
else
  if [[ -n "$INSTANCE" && "$INSTANCE" != 1 ]]; then
    echo "Multi-instance oma-harness-worker requires a bound environment (run just dev-init first)" >&2
    exit 1
  fi
  OMA_API_URL="${OMA_API_URL:-$(bun -e '
    const cfg = Bun.YAML.parse(await Bun.file(process.env.CONFIG_FILE).text());
    const address = cfg.server?.addr ?? "127.0.0.1:38080";
    console.log("http://" + (address.startsWith(":") ? "127.0.0.1" : "") + address);
  ')}"
fi

process_cwd() {
  local pid="$1" output line
  output="$(lsof -a -p "$pid" -d cwd -Fn 2>/dev/null || true)"
  while IFS= read -r line; do
    if [[ "$line" == n* ]]; then
      printf '%s\n' "${line#n}"
      return
    fi
  done <<< "$output"
}

pid_is_from_current_repo() {
  local pid="$1" cwd
  cwd="$(process_cwd "$pid")"
  [[ -n "$cwd" ]] && [[ "$(git -C "$cwd" rev-parse --show-toplevel 2>/dev/null)" == "$REPO_ROOT" ]]
}

stop_matching_workers() {
  local target_instance="${1:-}" pid command matched pids=()
  while read -r pid command; do
    [[ -n "$pid" && "$pid" != "$$" && "$pid" != "${PPID:-0}" ]] || continue
    matched=0
    case "$command" in
      *"/tmp/dev-harness/exe/oma-harness-worker"*)
        if [[ -z "$target_instance" || " $command " == *" -instance $target_instance "* ]]; then
          matched=1
        fi
        ;;
      *"restart-harness.sh"*)
        if [[ -z "$target_instance" || " $command " == *" $target_instance "* || "$command" == *" $target_instance" ]]; then
          matched=1
        fi
        ;;
    esac
    if [[ "$matched" -eq 1 ]] && pid_is_from_current_repo "$pid"; then
      pids+=("$pid")
    fi
  done < <(ps -axo pid=,command=)
  [[ "${#pids[@]}" -gt 0 ]] || return 0
  kill -TERM "${pids[@]}" 2>/dev/null || true
  for _ in {1..20}; do
    local alive=0
    for pid in "${pids[@]}"; do
      if kill -0 "$pid" 2>/dev/null; then
        alive=1
        break
      fi
    done
    [[ "$alive" -eq 0 ]] && return 0
    sleep 0.25
  done
  kill -9 "${pids[@]}" 2>/dev/null || true
}

WORKER_BINARY="$REPO_ROOT/tmp/dev-harness/exe/oma-harness-worker"
if [[ "$REUSE_BUILD" -ne 1 || ! -x "$WORKER_BINARY" ]]; then
  ./scripts/generate-go.sh --cached
  mkdir -p "$(dirname "$WORKER_BINARY")"
  WORKER_BUILD_TMP="$WORKER_BINARY.tmp.$$"
  trap 'rm -f "$WORKER_BUILD_TMP"' EXIT
  go build -o "$WORKER_BUILD_TMP" ./cmd/oma-harness-worker
  mv -f "$WORKER_BUILD_TMP" "$WORKER_BINARY"
  trap - EXIT
fi

prefix_output() {
  local tag="$1" line
  while IFS= read -r line || [[ -n "$line" ]]; do
    printf '[%s] %s\n' "$tag" "$line"
  done
}

run_worker_loop() {
  local instance_arg="$1"
  local extra_args=()
  if [[ -n "$instance_arg" ]]; then
    local state_dir="$REPO_ROOT/tmp/dev-harness/ctl"
    local cache_dir="$REPO_ROOT/tmp/dev-harness/cache/worker-${instance_arg}"
    if [[ "$BOUND" -eq 1 ]]; then
      state_dir="$REPO_ROOT/.run/generated/ctl"
      cache_dir="$REPO_ROOT/.run/generated/harness-cache/worker-${instance_arg}"
    fi
    mkdir -p "$state_dir" "$cache_dir"
    extra_args=(-instance "$instance_arg" -state-file "$state_dir/worker-${instance_arg}.json" -cache-dir "$cache_dir")
  fi
  WORKER_PID=
  stop_worker() {
    if [[ -n "$WORKER_PID" ]]; then
      kill -TERM "$WORKER_PID" 2>/dev/null || true
      wait "$WORKER_PID" 2>/dev/null || true
    fi
    exit
  }
  trap stop_worker INT TERM
  while :; do
    local started_at=$SECONDS
    sh -c '
      printf "harness worker process started pid=%s\n" "$$"
      exec "$@"
    ' oma-harness-worker "$WORKER_BINARY" -api-url "$OMA_API_URL" -serve ${extra_args[@]+"${extra_args[@]}"} &
    WORKER_PID=$!
    local status=0
    wait "$WORKER_PID" || status=$?
    printf 'harness worker process exited pid=%s status=%s elapsed=%ss\n' "$WORKER_PID" "$status" "$((SECONDS - started_at))"
    WORKER_PID=
    [[ "$status" -eq 0 ]] || sleep 1
  done
}

if [[ -n "$INSTANCE" ]]; then
  if [[ "$FROM_CLUSTER" -ne 1 ]]; then
    stop_matching_workers "$INSTANCE"
  fi
  run_worker_loop "$INSTANCE"
  exit
fi

stop_matching_workers ""
if [[ "$BOUND" -eq 0 ]]; then
  run_worker_loop "1"
  exit
fi

echo "Starting $REPLICA_COUNT oma-harness-worker replicas in foreground"
echo "Press Ctrl+C to stop"
LAUNCHER_PIDS=()
cleanup_cluster() {
  if [[ "${#LAUNCHER_PIDS[@]}" -gt 0 ]]; then
    kill -TERM "${LAUNCHER_PIDS[@]}" 2>/dev/null || true
    wait "${LAUNCHER_PIDS[@]}" 2>/dev/null || true
    LAUNCHER_PIDS=()
  fi
}
trap cleanup_cluster EXIT
trap 'cleanup_cluster; exit 0' INT TERM

for ((idx = 1; idx <= REPLICA_COUNT; idx++)); do
  bash "$REPO_ROOT/scripts/restart-harness.sh" "$idx" --reuse-build --from-cluster > >(prefix_output "oma-harness-$idx") 2>&1 &
  LAUNCHER_PIDS+=("$!")
done

wait "${LAUNCHER_PIDS[@]}"
