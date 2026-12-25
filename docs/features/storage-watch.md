# Storage watch

Backups cost money for as long as they are stored, and nothing in a backup
tool's ordinary work says how much. Helios measures every bucket it owns each
night, raises an alert when one grows in a way its backups do not explain,
checks removed apps' buckets for expiry at 30 days, and reclaims the space of
forgotten snapshots in full once a week.

## The report

```sh
helios storage
helios storage --json
```

One row for each bucket this machine owns: every app that is backed up, the
machine's own repository, and every removed app whose bucket has not expired.

| Column | What it is |
|---|---|
| `SIZE` | every version of every file in the bucket, which is what is billed |
| `SNAPSHOTS` | how many snapshots the repository holds |
| `NEWEST` | when the newest of them was taken |
| `7D GROWTH` | `SIZE` now against `SIZE` seven days ago. In a bucket's first week of samples it compares with the first sample and says how many days that covers |
| `DEAD` | `SIZE` less what `restic stats --mode raw-data` counts |
| `STATE` | for a removed app: its removal date, the date from which its bucket is checked for deletion, and any hold |

`DEAD` is the cheapest honest measure restic offers. `restic stats --mode
raw-data` adds up the stored size of every blob a snapshot still uses, from
the repository's index, without downloading any data. What the bucket holds
beyond that is data no snapshot uses, waiting for a prune. The figure includes
the repository's own indexes and keys, a few megabytes, so a healthy
repository never reads exactly zero.

A `?` is a figure the last sweep could not read, and a line under the table
says why. The report reads no storage itself: it shows the account as of the
time it names. `helios storage sweep` measures again now.

A second list holds the buckets that carry this machine's bucket prefix and
that it does not own. They belong to another machine that shares the storage
account, or to nobody. **They are reported and never touched**, whatever their
age: from one machine, another machine's buckets look unused, so "no app here
uses it" is never a reason to delete. The bucket of an app that left through
`helios move` is listed there too.

## The nightly sweep

The daemon runs `storage.sweep` at 05:00 UTC, after the night's backups
(03:00 by default), the machine backup (03:30) and garbage collection
(04:00). It is an operation like any other, with a plan, a receipt and a
place in `helios history`. It has two steps.

1. **Sample.** List the account's buckets. For each owned bucket, add up every
   file version and read the repository's snapshots and used bytes. For the
   other buckets under the prefix, add up the files only. The samples go to
   the state store and are kept for 35 days.
2. **Expire.** At 30 days a removed app's bucket is due. The plan names the
   eligible buckets. Each deletion requires the checks below to pass.

The sample has 20 minutes and the deletions 40, because the sweep holds the
machine's operation lock. A bucket not read in time is recorded as not read,
and a deletion that does not finish in time is recorded as unfinished and
continues the next night.

## The growth alert

The daemon's watch reads the samples every minute and raises a warning for a
bucket, `storage:<bucket>`, in three cases. A bucket's alert is its own: one
that recovers does not hide another.

| Case | Rule | Why |
|---|---|---|
| Unusual growth | half as large again as seven days before, and at least 1 GB larger | Retention keeps a steady repository level, so a week of daily backups adds little. Half as much again is far outside that. The 1 GB floor keeps a small bucket that doubles from 100 MB quiet |
| Bloat | over 5 GB, and more than 20 times its newest snapshot | Seven daily, four weekly and six monthly snapshots of slowly changing data share most of their blocks. Twenty times one snapshot means they share nothing, or that forgotten data is not being reclaimed |
| Dead data | over 5 GB, and more than half of it used by no snapshot | A prune that keeps up leaves a few percent |

**A new repository's first week raises nothing.** Its first week is all
growth. The growth rule compares with the sample of a week before only when
that sample was itself taken from a repository at least a week old, judged by
its oldest snapshot or, when retention keeps the oldest snapshot younger than
that, by a week of samples. So a new app stays quiet for its first week and
for the week after, when the only week-old samples are from the days it was
filling up.

The watch also reports these conditions.

- `storage:<bucket>` also when the bucket's weekly full prune started three
  times in a row without finishing.
- `host:storage-expiry` when the sweep refuses to delete a removed app's
  bucket. The message names the bucket and the reason.
- `host:storage-sweep` when the last sweep failed, or when storage is set and
  no bucket has been measured for 48 hours.

When the state store cannot be read, the storage alerts that are open stay
open: no reading is not a recovery.

## Buckets of removed apps

`helios remove <app>` records a tombstone in the state store: the app, its
bucket and the time. The removal's plan says so in its last step, so the plan
digest covers it. The nightly sweep waits 30 days before it can delete an
owned bucket. When it holds the bucket, the report gives the reason and the
provider continues to charge for stored data.

