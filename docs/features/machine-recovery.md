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
identical. When building a machine snapshot, Helios verifies each app capture
against the pinned credentials in the archived secret store. During recovery
it checks the portable proof against those values after resealing them to the
target. The private catalog carries the proof. Operator reports show the
pinned snapshot IDs.

New captures from apps with credential dependencies record one authentication
code covering the values used by the source revision. App restore and move
staging check it before writing to volumes or loading a database. A release
checkpoint verifies the rollback revision's values before replacing live
data. An independent destination can use its own machine identity and local
version numbers. It needs the original app values and the backup password
used at capture. Keep that password with the recovery materials. After
changing it, take fresh app backups with the new password.

Upgrade the destination reader first, then the source writer. An older
reader ignores the additional evidence, including after a downgrade. Take
fresh app and machine captures, verify the source keys, and rehearse on the
destination before cutover. Moves of apps with credential dependencies need a
portable proof for each rehearsal and final capture.

Anyone with the capture metadata and its backup password can check guesses
for the complete credential set offline. A reader who knows every value except
a weak password can guess that password at a cost of 600,000 PBKDF2-HMAC-SHA256
iterations per attempt. Use generated, high-entropy application credentials.
Keep weak or unverified legacy captures on the independently verified
whole-machine recovery path.

An older app capture with strong credentials can also be verified on its
original host. Helios requires a local writer receipt for the full snapshot
ID, a matching revision and manifest, and an authenticated sealed secret
version that already existed at capture. An older checkpoint's local
release boundary can identify the rollback revision when its snapshot
predates app provenance. Ordinary restore compares the current effective
credentials with the original values. Rollback uses the historical pin. A
prior read of the snapshot or a receipt imported from another host cannot
establish local authorship.

Older whole-machine recovery points use the source histories and revision
provenance stored together at capture. Older app snapshots of apps without
credential dependencies remain usable. Restores interrupted with only a
snapshot prefix in staging need a new fetch to establish the full ID.

App restore can write a run record and stage metadata and a database dump
before refusing a mismatch. It rechecks keys before writing app volumes
or loading the database. Move staging can already have reserved the target.
Local drills and candidate release rehearsals exercise the selected backup
in scratch resources with the revision's credentials. Their application
checks do not verify the portable proof.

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
applied. Recovery restores missing non-storage integrations and read-only Git
deploy keys. The target keeps its existing configuration and storage. Imported
webhooks retain their last result and require a new signing key because the
snapshot can predate deliveries. Re-enroll each one with
`helios git webhook <app> --repo <repository> --branch <branch>` and update
the secret and any deploy key in GitHub. The CAs the edge trusts for origin pull are merged host by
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
