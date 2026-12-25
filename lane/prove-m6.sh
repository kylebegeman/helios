#!/usr/bin/env bash
# M6 on the lane: git push deploys almanac, and its DNS records appear and
# disappear with it; no app can reach another's network, nor the edge's
# admin API; a name that points at another machine stops a deploy until it
# is pointed here; a GitHub-style webhook deploys a push; bedrock deploy --to
# sends a working tree from this Mac.
#
# Needs the apps prove-m4.sh and prove-m5.sh leave behind, and almanac's
# repository on this Mac ($1, or LANE_ALMANAC_REPO in the lane configuration). It is
# cloned into a temporary directory and a lane manifest committed there;
# nothing is pushed anywhere but the box. Cloudflare's API is a lane
# fixture (fakeflare) the proof starts on the box; on the real machines the
# cloudflare integration holds a real token.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lane/common.sh
. "$here/common.sh"
: "${LANE_DOMAIN:?set LANE_DOMAIN in the lane configuration; see ssh.env.example}"
: "${LANE_ZONE:?set LANE_ZONE in the lane configuration; see ssh.env.example}"
: "${LANE_SITE_URL:?set LANE_SITE_URL in the lane configuration; see ssh.env.example}"
export LANE_DOMAIN LANE_ZONE LANE_SITE_URL
almanac_repo="${1:-${LANE_ALMANAC_REPO:?pass the almanac repository, or set LANE_ALMANAC_REPO in the lane configuration}}"
# Where the almanac image keeps its database; the image decides, not the lane.
LANE_ALMANAC_DATA="${LANE_ALMANAC_DATA:-/var/lib/almanac}"
LANE_ZONE_ID="zone-${LANE_ZONE//./-}" # the stand-in's id for the zone
run() { ssh "${ssh_opts[@]}" "$box" "$@"; }
put() { scp -q "${scp_opts[@]}" "$1" "$box:$2"; }
fetch() { curl -sS --max-time 30 "$@"; }
# The fixtures name lane.example.com; the box answers for $LANE_DOMAIN.
localize() { run "sed -i 's/lane\\.example\\.com/$LANE_DOMAIN/g' $*"; }
quiet() { grep -v '^  \.\.\.  ' | grep -v '^remote:   \.\.\.  ' ; }
fail() { echo "M6 NOT proven: $*" >&2; exit 1; }
# cf <method> <path> [json] talks to the Cloudflare stand-in on the box.
cf() { run "curl -s -X $1 -H \"Authorization: Bearer \$(cat /root/.lane-cloudflare-token)\" -H 'Content-Type: application/json' http://127.0.0.1:8788/client/v4$2 ${3:+-d '$3'}"; }
# records prints the stand-in's A records as name content comment.
records() { cf GET "/zones/$LANE_ZONE_ID/dns_records?per_page=100" | python3 -c 'import json,sys; [print(r["name"], r["content"], r.get("comment","")) for r in json.load(sys.stdin)["result"]]'; }

work="$(mktemp -d)"
push_key="$work/push-key"
ssh-keygen -q -t ed25519 -N "" -C "lane push key" -f "$push_key"
# The throwaway key stops working when the proof ends, however it ends.
trap 'run "bedrock git deny almanac \"$(cat "$push_key.pub")\"" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT
push_ssh=$(printf '%q ' ssh -i "$push_key" -o IdentityAgent=none -o IdentitiesOnly=yes -o BatchMode=yes -p "$PORT" -o "UserKnownHostsFile=$KNOWN_HOSTS" -o StrictHostKeyChecking=yes)

echo "== build and install; reconcile keeps the bedrock user that receives pushes"
(cd "$here/.." && CGO_ENABLED=0 GOOS=linux GOARCH="$LANE_ARCH" go build -trimpath -o bin/bedrock-linux-$LANE_ARCH ./cmd/helios \
  && CGO_ENABLED=0 GOOS=linux GOARCH="$LANE_ARCH" go build -trimpath -o bin/fakeflare-linux-$LANE_ARCH ./lane/fixtures/fakeflare \
  && go build -trimpath -o bin/bedrock ./cmd/helios)
