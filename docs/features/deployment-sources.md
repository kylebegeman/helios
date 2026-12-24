# Approved deployment sources

A deployment plan binds the manifest and the source tree used by database
initialization, image builds and static workloads. Its source digest covers
file bytes, permission modes, directories and relative links. Local captures
include the supplied checkout and Git metadata. Named-target uploads retain
their existing source selection and environment-file exclusions.

```sh
helios deploy ./app --plan --json
helios deploy ./app --digest <approved-plan-digest>
```

Interactive confirmation applies the digest of the displayed plan too. A
changed source requires reviewing a fresh plan. `--yes` approves the current
plan without an interactive prompt.

## Git pushes, `deploy --to` uploads and webhooks

Helios accepts these deploys only when every workload in both the proposed
manifest and the app's active revision is unprivileged and has an empty
`capabilities` list. The rule covers release and cron workloads too. A valid
commit signature authenticates the source. Each deployment involving an
elevated workload still requires approval from the host operator, including
one that removes the last privilege from an active app.

A refused push to the deploy branch fails. For a webhook, read the refusal
with `helios git webhooks`. To apply the change, review the source on the
host with `helios deploy ./app --plan` and apply the displayed digest with
`helios deploy ./app --digest <approved-plan-digest>`. After that revision
is active, automatic updates can resume if both manifests meet the rule.

The plan digest binds host operator authority as well as the source. Review a
fresh local plan when upgrading from a version that omitted this decision.
Recovery checks the original deployment input and the reserved manifest.
An interrupted elevated deploy from a version that did not record operator
approval requires a fresh local review. Steps completed before interruption
may already have changed the host.

## Capture before execution

The first execution step copies the approved tree into a private,
operation-bound directory under `<state-dir>/builds/<app>`. The copied tree is
hashed again and checked against the approved digest before later steps run.
Initialization and builds read that capture, so changing or removing the
original checkout after capture cannot change the deployed bytes.

For a local deploy with `--restore-postgres` or `--restore-volume`, the plan
includes each destination, input path, byte count and SHA-256. Supply regular
files for the database or volumes declared in the manifest. Helios verifies
and copies them into the operation's private directory alongside the build
context. The data step checks those copies before restoring. After capture,
the original files can be moved or removed. An interrupted deployment whose
reservation predates restore checksums requires a newly reviewed deployment.

Sources must be plain directories containing regular files, directories and
safe relative links. Links whose resolved ancestors escape the source,
absolute links, cycles and special files are refused. Safe dangling relative
links may remain for build-generated files. A Dockerfile must stay inside its
build context; its actual file is checked before the builder starts.

Capturing a tree that contains Helios's own capture directory is refused to
avoid recursive copies. Before copying, Helios accounts for logical file
sizes, including sparse files, and entry overhead while preserving at least
5 GiB of free space. Free space or run `helios gc` if this check fails.

## Retry and recovery

The reservation records the operation, input, manifest, commit and exact source
digest. A recovered operation adopts only its own matching capture. Reusing a
revision belonging to another deployment is refused, and retrying a recorded
step preserves its images and pinned secret version.

An interrupted arbitrary one-off command is not replayed automatically because
its external effects cannot be determined. Inspect the recorded run before
starting another command. Cron jobs surviving a daemon restart are adopted by
container identity, retain their original execution deadline and prevent another
run of that workload until they finish or are safely stopped.

### Git webhook deliveries

Apps that share a host share its webhook address too, and a delivery is for the
one whose secret signed it. Helios verifies the signature over the exact
request bytes and checks the registered repository and branch. Before
acknowledging a push or starting a worker, it commits a claim for that
registration and the SHA-256 of the signed body to SQLite. A retry receives
HTTP 202 with `already accepted`, including after a failure or a daemon
restart. The delivery ID header has no effect. Each claim contains only the
registration fingerprint and body hash. Claims last until that registration is
replaced or removed.

Distinct signed pushes can still coalesce. A busy app holds up to 128 pending
deliveries and deploys the fetched branch tip only when a pending push named
it. When the queue is full, a new push receives HTTP 503 and can be retried.
The same commit can be deployed again after a distinct push returns the branch
to it.

A restart can leave an accepted push without a completed deployment or even
an operation receipt. Helios keeps the claim and leaves that decision to the
operator. Check `helios git webhooks` for the last recorded result and
`helios history` for any deployment already started. Let an in-progress
operation settle. If another deployment is needed, obtain a fresh checkout
of the intended commit, verify the branch tip and any required signer, then
review `helios deploy ./app --plan --json` and apply its digest as shown above.
The local operator deploy uses the checked-out tree and the operator's authority.

## Cleanup and retention

Successful deployments remove the source copy while retaining the reservation
needed to complete their durable receipt. Failed and interrupted operations
keep the evidence necessary for recovery. Garbage collection removes captures
and reservations only after the owning operation is terminal. It retains
captures whose ownership is missing or mismatched and revisions and images
needed by unfinished jobs.

Named-target uploads have their own retention policy. A pending source
reservation also protects the managed upload and any registered restore files.
Use `helios artifacts cleanup` to preview their eligibility.
See [target upload cleanup](targets-and-bootstrap.md#inspect-and-clean-up-target-uploads).

Explicit app removal clears its source reservations. With `--data`, the plan
names the exact volumes gathered from all recorded revisions, including volumes
removed from the latest manifest. Malformed or mismatched history refuses that
destructive plan rather than guessing which data belongs to the app.

Backup recovery similarly retains an operation-bound receipt with the exact
full snapshot ID and summary. Retention adopts that identity rather than the
repository's latest snapshot. An older interrupted operation without enough
durable identity fails safely and requires a fresh reviewed backup.
