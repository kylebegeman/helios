#!/usr/bin/env bash
# M4 on the lane: secrets pinned to revisions, a cron workload, a one-off
# command, and the two real personal apps brought up from their archives:
# almanac (a SQLite volume) and Story Writer (Postgres and an uploads
# volume from a backup), with the restored chapters counted.
#
# Needs: *.$LANE_DOMAIN -> the box, and the staging directory made by the
# session (sources without env files, and the archives), passed as $1. The
# archives are almanac-data.tar.gz, one story_writer_*.dump and one
# uploads_*.tar.gz; the lane configuration says how many chapters the dump holds
# and, optionally, one upload to fetch (LANE_STORY_DRAWING).
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
stage="${1:?usage: prove-m4.sh <staging dir with src/ and archives/>}"
# shellcheck source=lane/common.sh
. "$here/common.sh"
: "${LANE_DOMAIN:?set LANE_DOMAIN in the lane configuration; see ssh.env.example}"
: "${LANE_SITE_URL:?set LANE_SITE_URL in the lane configuration; see ssh.env.example}"
: "${LANE_STORY_CHAPTERS:?set LANE_STORY_CHAPTERS in the lane configuration; see ssh.env.example}"
# Where the almanac image keeps its database; the image decides, not the lane.
LANE_ALMANAC_DATA="${LANE_ALMANAC_DATA:-/var/lib/almanac}"
export LANE_DOMAIN LANE_SITE_URL LANE_STORY_CHAPTERS
run() { ssh "${ssh_opts[@]}" "$box" "$@"; }
put() { scp -q "${scp_opts[@]}" "$1" "$box:$2"; }
fetch() { curl -sS --max-time 30 "$@"; }
# The fixtures name lane.example.com; the box answers for $LANE_DOMAIN.
localize() { run "sed -i 's/lane\\.example\\.com/$LANE_DOMAIN/g' $*"; }
quiet() { grep -v '^  \.\.\.  ' ; }

echo "== build and install"
(cd "$here/.." && CGO_ENABLED=0 GOOS=linux GOARCH="$LANE_ARCH" go build -trimpath -o bin/bedrock-linux-$LANE_ARCH ./cmd/helios)
put "$here/../bin/bedrock-linux-$LANE_ARCH" /usr/local/bin/bedrock.new
run 'chmod 755 /usr/local/bin/bedrock.new && mv -f /usr/local/bin/bedrock.new /usr/local/bin/bedrock && bedrock daemon install >/dev/null && bedrock version'

echo "== copy the fixtures, the sources and the archives"
run 'mkdir -p /srv/lane/archives'
(cd "$here/fixtures" && COPYFILE_DISABLE=1 tar czf - hello) | run 'rm -rf /srv/lane/hello && tar xzf - -C /srv/lane 2>/dev/null'
localize /srv/lane/hello/helios.yaml
(cd "$stage/src" && COPYFILE_DISABLE=1 tar czf - story-writer almanac) | run 'rm -rf /srv/lane/story-writer /srv/lane/almanac && tar xzf - -C /srv/lane 2>/dev/null'
for f in "$stage"/archives/*; do put "$f" "/srv/lane/archives/$(basename "$f")"; done
dump=$(cd "$stage/archives" && ls story_writer_*.dump | head -1)
uploads=$(cd "$stage/archives" && ls uploads_*.tar.gz | head -1)
[[ -n "$dump" && -n "$uploads" ]] || { echo "M4 NOT proven: the archives need a story_writer_*.dump and an uploads_*.tar.gz" >&2; exit 1; }
run 'ls -la /srv/lane/archives'

echo "== start clean: remove the apps and their lane data if a previous run left them"
for a in hello almanac story-writer; do run "bedrock remove $a --data --yes >/dev/null 2>&1 || true"; done

echo "== secrets: the first set makes the machine's key"
run 'printf alpha | bedrock secret set hello SECRET_WORD' 2>&1 | sed 's/AGE-SECRET-KEY-1[A-Z0-9]*/AGE-SECRET-KEY-1.../'
run 'bedrock secret list hello; bedrock secret versions hello'

echo "== hello with a secret and a cron workload"
run 'bedrock deploy /srv/lane/hello --yes' | quiet | tail -8
first=$(fetch https://hello.$LANE_DOMAIN/)
echo "-- from the outside: $first"
case "$first" in *"secret alpha"*) ;; *) echo "M4 NOT proven: the secret didn't reach the app" >&2; exit 1 ;; esac

echo "== a new secret version, a new revision, then a rollback restores the old secret"
run 'printf beta | bedrock secret set hello SECRET_WORD >/dev/null && bedrock deploy /srv/lane/hello --yes' | quiet | tail -3
second=$(fetch https://hello.$LANE_DOMAIN/)
echo "-- from the outside: $second"
case "$second" in *"secret beta"*) ;; *) echo "M4 NOT proven: the new secret didn't reach the app" >&2; exit 1 ;; esac
run 'bedrock rollback hello --yes' | quiet | tail -3
third=$(fetch https://hello.$LANE_DOMAIN/)
echo "-- from the outside: $third"
case "$third" in *"secret alpha"*) ;; *) echo "M4 NOT proven: the rollback didn't restore the secrets version" >&2; exit 1 ;; esac