```sh
helios storage              # shows the bucket with its expiry date
helios storage keep <app>   # cancel the expiry; the bucket stays
helios storage purge <app>  # apply the deletion checks now
```

`purge` shows its plan and digest like every destructive command, and takes
`--plan`, `--yes` and `--digest`. Deploying an app of the same name again
clears its tombstone: the bucket is in use.

**Only a bucket this machine tombstoned through `helios remove` is ever
deleted**, by the sweep or by `purge`. `helios storage keep` and `helios
storage purge` refuse any other name.

A tombstone only says this machine gave the app up. Two machines can share
one account and prefix and each run an app of the same name, and the bucket
then holds the other machine's backups. So before a bucket is deleted every
file in it is listed, and **every snapshot in it must be one this machine
recorded making**: a backup, the capture a move takes, or a release
checkpoint. The record of an app's backup runs is kept after the app is
removed. A drill or a restore does not count, because it reads a snapshot
that anyone may have made.

A run records the snapshot it wrote the moment restic returns the snapshot's
id, apart from how the run ends. So a backup that failed or was abandoned
after its capture, and a release checkpoint whose release boundary could not
be recorded, still count for the snapshot they left in the repository. A run
that is stopped and taken up again may leave more than one, and each counts.
Such a run stays failed in `helios backups`, and restores and drills use
completed runs. Retention can use its full capture ID to establish ownership.
A checkpoint that a failed run left without a release boundary can lose
protection because no rollback can name it.

Nor does the history a machine recovery brings with it. `helios recover`
copies the source machine's backup runs into this machine's state, and they
stay that machine's record. While a repository still holds one of the
source's snapshots, the bucket of an app removed on the recovered machine is
held for review at the storage provider. The recovered machine also leaves
those snapshots in place during ordinary retention. If the source removes
one, a store that preserves old object versions can still list its snapshot
file and keep the hold active. An import made by a release from
before this rule cannot tell which runs came with it, so no run on record
when this release first opens the store that started before that import, or
within a day after it, counts.

**Intact restic repositories require review at the provider.** Restic can
upload packs and indexes before publishing a snapshot. Two machines that
share a repository can leave identical-looking files after an interrupted
backup. A local snapshot receipt identifies a snapshot by its full content
hash. It gives Helios no evidence of who wrote a pack, index, key, lock or
repository configuration. The sweep and an explicit purge hold a bucket
containing any of those files, even if every visible snapshot was captured
locally. The storage report shows the hold before day 30.

