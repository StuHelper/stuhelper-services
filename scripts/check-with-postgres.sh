#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export GOWORK=off

is_pg_bin() {
  [[ -n "$1" && -x "$1/initdb" && -x "$1/pg_ctl" && -x "$1/postgres" ]]
}

pg_bin="${STUHELPER_TEST_PG_BIN:-}"
if [[ -z "$pg_bin" ]] && command -v pg_config >/dev/null 2>&1; then
  candidate="$(pg_config --bindir 2>/dev/null || true)"
  if is_pg_bin "$candidate"; then
    pg_bin="$candidate"
  fi
fi
if [[ -z "$pg_bin" ]] && initdb_path="$(command -v initdb)"; then
  candidate="$(dirname -- "$initdb_path")"
  if is_pg_bin "$candidate"; then
    pg_bin="$candidate"
  fi
fi
if [[ -z "$pg_bin" ]] && command -v dpkg-query >/dev/null 2>&1; then
  while IFS= read -r major; do
    candidate="/usr/lib/postgresql/$major/bin"
    if is_pg_bin "$candidate"; then
      pg_bin="$candidate"
      break
    fi
  done < <(dpkg-query -W -f='${Status} ${Package}\n' 'postgresql-[0-9]*' 2>/dev/null |
    awk '$1 == "install" && $2 == "ok" && $3 == "installed" && $4 ~ /^postgresql-[0-9]+$/ {
      sub(/^postgresql-/, "", $4)
      print $4
    }' | sort -rn)
fi
if ! is_pg_bin "$pg_bin"; then
  echo 'PostgreSQL server binaries not found. Set STUHELPER_TEST_PG_BIN to the directory containing initdb, pg_ctl and postgres.' >&2
  exit 1
fi
export STUHELPER_TEST_PG_BIN="$pg_bin"
"$pg_bin/postgres" --version

# Keep the socket path short and private, including when checks run concurrently.
task_dir="$(mktemp -d /tmp/stuhelper-services-check.XXXXXX)"
cleanup() {
  if "$pg_bin/pg_ctl" -D "$task_dir/data" status >/dev/null 2>&1; then
    "$pg_bin/pg_ctl" -D "$task_dir/data" -m immediate -w stop >/dev/null || return 1
  fi
  rm -rf -- "$task_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$task_dir/socket"
"$pg_bin/initdb" -D "$task_dir/data" --auth-local=trust --auth-host=reject \
  --locale-provider=builtin --builtin-locale=C.UTF-8 --encoding=UTF8 >/dev/null
if ! "$pg_bin/pg_ctl" -D "$task_dir/data" -l "$task_dir/server.log" \
  -o "-h '' -k $task_dir/socket -p 55439" -w start >/dev/null; then
  cat "$task_dir/server.log" >&2
  exit 1
fi

dsn="host=$task_dir/socket port=55439 user=$(id -un) dbname=postgres sslmode=disable"
export STUHELPER_MODERATION_TEST_DSN="$dsn"
export STUHELPER_NOTIFICATIONS_TEST_DSN="$dsn"
export STUHELPER_FAVORITES_TEST_DSN="$dsn"
export STUHELPER_INFORMATION_QUERY_TEST_DSN="$dsn"
export STUHELPER_SEARCH_TEST_DSN="$dsn"

if (($# == 0)); then
  set -- make check
fi
"$@"