echo "== almanac from its archive"
run "cat > /srv/lane/almanac/helios.yaml <<'EOF'
app: almanac
description: A private API
owner: personal
workloads:
  web:
    kind: web
    build:
      context: .
    port: 8484
    routes:
      - host: api.$LANE_DOMAIN
      - host: go.$LANE_DOMAIN
    env:
      NODE_ENV: production
      HOST_API: api.$LANE_DOMAIN
      HOST_GO: go.$LANE_DOMAIN
      PUBLIC_SITE_URL: $LANE_SITE_URL
    secrets: [IP_HASH_SALT]
    health:
      path: /healthz
    mounts:
      - volume: data
        path: $LANE_ALMANAC_DATA
data:
  volumes:
    data:
      description: The SQLite database
checks:
  - url: https://api.$LANE_DOMAIN/healthz
EOF"
run 'head -c 32 /dev/urandom | base64 | bedrock secret set almanac IP_HASH_SALT >/dev/null'
run 'bedrock deploy /srv/lane/almanac --yes --restore-volume data=/srv/lane/archives/almanac-data.tar.gz' | quiet | tail -14
echo "-- from the outside: $(fetch -o /dev/null -w '%{http_code}' https://api.$LANE_DOMAIN/healthz) at https://api.$LANE_DOMAIN/healthz"

echo "== Story Writer from its backup"
run "cat > /srv/lane/story-writer/helios.yaml <<'EOF'
app: story-writer
description: A writing app
owner: personal
workloads:
  web:
    kind: web
    build:
      context: .
      args:
        DATABASE_URL: postgres://build:build@localhost:5432/build
    port: 3000
    routes:
      - host: storywriter.$LANE_DOMAIN
    env:
      NODE_ENV: production
      UPLOAD_DIR: /app/public/uploads
      MAX_UPLOAD_SIZE_MB: \"20\"
      EMAIL_DELIVERY_MODE: log
      ALLOW_PUBLIC_SIGNUP: \"false\"
      NEXT_PUBLIC_APP_URL: https://storywriter.$LANE_DOMAIN
    health:
      path: /
      timeout: 120s
    mounts:
      - volume: uploads
        path: /app/public/uploads
    resources:
      memory: 1g
data:
  postgres:
    version: \"16\"
  volumes:
    uploads:
      description: The drawings people upload
EOF"
run "bedrock deploy /srv/lane/story-writer --yes --restore-postgres /srv/lane/archives/$dump --restore-volume uploads=/srv/lane/archives/$uploads" | quiet | grep -v '^       | \(#\|=>\|npm\|added\|found\|>\|▲\|  \)' | tail -20
echo "-- from the outside: $(fetch -o /dev/null -w '%{http_code}' https://storywriter.$LANE_DOMAIN/) at https://storywriter.$LANE_DOMAIN/"
if [[ -n "${LANE_STORY_DRAWING:-}" ]]; then
  echo "-- an upload: $(fetch -o /dev/null -w '%{http_code} %{content_type} %{size_download} bytes' "https://storywriter.$LANE_DOMAIN$LANE_STORY_DRAWING")"
fi

echo "== the restored data, counted in the database"
run "bedrock psql story-writer -- -tAc \"select (select count(*) from story_chapters where archived_at is null) || ' chapters, ' || (select count(*) from stories) || ' stories, ' || (select count(*) from oc_characters) || ' characters'\""
chapters=$(run "bedrock psql story-writer -- -tAc 'select count(*) from story_chapters'")
[[ "$chapters" == "$LANE_STORY_CHAPTERS" ]] || { echo "M4 NOT proven: expected $LANE_STORY_CHAPTERS chapters, got $chapters" >&2; exit 1; }

echo "== a one-off command in the app's environment, with its database and secrets"
run "bedrock run story-writer web -- sh -c 'psql \"\$DATABASE_URL\" -tAc \"select count(*) from stories\" | sed s/\$/\ stories\ reachable\ from\ a\ one-off\ command/'" | quiet | tail -4
echo "-- and the app's own migration check, whose verdict is the app's (an older database may have been migrated with drizzle-kit push, so its journal is short):"
run 'bedrock run story-writer web -- npm run db:migrate:check' 2>&1 | quiet | grep -E "baseline|Pending|exited" || true
run 'bedrock jobs story-writer web --limit 2'

echo "== the cron workload ran"
sleep 75
run 'bedrock jobs hello tick --limit 3'
run 'bedrock jobs hello tick --limit 1 --json' | python3 -c 'import json,sys; runs=json.load(sys.stdin); assert runs and runs[0]["exit_code"]==0, runs; print("last tick:", runs[0]["output"].strip())'

echo "== ps"
run 'bedrock ps'
echo "M4 proven: secrets pinned to revisions, a cron job, a one-off command, almanac and Story Writer restored from their archives"
