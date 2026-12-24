# Compatibility and upgrades

`helios capabilities --json` describes the invoked binary's API, manifest and
state contracts, supported state reader range, optional capability names,
build and stable machine identity. It reads existing identity/state metadata
without creating a secret key or database. The daemon's
`GET /v1/capabilities` describes the running daemon and its persisted schema.

Historical unversioned state is migrated transactionally. The journal,
saved output and app history survive. A binary refuses a newer unsupported
schema through a read-only inspection before opening the file for writes or
WAL changes. Schema changes live in the migration sequence; generated manifest
schema stays aligned with the Go validator.

An upgrade binds its plan digest to the candidate binary's SHA-256 checksum
and checks the bytes again before staging and before the atomic switch. A
changed binary needs a new inspected plan, even when it reports the same
version. The upgrade probes the actual candidate binary before switching. It checks
contract versions, required capabilities and the state reader range, then
writes a private consistent SQLite checkpoint before staging the binary.
Checkpoint metadata is bound to the kernel operation ID so an interrupted
upgrade cannot adopt a checkpoint from a different attempt.

The daemon restarts itself partway through an upgrade, which ends the
command's event stream before the outcome. The command then follows the
journaled operation: it says so, reads the receipt until the operation ends,
shows it and exits as it says. It waits up to three minutes for a daemon that
doesn't answer, long enough for systemd to stop the old daemon, try the new
build and put the previous one back; past that, or on Ctrl-C, it names
`helios history <id> --output` and leaves the operation to the daemon. Any
operation a daemon restart cuts off is followed the same way. The command
running the upgrade is the build being replaced, so an upgrade run by a build
before 0.7.16 still ends with `context canceled`, even when it succeeded;
`helios history` shows how it ended.

From 0.7.16, `helios exec` hands the command standard input only at a
terminal or with `-i`. Piping or redirecting input into it now needs `-i`
before the `--`, as in
`helios exec site -i -- sh -c 'cat > /data/import.csv' < import.csv`; without
`-i` the command reads nothing. SSH gives a target's `exec` no terminal, so
through `--target` the client decides, and passes `--interactive` to a target
that reports `exec.interactive.v1`. A client before 0.7.16 never does, so its
`exec` through `--target` gets no standard input on a 0.7.16 target, even
typed at a terminal; typing into or piping to the command needs the client
upgraded too.

When an app's active revision sets `origin_pull` for a host, the candidate
must also report `edge.origin-pull.v1`: an older build reads the stored
`origin_pull` as nothing, and its edge would stop checking Cloudflare's
client certificate on that host. The upgrade names those hosts and stops
before the journal or binary changes; upgrade to a build that has it, or
deploy those apps without `origin_pull` first.

Git webhook replay claims use additional tables in state schema 1. A
registration created before durable claims has no history of its signed
bodies. On upgrade, `helios git webhooks` shows it as paused and retains
its last result. To resume automatic pushes, run
`helios git webhook <app> --repo <repository> --branch <branch>` at a
terminal and update the GitHub webhook secret and any read-only deploy key.
Do the same after machine recovery. The snapshot can predate deliveries on
the source machine. Re-enrollment creates a fresh signing key in a separate
sealed entry and removes the legacy key. On binary rollback, an older
receiver therefore cannot authenticate deliveries for that registration.

The secret-store lock now lives beside the store, at `<store>.locks/<app>.lock`,
so deleting an app cannot unlink a lock a waiting writer already opened. When
crossing this boundary during an upgrade or rollback, let active secret and
integration changes, imports, copies, and app removals finish before switching
binaries. Keep those commands idle until the daemon restart completes, and
prevent retained binaries using the other lock path from writing afterward.
Old and new processes cannot coordinate simultaneous writes across that
boundary. A daemon restart alone does not drain active CLI writers. Encrypted
secret versions and recovery formats are unchanged.

A daemon takes up an interrupted operation only if it would plan the same words
for it, and the plan of `helios remove` is worded differently after 0.7.30.
`helios upgrade` waits for a running operation, so nothing is cut off there.
When you switch binaries any other way, in either direction, let app removals
finish before the daemon restarts. A removal that the restart cuts off ends as
failed because its plan changed. The app's routes can be gone while its
containers go on running. Run the same command again, with the same flags, to
finish it.

Helios 0.7.30 doesn't start while an app has a backup pause on record whose
container is gone or won't start. Later versions start, and hold up only that
app. Before you go back to 0.7.30, make sure that no `*.quiesce.json` file is
left in `locks` in the state directory. If there is one, let a running backup
finish, or fix what keeps the container from starting, and restart the newer
daemon, which then ends the pause.

Automatic binary rollback requires both binaries to read the resulting state.
A candidate that migrates beyond the running binary's reader is refused with
instructions for a coordinated migration. A state checkpoint is evidence and
a recovery artifact; it is not an automatic destructive database replacement.

API errors retain the existing human message and add stable `code`,
`retryable` and `api_version` fields. Existing receipt and history JSON stay
compatible. Daemon and direct local fallback execution share the same machine
operation lock, so choosing another socket cannot create a second concurrent
writer authority.

Managed target uploads use an authenticated journal lookup and a dedicated
operation endpoint. A running daemon must support both before it can consume
a new managed upload. Existing uploads under `remote-artifacts` remain usable
and are retained indefinitely. Upgrade checkpoints keep any managed files
that their unfinished operations would need after restoration. A checkpoint
restored at the registered journal path can resume with its retained binary.
After rolling back to an older build, upload through that target again to obtain
a path its installed CLI can manage.
See [target upload cleanup](targets-and-bootstrap.md#inspect-and-clean-up-target-uploads).

## Helios source rename

The primary command is now `helios`, with a `bedrock` compatibility entrypoint.
New manifests use `helios.yaml`. An existing sole `bedrock.yaml` still loads;
when both files exist, select one explicitly using `--manifest` or remove the
duplicate. A source filename change requires a new reviewed deploy digest.

Named-target `deploy` and `check` forward the selected filename explicitly,
so a supported older daemon does not choose its own default. The legacy
`deploy --to` transport retains its existing wire request: deploying a new
`helios.yaml` through that transport requires a daemon that understands the
new filename. Until then, keep `bedrock.yaml` for that workflow. Older hosts
without named-target capabilities must follow their existing deployment path.

Both entrypoints still use the Bedrock state directory, socket, services,
Docker identities and stored formats. `HELIOS_*` configuration names accept
the corresponding `BEDROCK_*` fallback. Different nonempty values are refused;
an explicit corresponding flag overrides its environment settings. Machine
identity, encrypted integration state and existing backup repositories retain
their original identities. The physical migration and live rollout are
separate work described in the [rename plan](../operations/helios-rename-plan.md).
