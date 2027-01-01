#!/usr/bin/env bash
# Runs a command against a throwaway local Postgres and always stops it after.
# The data directory is kept (git-ignored) so that later runs start quickly.
# Every test creates and drops its own database.
#
#   scripts/with-postgres.sh go test ./...
#
# When TEST_DATABASE_URL is already set (as in CI) the command runs as is.
set -euo pipefail

if [[ -n "${TEST_DATABASE_URL:-}" ]]; then
  exec "$@"
fi

root="$(cd "$(dirname "$0")/.." && pwd)"
base="$root/.factory-scratch/postgres"
mkdir -p "$base"
# One user of the data directory at a time.
exec 9>"$base/lock"
flock 9

bin=""
if command -v initdb >/dev/null 2>&1; then
  bin="$(dirname "$(command -v initdb)")"
else
  for dir in $(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | sort -rV); do
    [[ -x "$dir/initdb" ]] && bin="$dir" && break
  done
fi
if [[ -z "$bin" ]]; then
  echo "Postgres server binaries not found. Install Postgres or set TEST_DATABASE_URL." >&2
  exit 1
fi

data="$base/data-$("$bin/postgres" --version | grep -oE '[0-9]+' | head -1)"
if [[ ! -f "$data/PG_VERSION" ]]; then
  "$bin/initdb" -D "$data" -U postgres -A trust -E UTF8 --no-sync >/dev/null
fi
port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
stop() { "$bin/pg_ctl" -D "$data" -m immediate -w stop >/dev/null 2>&1 || true; }
trap stop EXIT INT TERM
# The lock descriptor is closed for the server so it cannot outlive this script.
"$bin/pg_ctl" -D "$data" -w -l "$base/server.log" \
  -o "-p $port -c listen_addresses=127.0.0.1 -c unix_socket_directories='' -c fsync=off -c max_connections=400" start >/dev/null 9>&-

export TEST_DATABASE_URL="postgres://postgres@127.0.0.1:$port/postgres?sslmode=disable"
"$@" 9>&-
