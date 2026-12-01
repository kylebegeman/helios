#!/usr/bin/env bash
# Run a reviewed build, offline CLI check or fixture test in a disposable Mac lane.
set -euo pipefail
[[ $(uname -s) == Darwin && $# -gt 0 ]] || { echo "usage on macOS: lane/check-macos.sh <command> [args...]" >&2; exit 2; }
lane=${LOOM_LANE_TMP:-${LOOM_LANE_DATA:?set a Loom lane directory}}
[[ -d "$lane" && "$lane" = /* ]] || { echo "expected an absolute lane directory" >&2; exit 2; }
umask 077
scratch=$(mktemp -d "$lane/helios-check.XXXXXX")
# Darwin limits sockaddr_un paths to 104 bytes. Only the link lives outside the lane.
short=$(mktemp -d /tmp/h.XXXXXX)
trap 'rm -rf "$short" "$scratch"' EXIT
mkdir "$scratch"/{tmp,home,config,state}
ln -s "$scratch/tmp" "$short/t"
modcache=$(GOTOOLCHAIN=local GOPROXY=off go env GOMODCACHE)
cat > "$scratch/isolate.sb" <<'PROFILE'
(version 1)
(allow default)
(deny network*)
; Binding an unassigned test address must reach the kernel (EADDRNOTAVAIL).
; Accepting and connecting over IP remain restricted to loopback.
(allow network-bind)
(allow network-inbound (local ip "localhost:*"))
(allow network-outbound (remote ip "localhost:*"))
(allow network* (subpath (param "SCRATCH")))
(deny file-read* file-write*
  (subpath "/etc/bedrock") (subpath "/private/etc/bedrock")
  (subpath "/run/bedrock") (subpath "/private/var/run/bedrock")
  (subpath "/var/lib/bedrock") (subpath "/private/var/lib/bedrock")
  (subpath "/var/lib/bedrock-git") (subpath "/private/var/lib/bedrock-git")
  (subpath "/usr/local/lib/bedrock") (subpath (param "STATE"))
  (subpath (param "SSH")) (subpath (param "DOCKER")))
PROFILE
# env -i also clears opt-ins, proxy and notification settings and SSH agent access.
# Tests provide their own CLI flags/aliases. HOME contains their user defaults.
settings=()
case ${1##*/} in
  helios|bedrock)
    settings+=(HELIOS_STATE_DIR="$scratch/state" HELIOS_SOCKET="$short/t/absent.sock"
      HELIOS_TARGETS_FILE="$scratch/config/targets.json" HELIOS_BOOTSTRAP_DIR="$scratch/config/bootstrap")
    ;;
esac
env -i PATH="$PATH" HOME="$scratch/home" USER="$(id -un)" TMPDIR="$short/t" \
  XDG_CONFIG_HOME="$scratch/config" GOCACHE="$lane/helios-go-build" GOPATH="$scratch/go" \
  GOMODCACHE="$modcache" GOFLAGS=-p=4 GOTOOLCHAIN=auto GOPROXY=off GOTELEMETRY=off GODEBUG=netdns=go \
  GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 \
  DOCKER_HOST="unix://$short/t/no-docker.sock" "${settings[@]+"${settings[@]}"}" \
  /usr/bin/sandbox-exec -D "SCRATCH=$(cd "$scratch" && pwd -P)" \
  -D "STATE=$HOME/.bedrock" -D "SSH=$HOME/.ssh" -D "DOCKER=$HOME/.docker" \
  -f "$scratch/isolate.sb" "$@"
