# Whole-machine recovery

`helios backup bedrock` now preserves a self-contained recovery point: the
SQLite state, sealed secret histories, host profile, active workload images and
the exact last successful data backup for each active app. App data is embedded
inside the machine snapshot, so later app retention cannot delete the recovery
point. Run a fresh data backup for every app that keeps data after its current
deployment and before making the machine backup. An app whose `helios.yaml`
sets `backup.off: true`, such as a preview, needs none: the machine backup
keeps none of its data, only its database's first-run scripts, and recovery
creates its volumes and database empty, as its first deploy did. Each app
snapshot records its exact revision, secret version, manifest digest and
capture time. Machine backup refuses missing provenance, older revisions and
changed secret versions, even when the volume layout and service versions are
identical. For an app that uses secrets, new app snapshots also record a
single authentication code covering the values its active revision used.
App restore and move staging check it before restoring volumes or loading the
database. A release checkpoint checks the rollback revision's pinned values
before replacing live data. The destination can use its own machine identity
and local secret version numbers. It needs the original app values and the
repository password used at capture. Restic password changes require a fresh
app backup for verification with the new password.

The check runs on the destination. Upgrade both the capturing host and the
destination before relying on portable verification. An older destination
ignores the additional metadata and can accept different values under the same
names, including after a downgrade to that version. An upgraded move target
requires a new capture from an upgraded source for an app with credentials.
A matching transfer of app secrets alone cannot verify an old move capture.

Anyone who obtains the metadata and repository password can test guesses
for the **complete** credential set offline. Knowing every value except a weak
password lets that reader test guesses for the password. Each guess costs
600,000 PBKDF2-HMAC-SHA256 iterations. The metadata contains one check for the
set and no individual value digests.

Older app snapshots and release checkpoints can still be used on their
original machine. Helios requires a local writer receipt for the full snapshot
ID, a matching revision and manifest, and the original sealed secret version
already in existence at capture. For an old checkpoint that predates app
provenance, its local release boundary identifies the rollback revision.
Ordinary app restore compares the current effective credentials with those
original values. Checkpoint rollback uses the historical pinned values even
when the current revision uses newer ones. A machine backup checks the sealed
copy it will archive. Importing backup history from another machine or
previously reading a snapshot grants no local capture authority.

For a different machine, or after loss of the required local history, use a
fresh capture on an upgraded source or an existing whole-machine recovery
point with its sealed source histories. An older machine recovery point
relies on the captured state, sealed histories and recorded provenance its
writer stored together. Its creation predates the value check. Older app
snapshots of apps without secrets still restore directly.

App restore can write a run record and fetch metadata and a database dump to
staging before refusing a key mismatch. It checks again before writing to
app volumes or loading the database. Move staging can already have reserved
the destination. Local drills and candidate release rehearsals exercise the
selected backup in scratch resources with the revision's credentials. Their
application checks do not compare the portable credential proof.

The recorded app recovery points can be older than the machine snapshot;
inspect the app backup history when choosing how much data loss is acceptable.
Before losing the source, record its machine snapshot IDs with
`helios backups bedrock --json` on that source machine and keep the inventory
with your recovery materials. This command reads local backup history.

The machine backup stages all of this on the machine's own disk, under
`backups/machine` in the state directory, before uploading it: the state copy
and secrets, each data app's pinned snapshot and the workload image archive.
Before it copies any app data, it adds up the pinned snapshots, as their
backups recorded them, and the room saving the images takes, with more for the
archive's framing. On the containerd image store that is each image's
compressed content, often a quarter of the size `docker image ls` shows. A
graph driver store first copies the whole archive into Docker's own data
directory, so there it is twice the images' size. Layers that images share
count once for each. It refuses unless the total fits with the reserve
`helios watch` keeps: 5 GB or a tenth of the disk, whichever is larger. It also
refuses, before copying, a pin whose backup finished before the app's active
revision. A machine backup that fails while it prepares or snapshots removes
everything it staged there. One that is stopped keeps it for its operation to
resume, which stages it again or snapshots the copy it kept, or fails and
removes it if the stopped one had begun its upload. A failure after the upload
began first stops any restic helper still reading the copy, such as one a
killed daemon left running, since restic saves what it read of a vanishing
tree as a snapshot. While it can't stop one, it keeps the copy and says so. The
next machine backup replaces anything left there once it has stopped any such
helper, and refuses the same way while it can't.

A machine that goes 36 hours without a successful machine backup raises a
warning about machine backups in `helios alerts`, as does one whose machine
backups have only ever failed. When the last machine backup to finish failed,
the warning quotes the first line of its error, so a backup refused for space
is told even when no operation is stuck. A recovered machine counts the 36
hours from its recovery until a machine backup finishes on it, since the
backup it was recovered from is recorded as interrupted on the source. One that
fails on it ends that grace, and is told at once unless the source's last good
machine backup is under 36 hours old. As on any machine, a good backup keeps
the warning quiet until it is 36 hours old.

The backup omits the machine's private identity. Keep the source recovery
identity and storage backup password separately. Workload images are archived
by their immutable image IDs, including images built in the source machine's
local registry. Recovery does not need the source registry or source checkout.

## Prepare a clean target