put "$here/../bin/bedrock-linux-$LANE_ARCH" /usr/local/bin/bedrock.new
run 'mkdir -p /srv/lane/bin'
put "$here/../bin/fakeflare-linux-$LANE_ARCH" /srv/lane/bin/fakeflare.new
run 'chmod 755 /usr/local/bin/bedrock.new /srv/lane/bin/fakeflare.new && mv -f /usr/local/bin/bedrock.new /usr/local/bin/bedrock && mv -f /srv/lane/bin/fakeflare.new /srv/lane/bin/fakeflare && bedrock daemon install >/dev/null && bedrock version'
run 'bedrock host reconcile --yes' | quiet | grep -E "pushes|succeeded|failed"
run 'bedrock ps' | grep -q story-writer || fail "run prove-m4.sh and prove-m5.sh first"

echo "== lane fixture: a stand-in for Cloudflare's API; the token stays on the box"
run "set -e
[ -s /root/.lane-cloudflare-token ] || { umask 077; head -c 24 /dev/urandom | base64 | tr -d '/+=' > /root/.lane-cloudflare-token; }
docker rm -f lane-cloudflare >/dev/null 2>&1 || true
docker run -d --name lane-cloudflare -p 127.0.0.1:8788:8788 -e FAKEFLARE_TOKEN=\"\$(cat /root/.lane-cloudflare-token)\" -e FAKEFLARE_ZONES=$LANE_ZONE -v /srv/lane/bin/fakeflare:/fakeflare:ro alpine:3.21 /fakeflare >/dev/null
sleep 1
printf 'token=%s\napi=http://127.0.0.1:8788/client/v4\n' \"\$(cat /root/.lane-cloudflare-token)\" | bedrock integration set cloudflare"
cf POST /zones/$LANE_ZONE_ID/dns_records "{\"type\":\"A\",\"name\":\"*.$LANE_DOMAIN\",\"content\":\"$HOST\"}" >/dev/null
cf POST /zones/$LANE_ZONE_ID/dns_records "{\"type\":\"A\",\"name\":\"stale.$LANE_DOMAIN\",\"content\":\"$HOST\"}" >/dev/null
cf POST "/zones/$LANE_ZONE_ID/dns_records" "{\"type\":\"A\",\"name\":\"moved.$LANE_DOMAIN\",\"content\":\"198.51.100.7\",\"comment\":\"bedrock: hello on old-box\"}" >/dev/null
echo "-- the zone the stand-in serves:"; records

echo "== every app redeployed under isolation"
run 'rm -rf /srv/lane/hello /srv/lane/site'
(cd "$here/fixtures" && COPYFILE_DISABLE=1 tar czf - hello site) | run 'tar xzf - -C /srv/lane 2>/dev/null'
localize /srv/lane/hello/helios.yaml /srv/lane/site/helios.yaml
run "sed -i 's|    resources:\n      memory: 1g|&|' /srv/lane/story-writer/helios.yaml; grep -q 'tmpfs:' /srv/lane/story-writer/helios.yaml || sed -i 's|^    mounts:|    tmpfs: [/app/.next/cache]\n    mounts:|' /srv/lane/story-writer/helios.yaml; grep -B1 -A1 tmpfs /srv/lane/story-writer/helios.yaml"
for a in site hello story-writer; do
  run "bedrock deploy /srv/lane/$a --yes" | quiet | grep -E "running as|volume .* belongs|succeeded|failed"
done

