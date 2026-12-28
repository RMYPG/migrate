#!/usr/bin/env bash
# Checks the migrations of an application's commit HEAD against an older commit:
# no file of the older one changed, the new ones follow the SQL rules, and all of
# them run on a real PostgreSQL, first the older commit's and then HEAD's.
#
# usage: check.sh REPOSITORY DIRECTORY BASE OWNER [ROLE...]
#
# BASE is a commit that HEAD contains. DIRECTORY is seen from the repository's
# root. OWNER will own the database, and each ROLE exists beside it, as on the
# platform. Run it through mise, which has the tools.
set -euo pipefail

if [ $# -lt 4 ]; then
  echo 'usage: check.sh REPOSITORY DIRECTORY BASE OWNER [ROLE...]' >&2
  exit 2
fi
repository=$1 directory=${2%/} base=$3 owner=$4
shift 4
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

fail() {
  echo "check: $*" >&2
  exit 1
}

for role in "$owner" "$@"; do
  [[ $role =~ ^[a-z_][a-z0-9_]*$ ]] || fail "$role is not the name of a role"
done

work=$(mktemp -d /tmp/migrate-check.XXXXXX)
finish() {
  if [ -f "$work/data/postmaster.pid" ]; then
    pg_ctl -D "$work/data" -m immediate stop >/dev/null || true
  fi
  rm -rf "$work"
}
trap finish EXIT

in_repository() { git -C "$repository" "$@"; }

# HEAD's history has to hold BASE. In a clone that is too shallow this fails.
in_repository merge-base --is-ancestor "$base" HEAD ||
  fail "HEAD does not contain $base"

# extract COMMIT TO writes the SQL files of a commit to the directory TO.
extract() {
  local commit=$1 to=$2 path
  mkdir "$to"
  in_repository ls-tree -z --format='%(objectmode) %(path)' --full-tree "$commit" -- "$directory/" >"$work/paths"
  while read -r -d '' mode path; do
    case ${path,,} in
      *.sql)
        # The text of a link can be the text of the file it takes the place of.
        [ "$commit" != HEAD ] || [ "$mode" = 100644 ] || [ "$mode" = 100755 ] || fail "$path is not a plain file"
        in_repository show "$commit:$path" >"$to/${path##*/}"
        ;;
      # The migrate command refuses the directory that holds one.
      *.go) [ "$commit" != HEAD ] || fail "$path: a migration is SQL" ;;
    esac
  done <"$work/paths"
}
extract "$base" "$work/before"
extract HEAD "$work/after"

# A wrong DIRECTORY would find nothing to refuse, and pass.
[ -n "$(ls -A "$work/after")" ] || fail "no SQL files in $directory"

echo '== Released files'
added=()
for file in "$work/after"/*; do
  [ -e "$work/before/${file##*/}" ] || added+=("${file##*/}")
done
changed=()
for file in "$work/before"/*; do
  [ -e "$file" ] || continue
  cmp -s "$file" "$work/after/${file##*/}" || changed+=("${file##*/}")
done
if [ ${#changed[@]} -gt 0 ]; then
  printf 'changed, renamed or deleted: %s\n' "${changed[@]}"
  fail 'a released migration stays as it is: bring it back, and write a new one'
fi
echo "unchanged; ${#added[@]} new"

status=0
if [ ${#added[@]} -gt 0 ]; then
  echo '== SQL rules'
  (cd "$work/after" && squawk --config "$here/squawk.toml" "${added[@]}") || status=1
fi

echo '== A real run'
(cd "$here" && go build -o "$work/migrate" ./cmd/migrate)
initdb --pgdata "$work/data" --username postgres --auth trust --encoding UTF8 --no-locale --no-sync >"$work/log"
pg_ctl -D "$work/data" -l "$work/log" -w \
  -o "-k $work -c listen_addresses= -c fsync=off" start >/dev/null || {
  cat "$work/log"
  fail 'PostgreSQL did not start'
}
{
  for role in "$owner" "$@"; do
    echo "CREATE ROLE $role LOGIN;"
  done
  # As CloudNativePG leaves a new database: only its owner may connect.
  echo "CREATE DATABASE application OWNER $owner;"
  echo 'REVOKE CONNECT ON DATABASE application FROM PUBLIC;'
} | psql -X -q -v ON_ERROR_STOP=1 -h "$work" -U postgres

migrate() {
  DATABASE_URL="postgres://$owner@/application?host=$work" "$work/migrate" -dir "$1"
}
if [ -n "$(ls -A "$work/before")" ]; then
  echo '-- what is released'
  migrate "$work/before" || fail 'the released migrations do not run'
fi
echo '-- with what is new'
migrate "$work/after" || fail 'the new migrations do not run on a database that has the released ones'

[ "$status" -eq 0 ] || fail 'the SQL rules refuse a new migration'
echo '== All checks passed'
