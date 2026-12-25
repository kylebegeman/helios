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

The checks of the release commit, the build, its signature and the rollout are
recorded here after publication.