echo "== git push deploys almanac, and its records appear"
# A fresh repository on the box, so the proof can run again.
run 'rm -rf /var/lib/bedrock-git/almanac.git'
run "bedrock git allow almanac '$(cat "$push_key.pub")'" | head -1
git clone -q --no-hardlinks "$almanac_repo" "$work/almanac"
cat > "$work/almanac/helios.yaml" <<EOF
app: almanac
description: A private API
owner: personal
repo: github.com/example/almanac
workloads:
  web:
    kind: web
    build:
      context: .
    port: 8484
    routes:
      - host: api.$LANE_DOMAIN
        dns: direct
      - host: go.$LANE_DOMAIN
        dns: direct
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
EOF
g() { git -C "$work/almanac" -c user.name=lane -c user.email=lane@bedrock "$@"; }
g add helios.yaml && g commit -q -m "lane: deploy with bedrock"
g remote add bedrock "bedrock@$HOST:almanac.git"
GIT_SSH_COMMAND="$push_ssh" g push bedrock HEAD:main 2>&1 | quiet | tail -8
commit=$(g rev-parse --short=12 HEAD)
echo "-- from the outside: $(fetch -o /dev/null -w '%{http_code}' https://api.$LANE_DOMAIN/healthz) at https://api.$LANE_DOMAIN/healthz"
running_commit() { run 'bedrock ls --json' | python3 -c 'import json,sys; print(next(a.get("commit","") for a in json.load(sys.stdin)["apps"] if a["name"]=="almanac"))'; }
[[ "$(running_commit)" == "$commit" ]] || fail "the running revision doesn't record the pushed commit $commit"
echo "-- almanac runs commit $commit"
echo "-- the records:"; records | grep -E "^(api|go)\.${LANE_DOMAIN//./\\.}" || fail "no records for almanac"
records | grep -q "^api.$LANE_DOMAIN $HOST bedrock: almanac on" || fail "api's record isn't bedrock's"

echo "== a push whose deploy fails is refused, and the running revision stays"
before=$(run 'bedrock ps' | awk '$1=="almanac" {print $3}')
sed -i.bak "s|  - url: https://api.$LANE_DOMAIN/healthz|  - url: https://api.$LANE_DOMAIN/not-a-page|" "$work/almanac/helios.yaml" && rm -f "$work/almanac/helios.yaml.bak"
g commit -q -am "lane: a check that fails"
if GIT_SSH_COMMAND="$push_ssh" g push bedrock HEAD:main >"$work/refused.log" 2>&1; then fail "a failing deploy was accepted"; fi
grep -E "fail |the push is refused|declined" "$work/refused.log" | head -4
after=$(run 'bedrock ps' | awk '$1=="almanac" {print $3}')
[[ "$before" == "$after" ]] || fail "the running revision changed from $before to $after"
echo "-- still running $after"
g reset -q --hard HEAD~1

echo "== the same key can't deploy another app, open a shell or run anything else"
as_key() { ssh -i "$push_key" -o IdentityAgent=none -o IdentitiesOnly=yes -o BatchMode=yes -p "$PORT" -o UserKnownHostsFile="$KNOWN_HOSTS" -o StrictHostKeyChecking=yes "bedrock@$HOST" "$@" 2>&1 </dev/null | tail -1 || true; }
refused=$(as_key "git-receive-pack 'site.git'"); echo "$refused"; [[ "$refused" == *"deploys almanac, not site"* ]] || fail "the key reached another app"
refused=$(as_key); echo "$refused"; [[ "$refused" == *"opens no shell"* ]] || fail "the key opened a shell"
refused=$(as_key "cat /etc/passwd"); echo "$refused"; [[ "$refused" == *"isn't something it runs"* ]] || fail "the key ran a command"

echo "== bedrock deploy --to sends this Mac's working tree, uncommitted change included"
echo "lane: sent without a commit" > "$work/almanac/LANE.md"
BEDROCK_SSH="$push_ssh" "$here/../bin/bedrock" deploy "$work/almanac" --to "bedrock@$HOST" 2>&1 | quiet | tail -3
rm -f "$work/almanac/LANE.md"

