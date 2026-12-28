#!/usr/bin/env bash
# Migrates a real PostgreSQL with the image, run as production runs it: non-root,
# read-only root filesystem, no capabilities. Run it through mise, which has the
# database.
set -euo pipefail

image=${1:?usage: smoke-test-image.sh IMAGE}

work=$(mktemp -d /tmp/migrate-smoke.XXXXXX)
finish() {
  if [ -f "$work/data/postmaster.pid" ]; then
    pg_ctl -D "$work/data" -m immediate stop >/dev/null || true
  fi
  rm -rf "$work"
}
trap finish EXIT

initdb --pgdata "$work/data" --username postgres --auth trust --encoding UTF8 --no-locale --no-sync >"$work/log"
mkdir "$work/socket"
pg_ctl -D "$work/data" -l "$work/log" -w \
  -o "-k $work/socket -c listen_addresses= -c fsync=off" start >/dev/null || {
  cat "$work/log"
  exit 1
}
psql -X -q -v ON_ERROR_STOP=1 -h "$work/socket" -U postgres <<'SQL'
CREATE ROLE app_owner LOGIN;
CREATE ROLE app_server LOGIN;
CREATE DATABASE application OWNER app_owner;
SQL
user=$(docker image inspect --format '{{.Config.User}}' "$image")
test "$user" = '65532:65532'
# The image's user has to reach the socket.
chmod 755 "$work" "$work/socket"

run() {
  docker run --rm --read-only --cap-drop ALL \
    --security-opt no-new-privileges --network none \
    --volume "$PWD/example/migrations:/migrations:ro" \
    --volume "$work/socket:/socket" \
    --env 'DATABASE_URL=postgres://app_owner@/application?host=/socket' \
    "$image"
}
first=$(run)
second=$(run)
echo "$first"
echo "$second"
test "$first" = 'applied 0001_first_tables'
test "$second" = 'nothing to apply'
