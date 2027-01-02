#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 1 ]]; then
  echo "usage: $0 <pg-base-url> [go test package/args...]" >&2
  exit 2
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

base_dsn="$1"
shift

admin_url="${base_dsn%%\?*}"
query_part=""
if [[ "$base_dsn" == *"?"* ]]; then
  query_part="?${base_dsn#*\?}"
fi
server_prefix="${admin_url%/*}"
admin_db="${admin_url##*/}"

pg_exec() {
  local target_db="$1"
  local sql="$2"
  if [[ -n "${PG_DOCKER_CONTAINER:-}" ]]; then
    docker exec "$PG_DOCKER_CONTAINER" psql -U "${PG_ADMIN_USER:-oma_ci}" -d "$target_db" -v ON_ERROR_STOP=1 -qc "$sql"
  elif command -v psql >/dev/null 2>&1; then
    psql "${server_prefix}/${target_db}${query_part}" -v ON_ERROR_STOP=1 -qc "$sql"
  else
    echo "psql not found and PG_DOCKER_CONTAINER not set" >&2
    exit 1
  fi
}

tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/oma-pg-integration.XXXXXX")"
cleanup() { rm -rf "$tmp_dir"; }
trap cleanup EXIT

"$repo_root/scripts/generate-upstream-proxy-ca-key.sh" "$tmp_dir/proxy-ca.pem" >/dev/null

shard_name="${PG_SHARD_DB:-oma_ci_shard_$$}"
if [[ ! "$shard_name" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]]; then
  echo "invalid PG_SHARD_DB identifier: $shard_name" >&2
  exit 2
fi
pg_exec "$admin_db" "DROP DATABASE IF EXISTS ${shard_name};"
pg_exec "$admin_db" "CREATE DATABASE ${shard_name};"
pg_exec "$shard_name" "CREATE EXTENSION IF NOT EXISTS pgcrypto;"

shard_dsn="${server_prefix}/${shard_name}${query_part}"
redis_url="${TEST_REDIS_URL:-redis://127.0.0.1:6379}"
s3_endpoint="${TEST_S3_ENDPOINT:-http://127.0.0.1:9000}"

cat > "$tmp_dir/config.yaml" <<EOF
env: dev
server:
  addr: 127.0.0.1:38080
database:
  url: ${shard_dsn}
redis:
  url: ${redis_url}
nats:
  url: nats://127.0.0.1:4222
storage:
  type: s3
  s3:
    endpoint: ${s3_endpoint}
    bucket: claude-files
    region: us-east-1
    access_key_id: minioadmin
    secret_access_key: minioadmin
    force_path_style: true
code_session:
  upstream_proxy_mitm_enabled: true
  upstream_proxy_ca_key_file: ${tmp_dir}/proxy-ca.pem
vault:
  master_key:
    local:
      version: 1
      kek: "rFF/9K42dW9xtX3zvE3rm6HzJshGCVntS62F2884M78="
EOF

export CONFIG_FILE="$tmp_dir/config.yaml"
export TEST_MIGRATION_DATABASE_URL="$shard_dsn"
export TEST_DATABASE_URL="$shard_dsn"
export TEST_RUNTIME_DATABASE_URL="$shard_dsn"
if [[ -n "${TEST_REDIS_URL:-}" ]]; then
  export REDIS_URL="$TEST_REDIS_URL"
fi

verify_args=()
while [[ $# -gt 0 && "$1" != "--" ]]; do
  verify_args+=("$1")
  shift
done
if [[ $# -gt 0 && "$1" == "--" ]]; then
  shift
fi

python3 "$repo_root/scripts/verify-go-test-json.py" "${verify_args[@]}" -- go test -tags=integration -count=1 -json "$@"
