# Helios 0.7.30

Existing webhook deployments pause on upgrade. Re-enroll each hook before
relying on the next push. This patch also changes which deployments need
a host operator, which backups Helios can prove are safe to restore, and
which storage it can delete.

## What changes for operators

- **Git deployments.** Helios records a hash of the signed push body in SQLite
  before dispatch. A retry of the same body receives HTTP 202, even after a
  failure or restart. A claim lasts for the enrollment's lifetime. An
  interruption can leave a claim without a deployment. Check
  `helios git webhooks` and `helios history` before manually deploying a
  freshly reviewed checkout. Distinct pushes can coalesce at the verified
  branch tip. [Git delivery and deployment](../features/deployment-sources.md)
- **Elevated workloads.** Git pushes, webhooks and `deploy --to` uploads
  require host operator approval if the proposed or active manifest grants
  a workload privilege or adds Linux capabilities. This includes cron and
  release jobs, and the update that removes an app's last privilege. On
  the host, review `helios deploy ./app --plan` and apply its exact
  `--digest`. Previously approved plans need a fresh review. Local deploys
  with restore files also bind the files' contents and destinations to the
  digest. Interrupted deployments missing the required approvals or file
  checksums need a fresh plan.
- **Storage holds.** An intact restic repository now stays at the provider
  for review, even when every visible snapshot is local. A local capture
  receipt establishes ownership of its snapshot only. At day 30 the sweep
  can expire an empty removed-app bucket with local capture history, or finish
  deleting one containing only provably local snapshot versions. Missing or
  abbreviated receipts, mutable S3 objects, incomplete listings, and unfinished
  uploads hold deletion. An explicit purge uses the same checks. Ordinary
  retention preserves foreign and imported captures and can defer pruning.
  Expect held buckets to keep incurring storage charges. Review holds with
  `helios storage` and keep expiry on hold across mixed host versions.
  [Storage watch](../features/storage-watch.md)
- **Restore and moves.** New captures for apps with credential dependencies
  carry a portable proof of the captured revision's values. Restore,
  checkpoint rollback and moves verify the chosen credentials before loading
  live data. Keep the original app values and the backup password used at
  capture. Take a fresh backup after rotating that password. Use generated,
  high-entropy app credentials. A legacy app capture with strong credentials
  requires its full local writer receipt, original revision and sealed history
  for same-host verification. Use independently verified machine recovery for
  weak or unverified legacy captures. App restore resolves a unique prefix in
  the app's snapshot inventory and pins the full ID. Even a full ID needs a
  readable inventory. [Machine recovery](../features/machine-recovery.md)