echo "== no app reaches another's network, nor the edge's admin API"
run 'bash -s' <<'PROBE'
set -u
apps="hello site almanac story-writer"
declare -A port=([hello]=8000 [site]=8080 [almanac]=8484 [story-writer]=3000 [postgres]=5432)
probe() { docker run --rm --network "container:$1" alpine:3.21 nc -z -w 2 "$2" "$3" >/dev/null 2>&1 && echo open || echo closed; }
serving() { docker ps --filter "label=bedrock.app=$1" --format '{{.Names}} {{.Label "bedrock.workload"}}' | awk '$2!="postgres" {print $1}' | grep -v -- '-job-' | head -1; }
containers() { docker ps --filter "label=bedrock.app=$1" --format '{{.Names}}' | grep -v -- '-job-'; }
ips() { docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$1"; }
bad=0; tried=0
for a in $apps; do
  from=$(serving "$a")
  [ "$(probe "$from" 127.0.0.1 "${port[$a]}")" = open ] || { echo "control: $a can't reach itself"; bad=1; }
  edge_ok=closed
  for ip in $(ips bedrock-edge); do [ "$(probe "$from" "$ip" 443)" = open ] && edge_ok=open; done
  [ "$edge_ok" = open ] || { echo "control: $a can't reach the edge on 443"; bad=1; }
  for b in $apps; do
    [ "$a" = "$b" ] && continue
    for c in $(containers "$b"); do
      p=${port[$b]}; case "$c" in *-postgres) p=5432 ;; esac
      for target in "$c" $(ips "$c"); do
        tried=$((tried + 1))
        if [ "$(probe "$from" "$target" "$p")" = open ]; then echo "REACHED: $a -> $c at $target:$p"; bad=1; fi
      done
    done
  done
  for ip in $(ips bedrock-edge); do
    tried=$((tried + 1))
    if [ "$(probe "$from" "$ip" 2019)" = open ]; then echo "REACHED: $a -> the edge's admin at $ip:2019"; bad=1; fi
  done
done
sw=$(serving story-writer)
[ "$(probe "$sw" bedrock-story-writer-postgres 5432)" = open ] || { echo "control: story-writer can't reach its own database"; bad=1; }
echo "$tried attempts from every app at every other app's containers and the edge's admin API; $([ $bad = 0 ] && echo none got through || echo SOME GOT THROUGH)"
echo "each app reached itself, its own database and the edge's web ports"
exit $bad
PROBE
run 'bedrock exposure' | tail -8

echo "== almanac removed: its records go with it"
run 'bedrock remove almanac --yes' | quiet | grep -E "record|forgotten"
records | grep -E "^(api|go)\.${LANE_DOMAIN//./\\.}" && fail "almanac's records survived its removal"
echo "-- no records for api or go.$LANE_DOMAIN; https://api.$LANE_DOMAIN/healthz answers $(fetch -o /dev/null -w '%{http_code}' https://api.$LANE_DOMAIN/healthz 2>/dev/null || true)"
run 'docker network ls --format "{{.Name}}"' | grep -q '^bedrock.edge.almanac$' && fail "almanac's edge network survived"

echo "== pushed again, almanac comes back with its records and its data"
g commit -q --allow-empty -m "lane: deploy again"
GIT_SSH_COMMAND="$push_ssh" g push bedrock HEAD:main 2>&1 | quiet | grep -E "made|succeeded|live"
records | grep -E "^(api|go)\.${LANE_DOMAIN//./\\.}"
echo "-- from the outside: $(fetch -o /dev/null -w '%{http_code}' https://api.$LANE_DOMAIN/healthz) at https://api.$LANE_DOMAIN/healthz"
run "bedrock run almanac web -- sh -c 'ls $LANE_ALMANAC_DATA'" | quiet | grep -E '^ +\| ' | head -3

