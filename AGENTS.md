# Working on Helios

Helios is a Go CLI and host daemon in one executable. Both `helios` and
`bedrock` use the same SQLite journal, Unix socket and Bedrock host layout.
The daemon runs operations, manages Docker workloads and the Caddy edge, and
schedules backups and watches. Start with [the task index](docs/llm/START_HERE.md).

## Local work

- Use disposable state inside `$LOOM_LANE_TMP` or `$LOOM_LANE_DATA`. Read the
  command and its dependencies to find all paths first. Isolate the CLI state,
  socket, targets file, bootstrap journal, key, home and temporary directory.
  Never read or write real Helios state, including `/etc/bedrock`, `/run/bedrock`
  and `/var/lib/bedrock`. The [Mac verification recipe](docs/llm/START_HERE.md#local-verification)
  covers fixture checks.
- Keep every operation local. Never pass `--target`, use SSH, or contact a real
  machine, DNS zone, bucket, mail or alert service. Use fakes for Cloudflare,
  Backblaze B2, S3, SMTP, Pushover, ntfy and Loom. A plan, a read-only command,
  bootstrap resume or an omitted target can still use the network or Docker.
- Leave release scripts (including `scripts/install-release.sh`), tags and
  signing keys alone. Read release code and public verification fixtures only.
- Leave the lane VM to its owner. Never run `make lane-up`, `make lane-proof`,
  `make lane-reset` or `make lane-down`. Check a Docker test's ownership,
  cleanup and image availability before enabling `BEDROCK_DOCKER_TESTS`.
  Leave other containers and Docker itself running. Netfilter execution needs Linux.
- Commit each independent change locally. Never push. Development targets
  `next`. Fixes ship as 0.7.x patches through the maintainer's release process.

## Build and test

`make build` builds the host binary and compatibility copy in `bin/`.
`make test` runs the Go tests. Use the patched toolchain selected in
[go.mod](go.mod), with dependencies already cached for offline work.
`make check` adds Bash syntax checks, ShellCheck if installed, Python 3 lane
fixture tests and syntax checks, gofmt and go vet. These targets are defined
in [Makefile](Makefile) and [lane/check.sh](lane/check.sh). Run fixture tests
inside the isolation described in the task index. Operator examples in
[README.md](README.md) describe managed machines.
