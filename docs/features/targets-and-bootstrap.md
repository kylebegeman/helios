# Named targets and portable bootstrap

Named targets let the same Helios CLI plan, inspect and operate a remote
machine through SSH. Select the machine explicitly on every invocation.
Connection failures never fall back to the local machine.

## Configure and verify a target

First establish the host's SSH key through your normal trusted channel. Helios
uses strict host-key checking and noninteractive SSH, including for bootstrap.
An existing SSH configuration alias can supply connection settings.

The examples below require Helios already installed on the target. For a fresh
host, save the target, complete [portable bootstrap](#write-a-portable-profile),
then run `helios target verify staging`.

```sh
helios target set staging --ssh bedrock-staging --sudo
helios target verify staging
helios target list
bedrock --target staging status --json
bedrock --target staging check . --host
bedrock --target staging deploy . --plan --json
bedrock --target staging deploy . --digest <target-plan-digest>
```

`target verify` pins the reported machine identity. An unexpected identity is
refused. Inspect a replaced machine before deliberately changing its target
configuration. `--targets-file` selects a separate local configuration; the
default is `~/.bedrock/targets.json`. `--state-dir` and `--socket` overrides
apply consistently to target capability queries, uploads and operations.

A target plan's digest binds its connection settings, observed machine identity,
the selected remote state directory and socket, and uploaded source or restore
inputs. Changing any of these requires a fresh plan. `--yes` applies without
interactive confirmation. Target announcements use stderr so command JSON, encrypted exports and migration handoffs retain
their normal stdout contract. SSH exit codes are preserved.

Local sources for `deploy`, `check`, `rehearse`, `move stage` and `move test`
are uploaded as bounded checksum-addressed archives. Git trees follow Git's
tracked and unignored file selection; non-Git trees exclude `.git` and
`node_modules`. Named-target archives omit `.env` and `.env.*` files, including
nested ones. Supply runtime values through Helios's secret store. Alternate
manifest names and deploy restore files are supported. Source archives retain
internal symlinks and reject paths that escape the extraction root.

Artifacts remain privately cached on the target for retries and operation
recovery. Reused binary and data artifacts are checked against their checksum;
source artifacts are compared with the uploaded archive, including file bytes,
executable permissions and symlinks. A changed cache is refused rather than
replaced underneath an operation. Keep the state directory on a filesystem
with enough room for the source and restore inputs. `run --stdin` and recovery
identities stream stdin; planning does not consume it. `exec` streams it only
from a terminal or with `-i`, so SSH never reads a piped script's next lines.

For `secret set` and `integration set`, typed values are collected at the local
terminal with hidden prompts for secret fields, then streamed through SSH.
Integration prompts show the target's public settings and whether a secret is
set. A blank answer keeps that target field without fetching its secret value.
Piped secret values and `field=value` integration input pass through unchanged.
Malformed integration input is explained by line number without showing it.

## Inspect and clean up target uploads

Run these commands on the machine that holds the uploads, or select that machine
with its usual target flags.

```sh
helios artifacts status --json
helios artifacts cleanup
helios artifacts cleanup --apply
```

Status and cleanup preview show file sizes, eligibility and retention reasons.
Apply checks again under lock. The seven-day grace period starts at upload and
refreshes when a registered journal uses the object for a plan or operation. A recently finished operation also protects its inputs for
seven days. Unfinished operations, recovery reservations and upgrade
checkpoints protect their inputs for as long as they reference them.

New uploads live under `remote-artifacts-v1` in the selected state directory.
Before returning a path, Helios registers the actual consuming journal, including
a daemon reached through a socket with a different state directory. Reusing
the same bytes adds the new owner. Busy, missing, replaced or unreadable
journals hold their objects. The daemon needs to support managed uploads.
With local execution, the first upload initializes the journal if needed.

The original `remote-artifacts` directory is counted in the report and kept
indefinitely. Its objects have no record of which journals used them.

## Write a portable profile

A profile contains a host configuration, an exact Helios version, reviewed
Linux binary checksums and integration names. It contains no private identity
or integration values.

```sh
helios host profile write staging.json \
  --hostname staging --version 0.7.29 \
  --checksum linux_arm64=<reviewed-sha256> \
  --integration storage,email
helios host profile check staging.json
bedrock --target staging host bootstrap --profile staging.json --plan
bedrock --target staging host bootstrap --profile staging.json --yes
```

Use the checksum for the target architecture from the release’s signed
`SHA256SUMS`. Bootstrap probes the machine architecture, verifies the
signature with its pinned release key, and checks that the profile’s checksum
matches the signed entry before downloading the Linux build. Download-based
bootstrap requires a release with signed sums (0.7.16 or newer). For a local
Linux build, use `--binary ./bin/helios-linux-arm64`; its version and bytes must
match the profile. A development build may pin its reported development
version and a locally reviewed checksum.

On a fresh target, bootstrap stages the pinned executable in a private
directory on the installation filesystem. It checks the checksum, runs that
copy to verify its version, platform, machine identity and state compatibility,
then publishes the verified bytes. A rejected candidate is removed, so the
same target can retry with a corrected profile.

Bootstrap journals the entire sequence on the client. After installation it
checks the installed binary, creates the target's own secret
identity, transfers selected integrations, applies the host profile, installs the
daemon, then verifies the daemon and doctor. A different existing target binary
is refused; use compatibility-aware `upgrade` to replace it.

```sh
helios host bootstrap --resume
helios history --state-dir ~/.bedrock/bootstrap --socket '' --json
```

`--resume` replays unfinished receipts after their lease expires, using the
recorded target/profile and cached binary. Failed completed receipts can be
retried by submitting the profile again; steps adopt matching installed state.
`--journal-dir` or `BEDROCK_BOOTSTRAP_DIR` selects another local journal. Keep
that journal and the client secret store until bootstrap finishes. Approval
binds the full SSH connection and the immutable encrypted integration version.
A different source store with the same version number cannot satisfy that
approval; prepare a fresh plan if the source changes.

## Transfer integrations separately

Public transfer includes only explicitly selected integrations. It preserves
storage's repository password, which is required to read existing backups.
The target keeps its own age identity.

```sh
bedrock --target staging secret recipient
helios integration export storage email --to <target-age-recipient> \
  | bedrock --target staging integration import storage email
```

The recipient-bound ciphertext expires after ten minutes. Import validates
its version, kind, expiry, recipient and requested integration scope before
one atomic secret-store update. Matching imports are idempotent; conflicting
values require explicit `--replace`. Deploy keys and hook keys are excluded
from this public integration transfer. Application secrets use `move secrets`.
