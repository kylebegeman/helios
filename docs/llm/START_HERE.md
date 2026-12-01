# Helios task index

Read [AGENTS.md](../../AGENTS.md) first. Choose the row for the change. Treat
host, provider and release procedures in linked guides as source-only references
during local work. A command's `--plan` may fetch source or inspect the host.

| Task | Read first | Follow in source |
| --- | --- | --- |
| Commands, flags, local fallback, SSH and bootstrap | [Named targets and portable bootstrap](../features/targets-and-bootstrap.md) | `internal/cli/root.go`, `internal/cli/target.go`, `internal/remote`, `internal/bootstrap` |
| Daemon API, journal, operation approval or upgrades | [Compatibility and upgrades](../features/compatibility.md) | `internal/api`, `internal/kernel`, `internal/daemon/daemon.go`, `internal/state`, `internal/host` |
| Manifests, validation, workloads and schema | [Manifest editor schema](../../schema/README.md), [manifest examples](../../README.md#an-apps-manifest) | `internal/manifest`, `cmd/helios-schema`, `lane/fixtures` |
| Git push, webhook, preview or source capture | [Approved deployment sources](../features/deployment-sources.md) | `internal/gitdeploy`, `internal/app/deploy_source.go`, `internal/cli/preview.go` |
| Edge, routes, DNS, origin pulls or firewall | [Route sign-in](../../README.md#a-sign-in-in-front-of-a-route), [origin pulls](../../README.md#authenticated-origin-pulls), [security policy](../../SECURITY.md) | `internal/edge`, `internal/dns`, `internal/cloudflare`, `internal/host/webguard.go` |
| Secrets, storage credentials or other integrations | [Secrets](../../README.md#secrets) | `internal/secrets`, `internal/integration`, `internal/objectstore`, `internal/mail` |
| Backups, restores, storage, moves and rollback | [Machine recovery](../features/machine-recovery.md), [storage watch](../features/storage-watch.md), [safe moves](../features/safe-moves.md), [release safety](../features/release-safety.md) | `internal/restic`, `internal/app`, `internal/state` |
| Exec, one-off jobs and cron | [Command reference](../../README.md#commands) | `internal/cli/exec.go`, `internal/app/jobs.go`, `internal/daemon/schedule.go`, `internal/docker` |
| Peer mesh, alerts and incident delivery | [Peer watch](../features/peer-watch.md), [incident review](../operations/incident-review.md) | `internal/peer`, `internal/watch`, `internal/incident` |
| CI, performance, release verification | [Contributing](../../CONTRIBUTING.md), [performance](../technical/performance.md), [security policy](../../SECURITY.md) | `Makefile`, `.github/workflows/ci.yml`, `internal/release`; read release scripts only |

## Local verification

From the repo root in a macOS Loom lane, use the wrapper for each reviewed
command. It needs a local Go toolchain and module cache, and a writable lane
temporary or data directory. Each invocation gets fresh state. Go's build
cache persists inside the lane. The tests use loopback HTTP, Unix sockets and
local Git fixtures.

```sh
lane/check-macos.sh make build
lane/check-macos.sh bin/helios version
lane/check-macos.sh bin/helios check lane/fixtures/site --json
lane/check-macos.sh go test ./internal/manifest
lane/check-macos.sh make test
lane/check-macos.sh make check
```

The wrapper supplies a temporary home and TMPDIR, disables module downloads,
clears inherited settings and points Docker at an absent socket. It isolates
the state, daemon socket, targets and bootstrap settings for direct CLI calls.
On this Mac the age key and sealed bundles live under the temporary state
directory. Root on Linux uses `/etc/bedrock/secrets.key` even with another
state directory. Some host resources, including edge sockets and the Git
signer policy, have fixed paths. The Mac sandbox blocks access to the real
state trees and permits local fixture networking. Leave the daemon, SSH,
providers, Docker integration suite and lane VM out of this recipe.

For a new command, inspect `internal/cli` and its callees before choosing a
fixture. The offline manifest check above omits `--host`. Release downloads,
host setup, remote targets, daemon recovery on Linux and netfilter enforcement
are checked from source or through fakes here.

For a static app with a protected route, the bundled site exercises an ordinary
public route. Check a sanitized local copy of the app directory to validate
its own manifest and files. Run
`lane/check-macos.sh go test ./internal/edge -run 'Guard'` to check the generated
authorization rules against fixtures. The operator verifies the deployed
version, active edge configuration and actual access decisions on the host.
