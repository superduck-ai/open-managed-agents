#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd -P)"
CONFIG_PATH="$REPO_ROOT/.run/config.yaml"
ENV_FILE="$REPO_ROOT/.run/env.json"
STATE_FILE="$REPO_ROOT/.run/generated/state.json"
REPLICA_COUNT=3

INSTANCE=""
CLUSTER_INIT=0
REUSE_BUILD=0
START_LOCKED=0
FORWARD_ARGS=()

for arg in "$@"; do
  case "$arg" in
    1|2|3)
      if [[ -n "$INSTANCE" ]]; then
        echo "Specify at most one server instance (1, 2, or 3)" >&2
        exit 1
      fi
      INSTANCE="$arg"
      FORWARD_ARGS+=("$arg")
      ;;
    --cluster-init)
      CLUSTER_INIT=1
      FORWARD_ARGS+=("$arg")
      ;;
    --reuse-build)
      REUSE_BUILD=1
      FORWARD_ARGS+=("$arg")
      ;;
    --start-locked)
      START_LOCKED=1
      ;;
    *)
      echo "Usage: restart-server.sh [1|2|3] [--cluster-init] [--reuse-build]" >&2
      exit 1
      ;;
  esac
done

process_cwd() {
  local pid="$1"
  local output line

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

json_field() {
  sed -n "s/.*\"$2\": *\"\{0,1\}\([^\",]*\).*/\1/p" "$1" | head -n 1
}

previous_runtime_port() {
  local field="$1"
  [[ -f "$STATE_FILE" ]] || return 0
  sed -n "s/.*\"$field\": *\([0-9][0-9]*\).*/\1/p" "$STATE_FILE" | head -n 1
}

previous_server_ports() {
  [[ -f "$STATE_FILE" ]] || return 0
  { tr '\n' ' ' < "$STATE_FILE"; printf '\n'; } | sed -n 's/.*"api_server_ports": *\[\([^]]*\)\].*/\1/p' | tr ',' '\n' | sed -n 's/[^0-9]*\([0-9][0-9]*\).*/\1/p'
}

probe_free_ports() {
  local base="$1" count="$2"
  shift 2
  local excluded=" $* " offset port found=0
  for ((offset = 0; offset <= 200; offset++)); do
    port=$((base + offset))
    if [[ "$excluded" == *" $port "* ]]; then
      continue
    fi
    if [[ -z "$(lsof -nP -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null)" ]]; then
      printf '%s\n' "$port"
      excluded="$excluded$port "
      found=$((found + 1))
      if ((found == count)); then
        return
      fi
    fi
  done
  echo "No free loopback port from :$base" >&2
  exit 1
}

stop_previous_listener() {
  local port="$1" pid pids
  [[ -n "$port" ]] || return 0
  pids="$(lsof -nP -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null | sort -u || true)"
  [[ -n "$pids" ]] || return 0
  for pid in $pids; do
    if ! pid_is_from_current_repo "$pid"; then
      echo "Port :$port is owned by a process outside this worktree (pid $pid); leaving it running and selecting a free port" >&2
      return 0
    fi
  done
  echo "Stopping previous backend listener on :$port"
  kill $pids || true
  for _ in {1..20}; do
    [[ -z "$(lsof -nP -tiTCP:"$port" -sTCP:LISTEN 2>/dev/null)" ]] && return
    sleep 0.25
  done
  kill -9 $pids 2>/dev/null || true
}

instance_config_path() {
  local idx="$1"
  local candidate="$REPO_ROOT/.run/generated/config.server-${idx}.yaml"
  if [[ -f "$candidate" ]]; then
    printf '%s\n' "$candidate"
  else
    printf '%s\n' "$CONFIG_PATH"
  fi
}

wait_for_listener() {
  local pid="$1" port="$2" deadline=$((SECONDS + 180))
  while [[ -z "$(lsof -nP -a -p "$pid" -iTCP:"$port" -sTCP:LISTEN -t 2>/dev/null || true)" ]]; do
    if ! kill -0 "$pid" 2>/dev/null; then
      wait "$pid"
      exit 1
    fi
    if ((SECONDS >= deadline)); then
      echo "Backend did not bind :$port within 180 seconds" >&2
      exit 1
    fi
    sleep 0.1
  done
}

prefix_output() {
  local tag="$1" line
  while IFS= read -r line || [[ -n "$line" ]]; do
    printf '[%s] %s\n' "$tag" "$line"
  done
}

if [[ -f "$ENV_FILE" ]]; then
  ENV_NAME="$(json_field "$ENV_FILE" name)"
  if [[ -z "$ENV_NAME" ]]; then
    echo "Invalid environment binding: $ENV_FILE" >&2
    exit 1
  fi
  API_ROUTE="oma-${ENV_NAME}-api"
  CONFIG_PATH="$REPO_ROOT/.run/generated/config.yaml"
  if [[ ! -f "$CONFIG_PATH" ]]; then
    echo "Bound environment is missing generated config: $CONFIG_PATH" >&2
    echo "Run: just dev-init <init-file>" >&2
    exit 1
  fi
  if ! grep -q '"phase": "complete"' "$STATE_FILE" 2>/dev/null; then
    echo "Environment initialization is not complete; refusing to start the backend" >&2
    echo "Run: just dev-init <init-file>" >&2
    exit 1
  fi
  if ! command -v portless >/dev/null 2>&1; then
    echo "Bound environments route through portless; install it with: npm install -g portless" >&2
    exit 1
  fi
  portless proxy start --no-tls || {
    echo "Failed to start the portless proxy (sudo may be required once: sudo portless proxy start --no-tls)" >&2
    exit 1
  }
  BOUND=1
else
  if [[ -n "$INSTANCE" && "$INSTANCE" != 1 ]]; then
    echo "Multi-instance oma-server requires a bound environment (run just dev-init first)" >&2
    exit 1
  fi
  PORT="${PORT:-38080}"
  BOUND=0
fi

if [[ ! -f "$CONFIG_PATH" ]]; then
  echo "Required config file not found: $CONFIG_PATH" >&2
  echo "Create .run/ and copy config/config.example.yaml to .run/config.yaml" >&2
  exit 1
fi

export CONFIG_FILE="$CONFIG_PATH"

if [[ "$BOUND" -eq 0 ]]; then
  "$REPO_ROOT/scripts/generate-go.sh" --cached
  listening_pids() {
    lsof -nP -tiTCP:"$PORT" -sTCP:LISTEN 2>/dev/null | sort -u || true
  }
  pids="$(listening_pids)"
  if [[ -n "$pids" ]]; then
    echo "Stopping process(es) listening on :$PORT:"
    printf '  %s\n' $pids
    kill $pids || true
    for _ in {1..20}; do
      [[ -z "$(listening_pids)" ]] && break
      sleep 0.25
    done
    pids="$(listening_pids)"
    if [[ -n "$pids" ]]; then
      kill -9 $pids || true
    fi
  else
    echo "No process is listening on :$PORT"
  fi
  echo "Starting claude-api-server with $CONFIG_FILE in foreground"
  echo "Press Ctrl+C to stop"
  cd "$REPO_ROOT"
  exec go run ./cmd/oma-server
fi

SERVER_BINARY="$REPO_ROOT/tmp/dev-server/exe/open-managed-agents"
DEV_INIT_BINARY="$REPO_ROOT/tmp/dev-ctl/exe/dev-init"

run_dev_init() {
  if [[ "$REUSE_BUILD" -eq 1 && -x "$DEV_INIT_BINARY" ]]; then
    "$DEV_INIT_BINARY" "$@"
  else
    go run ./cmd/dev-init "$@"
  fi
}

if [[ "$START_LOCKED" -ne 1 ]]; then
  if [[ "$REUSE_BUILD" -ne 1 || ! -x "$SERVER_BINARY" ]]; then
    "$REPO_ROOT/scripts/generate-go.sh" --cached
    mkdir -p "$(dirname "$SERVER_BINARY")"
    SERVER_BUILD_TMP="${SERVER_BINARY}.tmp.$$"
    trap 'rm -f "$SERVER_BUILD_TMP"' EXIT
    (cd "$REPO_ROOT" && go build -o "$SERVER_BUILD_TMP" ./cmd/oma-server)
    mv -f "$SERVER_BUILD_TMP" "$SERVER_BINARY"
    trap - EXIT
  fi
  cd "$REPO_ROOT"
  if [[ "$REUSE_BUILD" -eq 1 && -x "$DEV_INIT_BINARY" ]]; then
    exec "$DEV_INIT_BINARY" start-locked bash "$SCRIPT_DIR/restart-server.sh" --start-locked ${FORWARD_ARGS[@]+"${FORWARD_ARGS[@]}"}
  fi
  exec go run ./cmd/dev-init start-locked bash "$SCRIPT_DIR/restart-server.sh" --start-locked ${FORWARD_ARGS[@]+"${FORWARD_ARGS[@]}"}
fi

if [[ "${OMA_START_LOCK_FD:-}" != 3 ]]; then
  echo "Missing backend startup lock" >&2
  exit 1
fi

prepare_full_cluster() {
  local old_ports=() old_port current_lb_port csv lb_port
  while IFS= read -r old_port; do
    [[ -n "$old_port" ]] && old_ports+=("$old_port")
  done < <(previous_server_ports)
  if [[ "${#old_ports[@]}" -gt 0 ]]; then
    for old_port in "${old_ports[@]}"; do
      stop_previous_listener "$old_port"
    done
  else
    stop_previous_listener "$(previous_runtime_port api_port)"
  fi
  current_lb_port="$(previous_runtime_port api_port)"
  SERVER_PORTS=()
  while IFS= read -r old_port; do
    [[ -n "$old_port" ]] && SERVER_PORTS+=("$old_port")
  done < <(probe_free_ports 40300 "$REPLICA_COUNT" "${current_lb_port:-0}")
  csv="$(IFS=,; echo "${SERVER_PORTS[*]}")"
  (cd "$REPO_ROOT" && run_dev_init set-runtime --api-server-ports "$csv")
  lb_port="$(previous_runtime_port api_port)"
  if [[ -z "$lb_port" ]]; then
    lb_port="${SERVER_PORTS[0]}"
  fi
  portless alias "$API_ROUTE" "$lb_port"
  echo "Backend LB URL: $(portless get "$API_ROUTE" --no-worktree 2>/dev/null || echo "http://${API_ROUTE}.localhost") (Caddy :$lb_port -> ${SERVER_PORTS[*]})"
}

SERVER_PORTS=()
if [[ -z "$INSTANCE" || "$CLUSTER_INIT" -eq 1 ]]; then
  prepare_full_cluster
else
  while IFS= read -r recorded_port; do
    [[ -n "$recorded_port" ]] && SERVER_PORTS+=("$recorded_port")
  done < <(previous_server_ports)
  if [[ "${#SERVER_PORTS[@]}" -lt "$REPLICA_COUNT" ]]; then
    prepare_full_cluster
  else
    target_idx=$((INSTANCE - 1))
    target_port="${SERVER_PORTS[$target_idx]}"
    stop_previous_listener "$target_port"
    if [[ -n "$(lsof -nP -tiTCP:"$target_port" -sTCP:LISTEN 2>/dev/null)" ]]; then
      current_lb_port="$(previous_runtime_port api_port)"
      replacement_port="$(probe_free_ports 40300 1 "${current_lb_port:-0}" "${SERVER_PORTS[@]}")"
      SERVER_PORTS[$target_idx]="$replacement_port"
      csv="$(IFS=,; echo "${SERVER_PORTS[*]}")"
      (cd "$REPO_ROOT" && run_dev_init set-runtime --api-server-ports "$csv")
      lb_port="$(previous_runtime_port api_port)"
      [[ -n "$lb_port" ]] && portless alias "$API_ROUTE" "$lb_port"
    fi
  fi
fi

cd "$REPO_ROOT"
if [[ -n "$INSTANCE" ]]; then
  PORT="${SERVER_PORTS[$((INSTANCE - 1))]}"
  CONFIG_FILE="$(instance_config_path "$INSTANCE")"
  export CONFIG_FILE
  echo "Starting oma-server-$INSTANCE on 127.0.0.1:$PORT with $CONFIG_FILE in foreground"
  echo "Press Ctrl+C to stop"
  "$SERVER_BINARY" 3>&- &
  SERVER_PID=$!
  trap 'kill -TERM "$SERVER_PID" 2>/dev/null || true' EXIT INT TERM
  wait_for_listener "$SERVER_PID" "$PORT"
  printf . >&3
  exec 3>&-
  wait "$SERVER_PID"
  exit
fi

echo "Starting $REPLICA_COUNT oma-server replicas in foreground (${SERVER_PORTS[*]})"
echo "Press Ctrl+C to stop"
SERVER_PIDS=()
cleanup_cluster() {
  if [[ "${#SERVER_PIDS[@]}" -gt 0 ]]; then
    kill -TERM "${SERVER_PIDS[@]}" 2>/dev/null || true
    wait "${SERVER_PIDS[@]}" 2>/dev/null || true
  fi
}
trap cleanup_cluster EXIT INT TERM

for ((idx = 1; idx <= REPLICA_COUNT; idx++)); do
  port="${SERVER_PORTS[$((idx - 1))]}"
  cfg="$(instance_config_path "$idx")"
  CONFIG_FILE="$cfg" "$SERVER_BINARY" 3>&- > >(prefix_output "oma-server-$idx") 2>&1 &
  pid=$!
  SERVER_PIDS+=("$pid")
  wait_for_listener "$pid" "$port"
done

printf . >&3
exec 3>&-
wait "${SERVER_PIDS[@]}"
