# Helios 0.7.32

This patch lets backup retention clear old snapshots again on hosts that
already took backups with a release before 0.7.10. Since 0.7.30, `helios
backups` said "retention deferred" there, every snapshot stayed and the
storage kept growing. The backups themselves were good. Apps need no
redeployment.

## What changes for operators

- **Old snapshots go again.** Retention removes only snapshots that this host
  recorded taking. Releases before 0.7.10 recorded the first eight characters
  of a snapshot's ID, and since 0.7.30 such a record counted for nothing. One
  of those snapshots in a daily, weekly or monthly slot held back all
  clearing. One that was due to go held back the prune that frees the space.
  A short record now counts when the log of a backup on this host names the
  same snapshot. It stands for the one taken at the recorded time, to the
  millisecond, if no other ID under the policy starts with the same eight
  characters.
  [Backups that restore](../../README.md#backups-that-restore)
- **The next backup catches up.** The first good backup of each affected app,
  and of the machine itself, removes what the policy would have removed in the
  meantime. The policy is the same as before: 7 daily, 4 weekly and 6 monthly
  snapshots, unless the manifest sets its own `keep`. A repository without a
  full prune in the last week gets one right after, which can take up to an
  hour. Other backups, drills and deploys wait behind it. The alert about
  deferred retention closes once nothing else holds it back.
- **What still holds retention back.** A snapshot from another host, one that
  is on record only through a machine recovery, and one without a record, such
  as one whose backup failed after taking it on a release before 0.7.29. A
  short record counts for nothing without a time, or when no backup on this
  host logged its snapshot. `helios backups` names the reason, as before.
- **Removed apps.** A bucket that a removed app left behind is still held for
  review when a snapshot in it has only a short record.
  [Storage watch](../features/storage-watch.md)

## Upgrade

1. Check for active operations, check app and backup health, and confirm the
   last successful machine backup on each host.
2. Look for "retention deferred" in `helios backups`. Those apps, and the
   machine if it is listed, lose their surplus snapshots at their next backup.
   A removed snapshot can't be brought back. To keep more of them, raise
   `backup.keep` in the app's manifest and deploy it before the upgrade.
3. On each host run `helios upgrade --version 0.7.32 --plan`, inspect the
   candidate and signer, then apply
   `helios upgrade --version 0.7.32 --digest <inspected-plan-digest>`.
4. Check `helios version`, the upgrade receipt, the daemon, apps and edge.
5. Back up one affected app by hand: `helios backup <app> --plan`, then the
   same with `--digest`. Its output says how many old snapshots it removed.
   The nightly backups do the rest.

**Downgrading.** The state schema is unchanged, and 0.7.31 reads the same
records. Its retention stands still again as long as one of the old snapshots
is there. What 0.7.32 removed stays removed.

## Verification

Before the release, the new rule ran against real `restic` repositories with
histories that 0.7.9 had written, and over 500 random fleets whose records
came from crashed, stopped and resumed backups. It removed no snapshot of
another host and none that the policy keeps. An earlier version of the change
judged a record by its time alone. In the same trials it removed 15 snapshots
that another host had taken while a crashed backup was open, so it was
replaced before the release.

On source commit `17e6c05`, all six CI jobs passed.
[Source CI](https://github.com/kylebegeman/helios/actions/runs/51723768582)
`go vet`, all tests, the retention test against a real repository in Docker
and `lane/check.sh` also passed on a Mac. The separate lane VM proofs were
skipped for this release.

The release commit is `d3adff1634e7f673f797710a87966ca595a138bc`. All six
jobs passed on that commit, including the disposable Linux daemon recovery
proof. Each of the four advisory logs reported zero reachable vulnerabilities.
[Release CI](https://github.com/kylebegeman/helios/actions/runs/51723850571)

All four Go 1.27.5 builds carry the tagged revision and `vcs.modified=false`.
The ARM64 Mac build reports `helios 0.7.32 (d3adff1634e7, go1.27.5 darwin/arm64)`.
Each legacy `bedrock` binary is byte-identical to its `helios` counterpart.
The pinned Ed25519 signer
`SHA256:/63CRHxNsgYsxKBVy3TSHuIVNnY4y+y/Rx9w3bH0xnY` signed the checksum
list in the `helios-release` namespace. All ten draft assets were downloaded
and matched against the signed files and GitHub's asset digests. Fresh
downloads from the published release passed the same checks. The tag resolves
to the release commit.
[Published release](https://github.com/kylebegeman/helios/releases/tag/v0.7.32)

| Asset | SHA-256 |
|---|---|
| `SHA256SUMS` | `904bb3af5eb372f1aaa985c4fdc081902cfa50a6d26769cfe6fb2a314b19d0cb` |
| `SHA256SUMS.sig` | `4c8810274152d17b659902e6da60794aab010ae2930d2643103874e184b6631b` |
| `bedrock_0.7.32_darwin_amd64` | `83a595e2c4b48831ded0f4112a9a4738cf2b434a6f785db4181cfc3c7a7cf906` |
| `bedrock_0.7.32_darwin_arm64` | `42ecd7851c14dcb111e5dbb28f5583faf12b7f004620d4378ca14ec7b4191a2f` |
| `bedrock_0.7.32_linux_amd64` | `ec5886ffe173df0d10e569f5d05f8ba9133393b98b82086ae6397fdf79712276` |
| `bedrock_0.7.32_linux_arm64` | `9c73c63853fc38f4b8fbdd6cf1a3b94543542ced96236312b38b4c273842ed42` |
| `helios_0.7.32_darwin_amd64` | `83a595e2c4b48831ded0f4112a9a4738cf2b434a6f785db4181cfc3c7a7cf906` |
| `helios_0.7.32_darwin_arm64` | `42ecd7851c14dcb111e5dbb28f5583faf12b7f004620d4378ca14ec7b4191a2f` |
| `helios_0.7.32_linux_amd64` | `ec5886ffe173df0d10e569f5d05f8ba9133393b98b82086ae6397fdf79712276` |
| `helios_0.7.32_linux_arm64` | `9c73c63853fc38f4b8fbdd6cf1a3b94543542ced96236312b38b4c273842ed42` |

## Rollout

Both hosts moved from 0.7.31 on 25 December 2026, first one, then the other
once the first had passed its checks.

**First host, 05:22 UTC.** No operation was open. The inspected plan named the
published Linux amd64 digest above and the pinned release signer, and its four
steps succeeded in 17 seconds. The host then reported `0.7.32 (d3adff1634e7)`.
All 32 containers kept their IDs, all 34 public addresses answered as before,
and both webhook enrollments were still in place.

**Second host, 05:28 UTC.** The same checks passed. The plan had the same digest
and signer, and its steps succeeded in 16 seconds. All 8 containers kept their
IDs, and all 5 public addresses answered as before. This host has no webhook
enrollments.

**Clearing.** Eight repositories had deferred retention since 0.7.30: six apps
and the machine backup on the first host, and the machine backup on the second.
Before their first backup with 0.7.32, every snapshot in them was listed, and
the policy was worked out independently of Helios. After it, each repository
held exactly the predicted snapshots. 198 of 302 went. Seven repositories kept
12 or 13 snapshots. The eighth kept 15, two of them release checkpoints that a
rollback may still need. Each got its full prune. The longest clearing took
4 minutes, and the repositories together shrank by 43 percent. The alerts about
deferred retention closed on both hosts.

On both hosts the only doctor warning is a pending reboot.

**Mac CLI.** The operator CLI moved from 0.7.31 to the published darwin_arm64
build. Its SHA-256 matched the signed checksum list. Both `helios version`
and the `bedrock` symlink reported `0.7.32 (d3adff1634e7)`.