- **Target uploads.** `helios artifacts status --json` reports usage.
  `helios artifacts cleanup` previews eligible files and `--apply` checks
  again under lock. Managed files have a seven-day grace period. Unfinished
  operations, reservations, upgrade checkpoints and unavailable journals hold
  their inputs. Legacy uploads under `remote-artifacts` stay indefinitely.
  [Managed upload cleanup](../features/targets-and-bootstrap.md#inspect-and-clean-up-target-uploads)
- **Incident evidence and monitoring.** The daemon captures redacted local
  evidence when an incident opens, including on hosts without Loom. Each
  capture has 20 seconds and 256 KiB. A daily sweep expires evidence after
  30 days. `helios alerts review <id>` identifies late or partial evidence.
  Public watches with user information, queries or fragments are disabled.
  Replace them using the ID shown by `helios watch`. Public checks validate
  resolved destinations. Credentialed edge checks stay on the app's HTTPS
  route. [Monitoring](../../README.md)
- **Host access and manifests.** The daemon checks the local Unix peer's
  identity. Before its service group is assigned, the socket is owner-only.
  Manifest input is limited to 1 MiB and 64 levels of nesting. First-time
  generated recovery credentials need an interactive handoff. Helios filters
  its job records and alerts, but applications still need to protect what
  they emit to Docker and journald. [Security policy](../../SECURITY.md)
- **Release and bootstrap trust.** CLI upgrade and bootstrap downloads require
  a signed checksum list even with an explicit checksum. For production use
  of the standalone installer, leave both `HELIOS_SHA256` and `BEDROCK_SHA256`
  unset so it verifies the signature. Fresh bootstrap verifies the pinned
  bytes, version, platform, identity and state compatibility in a private
  directory on the installation filesystem before publishing the binary.
  [Bootstrap](../features/targets-and-bootstrap.md)

## Upgrade

1. Finish any move cutover. Check for active Helios operations, check app and
   backup health, and confirm the last successful machine backup on each host.
   Upgrade **personal-vps** first and verify it before **braintreelabs**.
2. On each host run `helios upgrade --version 0.7.30 --plan`, inspect the
   candidate and signer, then apply
   `helios upgrade --version 0.7.30 --digest <inspected-plan-digest>`. Check
   `helios version`, the upgrade receipt, the daemon, apps and edge.
3. List paused enrollments with `helios git webhooks`. At a terminal run
   `helios git webhook <app> --repo <repository> --branch <branch>` for each.
   Update its GitHub webhook secret and any read-only deploy key, then verify
   a fresh signed push. Machine-recovered enrollments need the same handoff.
4. Before moving data between hosts, upgrade the destination reader before
   producing new source captures, take fresh app and machine backups, and
   rehearse on the destination. A move with credential dependencies needs
   both rehearsal and final captures made with the new writer.
   [Safe moves](../features/safe-moves.md)

**Downgrading.** The webhook registration and delivery tables are additive
in state schema 1. This release crosses no secret-store lock-path boundary
from 0.7.29. A rollback needs its own inspected plan. Older receivers cannot
authenticate a re-enrolled webhook, older restore readers ignore the new
proof, and an older target needs its files uploaded again. Checkpoint and
journal compatibility alone do not restore these protections. Downloading an
unsigned pre-0.7.16 release with a checksum alone is refused.
[Compatibility and upgrades](../features/compatibility.md)

## Verification

Go 1.27.4 and OpenTelemetry 1.47.0 fix GO-2026-6859 and GO-2026-6974.
A reachable advisory or a scanner failure on any release platform holds
publication. On source commit `b9c0583`, the four Go advisory jobs reported
zero reachable vulnerabilities on Linux and macOS, amd64 and arm64. Format,
vet, tests, builds and the disposable Linux daemon recovery proof passed.
The isolated Mac `make check` also passed on the source changes. The separate
lane VM proofs were skipped for this release.
[Source CI](https://github.com/kylebegeman/helios/actions/runs/46764018514)

The release commit is `75cdc91a0c018cb167d5c9ff54c181b554dfd40e`. All six
jobs passed on that commit, including the disposable Linux daemon recovery
proof. Each of the four advisory logs reported zero reachable vulnerabilities.
[Release CI](https://github.com/kylebegeman/helios/actions/runs/46863660850)

All four Go 1.27.4 builds carry the tagged revision and `vcs.modified=false`.
The ARM64 Mac build reports `helios 0.7.30 (75cdc91a0c01, go1.27.4 darwin/arm64)`.
Each legacy `bedrock` binary is byte-identical to its `helios` counterpart.
The pinned Ed25519 signer
`SHA256:/63CRHxNsgYsxKBVy3TSHuIVNnY4y+y/Rx9w3bH0xnY` signed the checksum
list in the `helios-release` namespace. All ten draft assets were downloaded
and matched against the local SHA-256 values and GitHub's asset digests.
Fresh downloads from the published release passed the same digest and
signature checks. The tag resolves to the release commit.
[Published release](https://github.com/kylebegeman/helios/releases/tag/v0.7.30)

| Asset | SHA-256 |
|---|---|
| `SHA256SUMS` | `89065a9a3a63d0d1b4ab5bb9f600e89a29f53f77083c796158088799fec63961` |
| `SHA256SUMS.sig` | `9e1d01f2bb060c4f7ef5afd1ec74a763e1f1809c8f5fe1079282f412902b1b09` |
| `bedrock_0.7.30_darwin_amd64` | `6de828cfa81e4e09ce081ecf58d163ba6fc792163a89fe999b6231cd1b21133e` |
| `bedrock_0.7.30_darwin_arm64` | `f01363a8c191488d6c34343e07a591f6723433b53597b578f6c8b6756e20d206` |
| `bedrock_0.7.30_linux_amd64` | `1f261e483710d7cbec0b9f6391dd051817e4eed8c57bfe6e554dde77eb85fa97` |
| `bedrock_0.7.30_linux_arm64` | `1237ed6accb5deac35b614d32c8f626a3615f428b765b5e86c463e444bd5dd8e` |
| `helios_0.7.30_darwin_amd64` | `6de828cfa81e4e09ce081ecf58d163ba6fc792163a89fe999b6231cd1b21133e` |
| `helios_0.7.30_darwin_arm64` | `f01363a8c191488d6c34343e07a591f6723433b53597b578f6c8b6756e20d206` |
| `helios_0.7.30_linux_amd64` | `1f261e483710d7cbec0b9f6391dd051817e4eed8c57bfe6e554dde77eb85fa97` |
| `helios_0.7.30_linux_arm64` | `1237ed6accb5deac35b614d32c8f626a3615f428b765b5e86c463e444bd5dd8e` |

## Rollout

**personal-vps, 2 December 2026.** With zero operations open, the daemon
and edge were healthy and all 17 apps reported healthy. All 12 apps with
backups enabled had a successful recent backup. The machine backup finished
at 03:42 UTC, the 05:00 storage sweep succeeded, and an app backup completed
at 11:21 UTC using the current B2 integration. The earlier report of HTTP 401
on this host predates these successful checks.

The inspected plan selected the published Linux amd64 digest above. Applying
plan `9f91b92bc6392d405472bf1b` produced receipt
`op-20261202-112841-ptkl7`. Stage, switch, restart and verify succeeded.
The receipt records the pinned release signer. At 11:29 UTC the installed
version was `0.7.30 (75cdc91a0c01)`, the daemon was active, the edge check
passed, all 17 apps were healthy, and zero operations were open. The only
doctor warning concerned available OS updates. Two existing webhook
enrollments paused as expected. Both were re-enrolled later the same
morning, as described under Webhooks below.

**braintreelabs, 2 December 2026.** The first preflight held the host on
0.7.29. B2 returned HTTP 401 during the only backup-enabled app's 03:00 UTC
backup and again during the 05:00 storage sweep. The 03:30 machine backup
also failed. The operator rotated the two B2 credential fields using an
encrypted handoff to the destination. The destination kept its restic
password, endpoint and bucket prefix.

Both backups then succeeded against their existing repositories. The
`corbelo-staging` backup finished at 11:49:38 UTC with snapshot
`c6b818e5` and receipt `op-20261202-114921-d5kbn`. The machine backup
finished at 11:50:59 UTC with snapshot `38d58535` and receipt
`op-20261202-114938-szr23`. Both receipts and snapshot records were
verified before the upgrade. The earlier storage-sweep warning was still
open at the post-upgrade check.

With zero operations open, the inspected plan selected the signed Linux
amd64 build. Applying digest `9f91b92bc6392d405472bf1b` produced receipt
`op-20261202-115227-4yy4t` at 11:52:43 UTC. It records the pinned release
signer and success for staging, switching, restarting and verifying. The
host reported `0.7.30 (75cdc91a0c01)`, an active daemon, a passing edge
check, four healthy apps and zero open operations. The only doctor warning
concerned available OS updates. This host has no webhook enrollments.

**Webhooks.** Both personal-vps enrollments were re-enrolled at 11:58 UTC.
Enrollment needs a terminal, so `helios git webhook` ran under a
pseudo-terminal on the host. Its secret and deploy key went straight into
GitHub API calls and were never printed or written to disk.

- `kylebegeman`: the repository had been renamed to
  `kylebegeman/kylebegeman-dot-com`. Helios compares a push payload's
  `ssh_url` with the enrolled repository, so the hook was enrolled with the
  new SSH URL on branch `master`.
- `packrat`: enrolled as `git@github.com:kylebegeman/packrat.git` on `main`.

For each repository, the existing push webhook received the new signing
secret and a new read-only deploy key was added. The previous Helios deploy
key, whose private half the re-enrollment replaced, was removed. Each
repository now has exactly one deploy key.

GitHub ping deliveries to both hooks returned 200. Helios sends that only
after the signature and the new registration both verify. `helios git
webhooks` lists both enrollments without the pause note. The first push to
each repository will be the first fetch using the new deploy key.

**Mac CLI.** The operator CLI moved from 0.7.11 to the published darwin_arm64
build. Its SHA-256 matched the signed checksum list. Both `helios version`
and the `bedrock` symlink reported `0.7.30 (75cdc91a0c01)`.