echo "== a name at another machine stops a deploy until it is pointed here"
run "sed -i 's|      - host: hello.$LANE_DOMAIN|      - host: hello.$LANE_DOMAIN\n      - host: moved.$LANE_DOMAIN\n        dns: direct|' /srv/lane/hello/helios.yaml"
run 'bedrock deploy /srv/lane/hello --yes' 2>&1 | quiet | grep -E "fail dns|points elsewhere" | head -2 || true
run 'bedrock ps' | grep -q "hello  *web" || fail "hello stopped running"
run "bedrock dns point moved.$LANE_DOMAIN --yes" | quiet | grep -E "updated|points here"
run 'bedrock deploy /srv/lane/hello --yes' | quiet | grep -E "moved|succeeded|failed"
echo "-- from the outside: $(fetch https://moved.$LANE_DOMAIN/)"
echo "-- and when hello stops routing it, the record goes at retire:"
run "sed -i '/moved.$LANE_DOMAIN/,+1d' /srv/lane/hello/helios.yaml && bedrock deploy /srv/lane/hello --yes" | quiet | grep -E "record removed|succeeded|failed"
records | grep -q "^moved.$LANE_DOMAIN" && fail "moved.$LANE_DOMAIN's record survived hello dropping it"

echo "== bedrock dns, and its audit"
run 'bedrock dns'
run 'bedrock dns audit'
run 'bedrock dns audit --json' | python3 -c 'import json,os,sys; d=os.environ["LANE_DOMAIN"]; f=json.load(sys.stdin); assert any(x["host"]=="stale."+d for x in f), f; print("the audit found stale."+d+", which points here with nothing routed")'

echo "== a GitHub-style webhook deploys a push (the secret stays on the box)"
run 'rm -rf /srv/lane/upstream && mkdir -p /srv/lane/upstream && git init -q --bare --initial-branch=main /srv/lane/upstream/almanac.git'
GIT_SSH_COMMAND="$(printf '%q ' ssh "${ssh_opts[@]}")" g push -q "root@$HOST:/srv/lane/upstream/almanac.git" HEAD:main
run 'umask 077; bedrock git webhook almanac --repo file:///srv/lane/upstream/almanac.git 2>/root/.lane-webhook.out; awk "/Secret/ {print \$2}" /root/.lane-webhook.out > /root/.lane-webhook-secret; grep -v Secret /root/.lane-webhook.out; rm -f /root/.lane-webhook.out'
g commit -q --allow-empty -m "lane: deployed by a webhook"
GIT_SSH_COMMAND="$(printf '%q ' ssh "${ssh_opts[@]}")" g push -q "root@$HOST:/srv/lane/upstream/almanac.git" HEAD:main
hooked=$(g rev-parse HEAD)
run "python3 - <<'PY'
import hmac, hashlib, json, urllib.request
secret = open('/root/.lane-webhook-secret').read().strip()
body = json.dumps({'ref': 'refs/heads/main', 'after': '$hooked'}).encode()
def post(sig):
    req = urllib.request.Request('https://api.$LANE_DOMAIN/_bedrock/hook', data=body, method='POST', headers={'Content-Type': 'application/json', 'X-GitHub-Event': 'push', 'X-Hub-Signature-256': sig})
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            return r.status, r.read().decode().strip()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode().strip()
print('-- a wrong signature:', *post('sha256=' + '0' * 64))
print('-- the right one:', *post('sha256=' + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()))
PY"
deadline=$((SECONDS + 300))
until run 'bedrock git webhooks --json' | python3 -c "import json,sys; h=json.load(sys.stdin)[0]; sys.exit(0 if h.get('last_commit')=='${hooked:0:12}' and h.get('last_result') else 1)"; do
  (( SECONDS < deadline )) || fail "the webhook's deploy didn't finish in 5 minutes"
  sleep 5
done
run 'bedrock git webhooks'
run 'bedrock git webhooks --json' | python3 -c "import json,sys; h=json.load(sys.stdin)[0]; assert h['last_result']=='deployed', h" || fail "the webhook's deploy failed"
[[ "$(running_commit)" == "${hooked:0:12}" ]] || fail "the webhook's commit isn't running"
echo "-- almanac runs commit ${hooked:0:12}, which only the webhook announced"
run 'bedrock git webhook almanac --off; rm -f /root/.lane-webhook-secret'

echo "== history"
run 'bedrock history --limit 14'
echo "M6 proven: git push deploys almanac and a failing push is refused; its records appear and disappear with it; no app reaches another's network or the edge's admin; a name at another machine waits for bedrock dns point; a webhook deploys a push; bedrock deploy --to sends a working tree"