Helios can still delete a genuinely empty tombstoned bucket or finish a
partial deletion when only locally recorded snapshot files remain. It
checks the provider's inventory of versions, including historical versions
that restic itself would omit. A snapshot name must match the full ID of a
local capture. Older short receipts leave the bucket for review, even those
[retention accepts](#the-weekly-full-prune). Within one
deletion attempt, B2 and S3 delete only immutable file versions present in
the initial inventory. An added version at the same key stops deletion of
that page. An unfinished upload also holds the bucket, even at a locally
recorded snapshot name. S3 must return a complete multipart listing with
no active uploads. Helios checks it again before requesting bucket deletion. Previously completed deletes
stand. A retry starts a fresh inventory and applies the ownership rules
again. Final bucket removal relies on the provider to refuse a bucket that
has gained new contents since the last listing.

On an S3 store the listing is of every file version. A store that keeps no
versions is read through its plain listing of files instead, whether it
refuses a listing of versions or answers one with the plain listing. That is
decided by the first answer a store gives: one that has listed versions is
never read through the plain listing, which would leave old versions out. An
answer that is neither listing, or a plain listing that says there is more
and does not carry on, is an error and never an empty bucket, so it counts as
a listing that failed. A store whose listing is a moment behind its deletions
and still shows a file that was just deleted is asked again a few times
before the deletion stops there for the next sweep.

S3 cleanup also needs an immutable version ID for each object and delete
marker. A plain object or a version whose ID is literally `null` can be
replaced between the listing and the delete request. If the inventory
contains either, Helios leaves the whole bucket and its unfinished uploads
for review at the storage provider. If one appears while deletion is in
progress, Helios stops before deleting anything on that page. Usage and
ownership checks still read plain objects. An empty bucket can expire on
an unversioned store. S3 refuses the final bucket deletion if a concurrent
writer has filled it again.

The sweep makes the same check every night while a bucket waits, so one that
will not pass says so on the first night and not on the thirtieth.

A deletion that stops part way is carried on by the next sweep when the
bucket's 30 days are up. A `purge` ahead of them that stops is not: the sweep
has no say over a bucket that is not due, so it reports that the repository's
`config` is gone and nothing left can be restored, every night, until
`helios storage purge <app>` is run again or the 30 days end. `helios storage
keep` does not quiet that report: a kept bucket is read every night for this
one thing, `helios storage` and the `host:storage-expiry` condition go on
showing it, and whose its backups are is otherwise no concern while it is
kept. When what is left also holds a snapshot that is not on record as this
machine's, a purge would be refused, and the report says to delete the bucket
at the storage provider.

The sweep and `purge` hold the bucket for these conditions. The sweep records
the reason in `host:storage-expiry`.

- its inventory includes auxiliary restic files or any other object without
  evidence of local ownership;
- the bucket holds a snapshot this machine has no record of making, it holds
  files but no snapshot at all, or this machine has no record of a backup of
  the app. A backup here leaves such a snapshot too when it was killed while
  restic was writing, before restic returned the snapshot's id, or when it
  failed after its capture under a release from before that id was recorded
  apart from the run;
- something was uploaded to the bucket more than an hour after the app was
  removed, so another machine or tool is using it;
- the app is deployed on this machine again;
- the storage integration now reaches a different account, or a different
  bucket prefix, than the one the app was removed from;
- the storage answered a deletion with an error, such as a key that may not
  delete buckets, or the deletion ran out of time.

When the account's buckets cannot be listed, or the state store cannot be
read, the sweep fails before anything is deleted, and that raises
`host:storage-sweep`. When the files of a bucket that is still waiting cannot
be listed, the bucket is left as it was recorded and read again the next
night. A bucket that is due and cannot be listed is held like any other
deletion that failed.

No tombstone is recorded when:

- storage is not set, or this machine never recorded a snapshot of the app.
  That the app keeps data is not enough: a machine that never backed the app
  up has nothing in the bucket;
- the removal only clears what an already removed app left behind
  (`helios remove <app> --data` for an app that is no longer on the machine);
- the app has a move on record. A moved app's bucket is the one its new
  machine backs up to, so it is listed with the buckets this machine does not
  own and can be neither purged nor expired from here. Deploying the app on
  this machine again clears that mark like any other tombstone; a later
  removal then expires the bucket only if every snapshot in it is this
  machine's, as above.

## The weekly full prune

Before forgetting anything, Helios checks restic's retention proposal against
the full snapshot IDs this machine recorded capturing. When restic counts a
foreign snapshot toward a day, week or month, it may have displaced a local
restore point. Helios then defers all retention. When restic proposes
removing a foreign snapshot, Helios leaves it in place and defers pruning.
Imported and missing capture records both require this care.

Releases before 0.7.10 recorded only the first eight characters of an ID, and a
backup they resumed after a crash could record a snapshot another machine had
taken. Such a record counts when the log of a backup on this machine names the
same snapshot. It stands for the snapshot taken at the recorded time, to the
millisecond, and only if no other snapshot in the proposal starts with the same
characters. Otherwise the snapshot is foreign.

After a successful retention decision Helios prunes even if it forgot zero
snapshots. The ordinary prune rewrites at most 2 GB to keep backups short.

Once a week per repository, the prune after a backup runs without that cap.
The state store records when it was last attempted, so a week in which no
backup ran catches up at the next backup, and a repository that has never had
one gets it at its next backup. Attempts count, not completions: a full prune
that runs out of time is not tried again the same night.

The full prune has the same one hour limit as the capped one. One that is
stopped at its limit leaves the snapshot in place and the backup counted as
good, with "retention deferred" in `helios backups`, and `restic unlock`
before the next backup clears the lock it left once restic considers it stale.
Three full prunes in a row that start and do not finish raise an alert for the
bucket: that repository needs a prune run by hand with more time.

## Release checkpoints

A completed release with a known start time can be rolled back through day
30. Its local checkpoint stays exempt from ordinary retention through day
31. After that the policy can keep it or forget it. Restoration or app
removal can end the exemption earlier. See
[release safety](release-safety.md#when-a-checkpoint-expires).

## What the storage key must be allowed to do

The sweep uses the storage integration's own credentials, and needs more of
them than backups do.

| Store | Needed |
|---|---|
| Backblaze B2 | `listBuckets`, `listFiles`, `deleteFiles`, `deleteBuckets`, on a key not restricted to one bucket |
| S3 | list all buckets, list object versions and multipart uploads, delete object versions and delete the bucket. On a store without versions, list objects and delete empty buckets |

A key that may list but not delete still gives the report and the growth
alert. The sweep then holds each expired bucket and says so in
`host:storage-expiry`.