Initialize the target with its own identity and configure storage to read the
source machine's repository. Use the source storage bucket prefix and backup
encryption password. Never replace the target private identity with the source
identity. Real recovery requires a different target identity, a compatible
Helios version and matching operating system and architecture. It refuses
existing app history, app secrets and app resources rather than overwriting them.

Choose an explicit source hostname and machine snapshot ID:

```sh
helios recover old-host --snapshot <machine-snapshot-id> \
  --identity-file ./source-recovery.key --plan
helios recover old-host --snapshot <machine-snapshot-id> \
  --identity-file ./source-recovery.key --yes
```

The identity file must be a plain file readable only by its owner, usually mode
`0600`. `--identity-stdin --yes` accepts a protected stream instead. Identity
contents never enter command arguments, operation input, receipts or report
JSON. The source identity is sealed with the target identity before journaling,
checked against its artifact digest on resume and removed after completion.
`--plan` neither reads the source identity nor creates a recovery workspace.

An ID is derived from source hostname, requested snapshot and mode. `--id`
allows an explicit stable ID. Use a new ID to run a fresh rehearsal of the same
snapshot; a completed ID remains an idempotent proof. Retry the same selection
and ID after an ordinary failure; the kernel resumes interrupted operations and saved markers keep the
same full machine snapshot, app data and secret version numbers. Ambiguous
snapshot prefixes and `latest` are refused. Snapshots made before recovery
catalogs and image archives were introduced require a new machine backup.

## Private readiness and live cutover

Recovery restores app data into volumes claimed on the clean target and starts
long-running workloads on internal networks. It publishes no ports, installs
no live app routes, changes no DNS records and runs no release or cron jobs.
Restored file contents are verified against their snapshot before private
health probes verify the restored runtime. The source host profile is
applied; missing non-storage integrations and operational keys are
recovered while target storage and already configured target values remain
authoritative. The CAs the edge trusts for origin pull are merged host by
host: the target keeps every CA it already trusts and gains each one the
source trusts that it lacks. A CA that ran out comes too. The edge checks
against none that did, but one beside a newer CA stays a critical alert
until you forget it, as it was on the source.

Recovery stops at the profile step if the backup's origin-pull trust
doesn't parse, or if the target's doesn't while the backup trusts any CA.
By then it has loaded images, restored data, started private workloads and
applied the source host profile, but it has recovered no integration or
operational key. The recovery still reserves the machine, so commands that
change the target's trust are refused and a retry stops the same way. Stop
it with `helios recover abandon <recovery-id>`. Abandoning keeps the
restored volumes and resealed secrets, so recovering again needs a clean
target. Before recovering, check the target's trust with
`helios edge origin-pull list`; if it can't read it,
`helios secret remove bedrock EDGE_ORIGIN_PULL` drops it, with every CA the
target trusts.

The source state is imported additively. The target operation journal, identity
and configured integrations stay in place. Original source revisions remain
inactive history; new recovered revisions record their new containers and
archive-loaded image IDs. The immutable source state snapshot retains the
source operation journal. Imported app secret version numbers remain unchanged.

Real recovery reserves the target against unrelated app and host operations,
operator data commands and jobs. The reservation survives reboot and remains
until cutover or explicit abandonment. Reports stay available:

```sh
helios recover report <recovery-id>
helios recover report <recovery-id> --json
helios recover cutover <recovery-id> --plan
helios recover cutover <recovery-id> --yes
```

Cutover brings services onto their normal app networks, restores normal
workload port publishing and rechecks every long-running workload. Only after
readiness does it activate recovered revisions, load edge routes and explicitly
point managed DNS records at the target. Cron jobs become eligible after
cutover completes and releases the reservation. DNS modes configured as manual
remain manual.

Cutover refuses, while it is still a plan, an app with a host that requires
origin pull while the target trusts no usable CA for it. The recovered trust
is the source's as of the backup, so a CA can be missing from it or have run
out since. Trust the CA the source trusts with
`helios edge origin-pull trust <host> ca.pem`, or, with the source gone,
mint one with `helios edge origin-pull mint <host> --out FILE` and upload it
at Cloudflare, then run `helios recover cutover <recovery-id>` again.

Cutover durably records its start before changing the target runtime. A failed
or interrupted cutover reports `cutover-incomplete` and is retried with the same
recovery ID; it cannot be abandoned after that start marker.

## Disposable rehearsal

```sh
helios recover old-host --snapshot <machine-snapshot-id> \
  --identity-file ./source-recovery.key --rehearsal --yes
helios recover report <rehearsal-id> --json
```

Rehearsal can run beside existing apps, including on the source machine with
its own recovery identity. It uses distinct names, internal networks and scratch
volumes. It reseals secrets into a private temporary store without installing
them into the target store. It skips host profile application, integration
recovery, state import and all live routing. Successful rehearsal removes its
containers, networks, volumes, staged data and staged secrets. Failure cleanup
removes only resources the rehearsal claimed. A rehearsal cannot be cut over.

## Abandon a private recovery

```sh
helios recover abandon <recovery-id> --plan
helios recover abandon <recovery-id> --yes
```

Abandonment removes only ownership-labeled private recovery containers and
networks, deletes the sealed source identity, records an `abandoned` report and
releases the target reservation. Restored volumes, secret histories and state
history are preserved for inspection and later operator decisions. It refuses
active target apps and a cutover that has already begun. Complete the same
cutover in that case. An abandoned ID cannot be reused for a new recovery.
