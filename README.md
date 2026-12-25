<div align="center">

<img src="./assets/helios.svg" alt="" width="88" height="88">

# Helios

**One small program that runs your machines.**

Builds, certificates, secrets, backups, health checks and alerts.<br>
Everything a server needs for the apps it hosts, from a single static binary.

<a href="https://github.com/kylebegeman/helios/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/kylebegeman/helios?style=for-the-badge&color=9a3412&label=release"></a>
<a href="https://github.com/kylebegeman/helios/actions/workflows/ci.yml?query=branch%3Anext"><img alt="CI status" src="https://img.shields.io/github/actions/workflow/status/kylebegeman/helios/ci.yml?branch=next&style=for-the-badge&label=CI"></a>
<img alt="Go 1.26 or newer" src="https://img.shields.io/badge/go-1.26-00ADD8?style=for-the-badge&logo=go&logoColor=white">
<a href="./LICENSE"><img alt="Apache 2.0 license" src="https://img.shields.io/badge/license-Apache--2.0-555555?style=for-the-badge"></a>

[Quick start](#quick-start) · [Manifest](#an-apps-manifest) · [Isolation](#how-apps-are-kept-apart) · [Deploys](#deploying-without-a-pipeline) · [Backups](#backups-that-restore) · [Commands](#commands) · [Docs](#status-and-docs)

</div>

<br>

## Renaming to Helios

Helios is the new name for Bedrock. The source module and primary command are
now `helios`; `bedrock` remains a compatibility entrypoint. New projects use
`helios.yaml`. Existing `bedrock.yaml` files are supported; if both defaults
exist, select one with `--manifest` or remove the duplicate.

This source rename preserves the Bedrock installation layout, service names,
Docker resources, sealed credentials and backup identities. Both commands
use the same state and daemon. `HELIOS_*` configuration variables are accepted
alongside their `BEDROCK_*` aliases; conflicting values are refused unless an
explicit corresponding flag overrides them. Workloads receive both sets of
app, workload and revision metadata variables.

The GitHub repository and release channel use `kylebegeman/helios`. Release
builds produce Helios assets and identical legacy-named assets for older
upgraders. See the [migration record](docs/operations/helios-rename-plan.md)
for the completed source and host rollout.

## Why Helios

- **One binary, nothing to install underneath.** A static Go binary installs and operates the whole machine. There is no agent to babysit, no runtime to keep current, and no control plane to pay for.
- **The manifest is the entire interface.** An app describes itself in `helios.yaml`. Everything else follows from that file: DNS records, certificates, secrets, data services, health, backups and alerts.
- **Isolation you get by default, not by remembering.** Read-only root, no Linux capabilities, no privilege escalation, a non-root user, and a private network per app. The manifest holds the explicit ways out, and `helios exposure` shows what each container really got.
- **Backups that are proven rather than hoped for.** Every backup is quiesced and consistent, and `helios drill` restores it beside the app, starts the app on it and verifies it on a schedule.
- **No pipeline required.** `git push helios main` deploys and streams every step back. A push whose deploy fails is refused, so the branch on the machine is always what runs.

## How a deploy works

```mermaid
flowchart LR
  M["helios.yaml"] --> DNS["confirm<br/>DNS"]
  DNS --> SEC["make<br/>secrets"]
  SEC --> DATA["ready<br/>data"]
  DATA --> BUILD["build<br/>images"]
  BUILD --> REL["run release<br/>workloads"]
  REL --> START["start beside<br/>the old"]
  START --> CHK["run<br/>checks"]
  CHK --> SW["switch<br/>the edge"]
  SW --> CERT["wait for<br/>certificates"]
  CERT --> CHK2["check through<br/>the edge"]
  CHK2 --> RET["retire the<br/>old revision"]
  RET -.->|"helios rollback"| START
```

After the switch, the deploy waits up to 5 minutes for each host to serve a
real certificate. The edge can stop trying when an early attempt fails at the
certificate authority, so a host still without one after 90 seconds has the
edge asked to start over, at most twice, and the step says so each time. A
host that still has none fails the deploy, which switches the edge back.

The old revision is retained. `helios rollback` brings it back when the data
compatibility contract permits it; unsafe data transitions require an explicit
checkpoint restore. Every container receives `HELIOS_APP`, `HELIOS_WORKLOAD` and
`HELIOS_REVISION`, along with the corresponding `BEDROCK_*` aliases.

## Quick start

```sh
helios host setup                   # prepare a fresh Ubuntu or Debian machine
helios integration set cloudflare   # DNS records for your hosts
helios integration set storage      # Backblaze B2 or any S3 store, for backups
helios integration set email        # SMTP, for alerts
helios integration set pushover     # or ntfy: alerts that reach a phone
helios integration set loom_webhook # a Loom thread per critical incident

mkdir -p my-app/public && cd my-app
echo '<h1>Hello from Helios</h1>' > public/index.html
helios init my-app --kind static --host app.example.com
helios check .                      # validate the manifest and site files
helios deploy .                     # deploy the site and switch the edge
helios status                       # health, traffic, errors, backups

helios launch https://github.com/you/site --host site.example.com  # or from a repository
```

Helios needs Ubuntu 22.04 or 24.04, or Debian 12 or 13, on x86_64 or aarch64.

## An app's manifest

An app describes itself in `helios.yaml` at the root of its source.
`helios init` writes a commented one for the shape you are building, so a
new app never starts from a blank file:

```sh
helios init blog --kind static --host blog.example.com
helios init api --host api.example.com --postgres
helios init mailer --kind worker
helios init nightly --kind cron --schedule "0 4 * * *"
```

It only writes a file; nothing on a machine is touched. What it writes is
parsed and validated before it reaches disk, so a generated manifest always
loads. Here is one in full:

```yaml
app: hello
description: What this is for
owner: personal
workloads:
  web:
    kind: web              # web, static, worker, cron or release
    build: {context: .}    # or image: ghcr.io/you/hello:1.2
    port: 8000
    routes:
      - host: hello.example.com
        dns: direct        # helios keeps the Cloudflare record (or proxied)
        # origin_pull: required  # with dns: proxied; see Authenticated origin pulls
      - host: example.com
        path: /hello       # a prefix; longest wins on a host
    env: {GREETING: hello}
    secrets: [API_KEY]     # names only; values live in helios's store
    health: {path: /healthz}
    resources: {memory: 256m, cpus: 0.5}   # memory defaults to 2g
    tmpfs: [/app/.cache]   # writable in memory; the root filesystem is read-only
    # dns_servers: [192.0.2.53, "2001:db8::53"] # optional resolvers for this workload
    # user: "1000:1000"    # default: the image's user, or nobody for a root image
    # capabilities: [NET_BIND_SERVICE]     # default: none at all
    # writable_root: true  # the explicit way out of a read-only root
    # privileged: true     # for the rare workload that runs containers
  site:
    kind: static
    dir: public            # served by a file server
    routes: [{host: www.example.com}]
  nightly:
    kind: cron
    image: alpine:3.21
    schedule: "0 2 * * *"  # five fields, UTC
    command: [sh, -c, "echo tidy"]
    mounts: [{volume: files, path: /files}]
data:
  postgres: {version: "16"}  # DATABASE_URL reaches every workload
  volumes:
    files: {description: What people upload}
backup:                      # optional; an app with data is backed up
  schedule: "0 3 * * *"      #   nightly at 03:00 UTC (the default)
  drill: "0 4 * * 0"         #   restored and verified on Sundays (the default)
  keep: {daily: 7, weekly: 4, monthly: 6}
  verify: {sql: select count(*) from posts, at_least: 1}
checks:
  - url: https://hello.example.com/
    contains: hello
```

A cron workload runs on its schedule, in UTC, one run at a time, and a run
still going when the next is due skips that one. `helios jobs <app>` lists its
runs by ID, and `helios logs <app> --job <id>` shows what one printed, even
after its container is gone. To pause it without a deploy, `helios cron hold
<app> <workload> --until <time> --reason <text>` holds it until an RFC 3339
time at most 14 days ahead. A hold doesn't stop a run already going, and when
it ends the workload runs at its next scheduled time, with no run to catch up
on the ones it held. `helios cron release <app> <workload>` ends a hold early.
`helios status`, `helios jobs` and `helios ps` show the hold and its reason,
and the daemon sends it as a notice, then as a warning on its last day.

<details>
<summary><b>A larger app, with releases, singletons and derived secrets</b></summary>

<br>

An app with several parts, such as Loom's Core, uses a few more fields:

```yaml
app: core
workloads:
  api:
    kind: web
    build: {target: server}      # workloads built alike share one image
    port: 4773
    routes:
      - host: core.example.com
        path: /api
      - host: runners.example.com
        port: 4774               # a route may reach another port
    aliases: [control]           # more names on the app's network; "api" is one
    singleton: true              # never two at once: the old one stops first
    grace: 60s                   # time to stop before it is killed (10s)
    secrets: [API_DATABASE_URL]
  worker:
    kind: worker
    build: {target: server}
    health:
      command: [node, bin/ready.js]   # run inside; exit 0 means ready
      timeout: 5m
    resources: {pids: 2048}
  migrate:
    kind: release                # runs once per deploy, before anything starts
    order: 1                     # lower first, then by name
    build: {target: server}
    command: [node, bin/migrate.js]
    secrets: [MIGRATION_DATABASE_URL]
    timeout: 10m
data:
  postgres:
    version: "17"
    image: pgvector/pgvector:0.8.0-pg17   # default postgres:<version>-alpine
    user: core_admin             # the superuser; default the app's name
    database: core
    init: deploy/postgres        # first-run scripts, from the source
    secrets: [API_PASSWORD]      # given to the first-run scripts
    database_url: false          # no automatic DATABASE_URL
  objects: {}                    # a MinIO of the app's own at {objects}:9000
secrets:
  generate:                      # made once, when missing
    API_PASSWORD: hex:32         # hex, base64 or base64url of N bytes; value:TEXT
  derive:                        # made again whenever a source changes
    API_DATABASE_URL: "postgres://core_api:{API_PASSWORD}@{postgres}:5432/core"
    MIGRATION_DATABASE_URL: "postgres://core_admin:{BEDROCK_POSTGRES_PASSWORD}@{postgres}:5432/core"
```

Helios seals generated and derived values at rest. Workloads that request
them receive the values in their environment, visible to Docker administrators. `{postgres}` and `{objects}` are the data services' names on the
app's network, the object store's root user is `MINIO_ROOT_USER` and
`MINIO_ROOT_PASSWORD`, and `{sha256:NAME}` is the hex SHA-256 of a secret.
A release that fails stops the deploy before anything new starts. A
singleton that fails to come up is replaced by its predecessor again. A
backup holds the database, volumes included in backups, the object store's files and the
first-run scripts, so a restore on a new machine rebuilds the same roles
before it loads the dump. `helios run --secret NAME` gives a one-off command
one more secret, and `helios run --stdin` hands it this terminal's input
without recording it anywhere. `helios exec` reads standard input only at a
terminal or with `-i`, so in a script piped to `bash -s` it leaves the
script's next lines alone. Piping or redirecting input into it needs `-i`
before the `--`, as in
`helios exec site -i -- sh -c 'cat > /data/import.csv' < import.csv`; without
`-i` the command reads nothing.

One source can hold several apps, such as a product and a worker that runs
other people's code apart from its data: `helios deploy <dir> --manifest
helios.worker.yaml` deploys the other one, and `helios secret copy <app> NAME
<other-app>` gives it a secret the first made, without showing it.

</details>

<details>
<summary><b>A port on the machine itself, past the edge</b></summary>

<br>

Traffic that isn't HTTP on a hostname, such as Headscale's STUN, is published
on the machine's own address instead of routed through the edge:

```yaml
app: headscale
workloads:
  server:
    kind: web
    image: headscale/headscale:0.26
    port: 8080
    routes: [{host: hs.example.com}]
    singleton: true              # required: two copies can't hold one port
    ports:
      - port: 3478               # the container's port
        protocol: udp            # tcp (the default) or udp
        # host_port: 3478        # the machine's port; default the same
        # address: 203.0.113.4   # one of the machine's addresses; default all
```

Only web and worker workloads publish ports, and only as singletons: a deploy
starts the new container beside the old one, and the two can't hold one port,
so a singleton's old container stops first. 22, 80, 443 and 5000 are the
machine's own. A port another app on the machine already publishes is refused
while the deploy is still a plan, and the plan lists what it will publish.
One-off jobs, drills and previews publish nothing.

Docker opens a published port ahead of ufw's rules, so the firewall neither
opens nor closes it: anyone can reach it. Deploys don't change the firewall,
so add the rule yourself, once, on the machine:

```sh
ufw allow 3478/udp
```

That rule changes nothing about what is reachable; it makes `ufw status` say
what is open. `helios doctor` lists every port an app publishes on a public
address, and warns about one ufw has no rule for, or allows only from some
sources, since Docker publishes it to everyone either way. To keep a port off
the internet, give it a private `address`, such as the machine's address on a
private network or tailnet (100.64.0.0/10); ufw can't narrow it.

`helios host setup --web-from cloudflare` does not cover published ports.
Its guard holds 80 and 443 alone, so a published port still answers anyone
who knows the machine's address, and the doctor says so beside each one.

</details>

## How apps are kept apart

Each app runs as if it were alone on the machine.

```mermaid
flowchart TB
  NET(["the internet"]) --> EDGE["Caddy edge<br/>certificates and routing"]
  EDGE --> A1["web"]
  EDGE --> B1["web"]
  subgraph APPA ["app: hello"]
    A1 --- A2[("postgres")]
    A1 --- A3["worker"]
  end
  subgraph APPB ["app: notes"]
    B1 --- B2[("postgres")]
  end
```

Its workloads share a network with each other and its database; the ones that
serve traffic also share a network with the edge, and with nothing else. No app
can reach another app's containers or database, or the edge's admin API, which
is a socket only the machine reaches.

A volume is `bedrock-<app>-<volume>` to Docker, and either name can hold a
hyphen, so the volume `runner-state` of an app `loom` and the volume `state` of
an app `loom-runner` would be one. The second deploy is refused while it is
still a plan. Two apps that already share a volume, from before Helios checked,
go on deploying with it, and the plan says so.

| Default | What a workload gets |
|---|---|
| **User** | the image's user, or `nobody` when the image would run as root |
| **Capabilities** | none at all |
| **Privilege escalation** | refused |
| **Root filesystem** | read-only, with `/tmp` in memory |
| **Memory** | 2 GiB |
| **Processes** | 4096 |

The manifest fields above are the explicit ways out, and `helios exposure`
shows each container as Docker runs it: its user, privileges, root filesystem,
networks, published ports and mounts, and anything that shares a network it
shouldn't.

## Deploying without a pipeline

A route with `dns: direct` or `dns: proxied` gets its Cloudflare record from
the deploy, which refuses a record that points at another machine; `helios
dns point <host>` moves one on purpose. Retiring a route, or the app, removes
its record, and the plan names it. The record stays while a name that is still
routed here is a CNAME to it. A route that stays and only loses its `dns` keeps
the record, which is yours to look after from then on: it doesn't go with the
route or the app any more. `helios dns` explains every host; `helios dns audit`
finds records that point here with nothing routed, and `helios dns drop <host>`
deletes one: only the A and AAAA records at exactly that name, only when each
points at this machine, and only when no app here routes the host or a name that
is a CNAME to it. A wildcard goes only when it is named itself.

An app is told who its visitor is in `X-Forwarded-For` and `X-Real-IP`: one
address each, whatever the request claimed. Behind Cloudflare's proxy that
is the visitor Cloudflare names, believed only on connections from
Cloudflare's own ranges, which `helios host setup` keeps on every machine.

A proxied record hides the machine's address, but only until someone learns
it. `helios host setup --web-from cloudflare` makes that not matter: public web traffic on ports 80 and 443 must come from Cloudflare's proxies.
The guard also permits its built-in private, mesh and loopback ranges. Setup reads Cloudflare's published ranges and allows them in ufw
before it removes the open rules. Docker forwards the edge's published ports
past ufw, so setup also puts a guard in Docker's `DOCKER-USER` chain, run
again at every boot before Docker starts. It keeps a copy of the ranges in
`/etc/bedrock/cloudflare-ranges.json` for when the list can't be read, and `helios host
reconcile` keeps it current. Every route must
then be `dns: proxied`: setup refuses while an app routes a host any other
way, and `deploy`, `rollback` and `dns point` refuse to add one. SSH stays
reachable, keys only. Running setup again keeps the setting unless
`--web-from` is given, and `--web-from anyone` opens the web again. The guard
covers 80 and 443 only: a port an app publishes on a public address with
`ports:` stays open to anyone, and `helios doctor` says so.

`helios git allow <app> <public key>` lets a key push that app and nothing
else. Then, from the app's checkout:

```sh
git remote add helios bedrock@<machine>:<app>.git
git push helios main        # deploys, and streams every step back
```

A push whose deploy fails is refused, so the branch on the machine is what
runs. `helios deploy . --to bedrock@<machine>` sends a working tree the same
way, commit or not. `helios git webhook <app> --repo git@github.com:you/app.git`
deploys when GitHub says the branch moved, with a deploy key and secret
helios makes and shows once. A webhook retry uses the original delivery's
claim, including after failure or restart. Check `helios git webhooks` and
`helios history` before an explicit deploy from a freshly checked source.
See [webhook delivery and recovery](docs/features/deployment-sources.md#git-webhook-deliveries).

A push key says who may push; it doesn't say a person wrote what was
pushed. `helios git signers add <name> <public key>` allows a person's SSH
signing key, and `helios git require-signed <app>` then deploys that app
only from a tip commit one of them signed, over push and webhook alike. An
unsigned commit, a key nobody allowed, a GPG signature (GitHub signs the
merges it makes that way) or a key not allowed to sign git commits is
refused before anything is built, and the refusal names who may sign. A
tree sent with `--to bedrock@` has no commit to check, so it is refused
too, and so is a push that adds a `refs/replace/` ref, which could change
what a signed commit deploys. To sign, set `git config gpg.format ssh`, `git config user.signingkey
~/.ssh/id_ed25519.pub` and `git config commit.gpgsign true` where you
commit, and allow the signer before requiring signatures. Root is the
break glass: `helios deploy` on the machine or `--to root@`, `rollback`,
`launch`, `preview up` and `recover` aren't held to signatures. The policy
lives in `/etc/bedrock/git`, and `helios recover` and `helios move` don't
carry it yet, so run `signers add` and `require-signed` again on a
recovered machine.

`helios launch <repository> --host <hostname>` takes a repository from
nothing to running: it fetches the branch, works out what the source is (a
Dockerfile, or a built site), writes the manifest it is missing and deploys
it. What it guesses is deliberately narrow; anything else is refused with a
suggestion.

`helios preview up <repository> --branch <branch> --domain preview.example.com`
runs a branch as its own app beside the one it is a branch of: a derived
name, its own containers and an empty database, at hostnames under the
preview domain, with every route behind a sign-in (`auth: loom`, below).
Run `preview up` again for the same branch to update it. `helios preview ls`
lists previews. `helios preview down <preview>` removes one and its data.
Use `helios preview pin <preview>` to retain a branch, then review
`helios preview prune --older-than 7d --plan` to clean up unpinned previews.
Pins survive updates and rollbacks. Preview checks retain application and
routed assertions; external checks that cannot be rewritten are reported.

A staged move starts with `helios move rehearse <app> --to <target-hostname>`
and `helios move test <source> --handoff rehearsal.json`. The final capture,
`helios move final`, persistently fences source writers. `move stage` restores
that exact capture privately, then `move cutover` deliberately admits target
writers and traffic. The source stays stopped across restarts. Both machines
read the same backup repository, and `move secrets` preserves app credentials.
See [safe moves](docs/features/safe-moves.md) for planning downtime, retrying
cutover and deliberately resuming or retiring the source. The older `move out`
and `move in` commands remain available for manual copies.

`helios remove <app>` takes an app off the machine and keeps its volumes,
database and sealed secrets, so it can come back with what it had. `--data`
removes those too, and `--secrets` forgets only the secrets. An app removed
without its data can be cleared later: `helios remove <app> --data` for an
app that is no longer on the machine finds what it left behind (its sealed
secrets, volumes, database and networks), names each one in the plan and
removes them. A volume that another app here names stays, and so does an image
that another app uses. A volume whose name can also be that of a longer-named
app on record, such as `loom-runner` beside `loom`, is left to that one, and the
plan says so and what clears it.

The DNS records helios made for the app go with it if they still point at this
machine, those of a deploy that failed among them, unless another app here
routes the host or a name that is a CNAME to it. Then the record stays. The plan
names an app that shares the host, and the output gives the reason for each
record it leaves. If the app alone answers something that Helios itself uses,
through the edge or at a port it publishes, the plan says what stops and which
command changes it. That can be the storage endpoint, the ntfy or mail server
for alerts, or the page this machine checks itself by.

Removing an app starts a 30-day waiting period for its backup bucket. After
`--data`, those backups are the only way to restore the removed data. The plan
gives the date of the last one on record here, or says that there is none. It
doesn't look into the bucket: `helios drill <app>` proves a backup before you
rely on it. If the app has sealed secrets, no backup of it can be restored
without them, and `--data` removes those too. To put a deployed app's data back
on the same machine, carry them over the removal:

```sh
helios backup helios                      # a safety copy
helios move secrets blog --to $(helios secret recipient) > blog.age
helios remove blog --data
helios move secrets blog --accept < blog.age   # within ten minutes
helios restore blog
```

The machine backup keeps the secrets only as long as its own snapshots last (7
daily, 4 weekly and 6 monthly), and a machine is recovered from it only while
it has no apps. A snapshot from before Helios 0.7.30, of an app that has
secrets, can't be restored this way: it is checked against the revision it was
made of, which the removal forgets.

`helios storage` shows the date and any ownership hold. At expiry the sweep
can delete an empty bucket or a remainder containing only proven local
snapshots. **An intact restic repository requires review at the storage
provider.** Helios has no local receipt for its packs, keys, indexes or
configuration, and another machine can write to the same bucket. A held
repository stays recoverable while intact and continues to incur storage
charges. `helios storage keep <app>` cancels expiry. An early
`helios storage purge <app>` applies the same ownership checks. Redeploying
the app clears the removal record. A move leaves the bucket with the
destination. See [storage watch](docs/features/storage-watch.md).

## Named machines and portable setup

Save and verify an SSH target, then select it explicitly for inspection or
operations. Plans bind the connection, machine identity and uploaded source.

```sh
helios target set staging --ssh helios-staging --sudo
helios target verify staging
helios --target staging check . --host
helios --target staging deploy . --plan
```

`helios artifacts status` shows how much space target uploads use and why each
managed object is kept. `helios artifacts cleanup` previews removals. Add
`--apply` to remove unreferenced uploads after seven days. Legacy uploads
are retained indefinitely.

Portable profiles pin the host configuration, binary version/checksum and
integration names. `helios --target staging host bootstrap --profile
staging.json` verifies a staged binary against the profile, machine and existing
state before installing it. Rejected candidates leave fresh targets ready to
retry. Client receipts allow interrupted setup to resume.
Selected integrations are transferred as recipient-bound age ciphertext while
the destination keeps its own identity. See
[named targets and bootstrap](docs/features/targets-and-bootstrap.md) for the
complete workflow, and [compatibility](docs/features/compatibility.md) for
upgrade preflight and state checkpoint guarantees.

## A sign-in in front of a route

A route marked `auth: loom` is put behind a Loom Core's sign-in by the edge:
the app behind it never sees a request from someone who is not signed in,
and needs no auth code of its own. `helios integration set loom` names the
Core's verify endpoint. A machine without that integration refuses to
deploy a guarded route rather than serve it open, and previews rely on it.
A Core can be an app on the same machine. `helios remove` then refuses to take
it away while another app there has a guarded route, which nobody could pass
without it, and names the ways on. It doesn't refuse an old copy once the Core's
name leads to another machine, because the edge asks there, nor the target of a
move that is given up before its cutover is complete.

A sign-in kept at Cloudflare instead, a Cloudflare Access application on a
`dns: proxied` host, stands in front of the certificate authority too. Give
it a bypass policy for `/.well-known/acme-challenge/*`, or the host's first
certificate can't be issued and its first deploy fails at the certificates
step.

## Authenticated origin pulls

A `dns: proxied` host publishes Cloudflare's addresses.
`helios host setup --web-from cloudflare` restricts public web ingress to
Cloudflare's proxy ranges. The host also accepts private, loopback and mesh
sources. Any Cloudflare zone can point at the origin's address.
With `origin_pull` on its routes, a host takes only the connections that
present the client certificate Cloudflare holds for it, checked during the
TLS handshake:

```yaml
routes:
  - host: shop.example.com
    dns: proxied
    origin_pull: required    # optional while Cloudflare starts presenting it
```

Turning it on for a host goes in this order:

1. Mint the certificate. On the machine, or from your computer with
   `--target`, where the certificate is made locally and only its CA goes
   to the machine:

   ```sh
   helios edge origin-pull mint shop.example.com --out shop.example.com.pem
   ```

   This makes a CA and a client certificate it signs, both good for a year.
   The edge trusts the CA at once, and the CA's key is thrown away, so
   nothing can sign another certificate the edge takes. The file gets the
   certificate and then its key, readable by you alone. `--out` must name a
   file that doesn't exist yet, so no key is ever written over. If the
   machine keeps the CA but its edge doesn't reload, the file is still
   written and mint says so. With `--target`, if the machine then can't be
   asked whether it kept the CA, the file is kept too, and mint names the
   `list` and `forget` commands that check or drop the CA there before you
   upload anything.
2. Upload it in the Cloudflare dashboard, under SSL/TLS, Origin Server,
   Authenticated Origin Pulls, Per-hostname: choose Upload certificate,
   paste the file's `CERTIFICATE` block as the certificate and its
   `PRIVATE KEY` block as the private key, and associate the certificate
   with the hostname. Cloudflare presents it once the hostname is
   associated. Then delete the file: it holds the only copy of the key.
3. Set the zone's SSL/TLS encryption mode to Full (strict).
4. Deploy with `origin_pull: optional`. The edge checks a certificate that
   is presented and still lets a connection without one through, so nothing
   breaks while Cloudflare starts presenting it. A request whose certificate
   the edge checked is in its access log on the machine, with the
   certificate's name:

   ```sh
   docker logs --since 10m bedrock-edge 2>&1 | grep -F '"client_common_name":"shop.example.com"'
   ```

5. Only once requests through Cloudflare show up there, deploy with
   `origin_pull: required`. From then on a connection that doesn't present
   the certificate is refused before it sends a request.

A deploy, rollback, move or recovery cutover that would leave a host
requiring origin pull with no CA the edge trusts is refused while it is
still a plan, since the edge would refuse every connection to it. That
includes a host another app on the machine requires, even when the app
being deployed sets `origin_pull: optional` for it or leaves it out.
`helios edge origin-pull list` shows each host's mode and the CAs it
trusts, until when; `--json` adds each CA's PEM.

What to know before turning it on:

- **Full (strict), never Flexible.** A host with `origin_pull`, optional or
  required, answers plain HTTP on port 80 only with a 308 redirect to HTTPS,
  since there is no certificate to check over it. Under Flexible, Cloudflare
  reaches the machine over plain HTTP, hands that redirect back to the
  visitor, and sends the next request over plain HTTP again, round the same
  loop for good.
- **421 for a mismatched name.** Once the edge checks certificates for any
  host on the machine, every HTTPS request to it, for any host, must name
  the same host in its TLS handshake (SNI) as in its Host header. One whose
  Host header differs from the name in its handshake gets 421 Misdirected
  Request. A connection whose handshake names no host, such as `curl` to
  the machine's address with only a Host header, fails during the TLS
  handshake and never gets an HTTP status. Without that, a connection made
  under another host's name, which asks for no certificate, could carry the
  protected host's Host header. Cloudflare sends the hostname in both; an
  Origin Rule that rewrites one without the other gets 421 too.
- **Hosts deeper than one level.** Cloudflare's Universal SSL certificate
  covers the zone and one level below it, `shop.example.com` but not
  `eu.shop.example.com`. A proxied host deeper than that needs an edge
  certificate at Cloudflare that covers it, an advanced or a custom one, or
  visitors never get as far as the machine.
- **10 per zone.** Cloudflare allows 10 per-hostname certificates per zone,
  and each host gets its own, so a zone has at most 10 hosts with
  `origin_pull`, and rotating one needs a free place for its new certificate
  until the old one is deleted.
- **Never the shared certificate.** Cloudflare's global authenticated origin
  pull certificate is shared by every Cloudflare account, so it proves only
  that a connection came through Cloudflare, not through your zone. Helios checks the CA's host-specific subject during import and each time
  it builds the edge policy. Use the CA from `helios edge origin-pull mint`
  for that exact host. Previously imported generic CAs need replacement
  before upgrading a host that requires origin pull.
- **Never on a `dns: direct` host.** Its visitors connect to the machine
  themselves, with no certificate to present, so the manifest check refuses
  `origin_pull` without `dns: proxied`. Every route to a host within one
  app's manifest must set the same `origin_pull`, and an app's previews
  never set it, since Cloudflare holds no certificate for a preview's
  hostname.
- **One host, several apps.** Apps that route different paths of one host
  may set different `origin_pull`, so they can switch the host one deploy
  at a time, in either order. The host takes the strictest mode any of
  them asks for, so an app that relaxes a host another app still requires
  leaves it required. When the only app that asked for it is removed, the
  host stops asking, and the plan of `helios remove` names the apps that are
  still served there.

To rotate, mint again into a new file, upload that certificate at
Cloudflare, associate the hostname with it, and delete the old certificate
there. Rotating always means minting again: nothing renews a certificate,
and the CA that signed the old one can sign nothing more. helios keeps
trusting the old CA beside the new one until you forget it, so the host
keeps working while Cloudflare switches. helios can't see which certificate
Cloudflare presents, so forget the old CA once Cloudflare presents the new
certificate; `mint` prints the command when the host trusts an older CA.
An old CA left to run out becomes a critical alert, and only `forget`
clears it, since trusting or minting another CA never drops one:

```sh
helios edge origin-pull mint shop.example.com --out shop.example.com-2.pem
# Once Cloudflare presents the new certificate, drop the old CA:
helios edge origin-pull list
helios edge origin-pull forget shop.example.com sha256:<fingerprint>
```

`forget` without a fingerprint drops every CA the host trusts. It won't
leave a host that requires origin pull with none, since the edge would then
refuse every connection to it; deploy the host with `origin_pull: optional`
or without `origin_pull` first.

The daemon warns 30 days before each CA a host trusts runs out. For an old
CA beside a newer one, the warning says to forget it once Cloudflare
presents the new certificate. A CA that runs out while the host still
trusts it beside a newer one is a critical alert in either mode, since the
edge then refuses the certificate Cloudflare may still present with it; it
stays open until you forget that CA. A host that requires origin pull with
no usable CA left is a critical alert too. A host that no app sets
`origin_pull` for raises no alert, whatever its CAs, since the edge asks
it for no certificate.

When a CA runs out, the daemon reloads the edge, so an optional host whose
last CA ran out then checks no certificate; until that reload, the edge
refuses the expired one. An edge that isn't answering then, or when the
daemon starts after a CA ran out, is reloaded within a minute of
answering. `helios upgrade` refuses a build without origin-pull support
while any host sets `origin_pull`, since that build's edge would stop
checking the certificate. Moving an app that requires it needs the CA on
the other machine first; see [safe moves](docs/features/safe-moves.md).

## A Loom thread for each critical incident

A critical incident can open a thread in Loom that already holds what was
known when it began: the change before it, its logs, earlier incidents and
upstream status. In Loom, make a scheduled task with a webhook trigger that
starts a new thread for each run. Have it ask for approval, and give it no
tools that write, because its evidence holds log lines that anyone who
reaches an app can put words into. Set its signature check to header
`x-helios-signature`, hex, prefix `sha256=`, with a secret of 16 to 512
characters. Its prompt should treat `{{body.message}}` and
`{{body.evidence}}` as data, and stop when `{{body.transition}}` is `test`.
Then on the machine:

```sh
helios integration set loom_webhook    # the task's relay URL and the secret
helios alerts test                     # probe the task; opens no thread
helios alerts test --leg loom_webhook  # a signed test; opens one thread
```

Only the task's URL on the T3 Connect relay is accepted,
`https://<relay>/v1/hooks/<endpoint>/<task>/<token>`, with no query. Loom's
own `/api/hooks` route is refused. Both values are kept secret, and an error
never repeats them.

Loom tells an agent, not a person, so it never goes alone. With
`loom_webhook` the only way set up, no alert goes out at all, and each
incident says `loom_webhook needs a person leg too; set email, pushover or
ntfy`, which `helios alerts` shows as NOT DELIVERED. This is checked when an
alert goes out, not when the integration is set.

The task hears of an incident once, at its first critical notice, so a
warning that grows critical is sent when it does. Warnings, daily repeats
and recoveries never reach it. The body carries the incident's id, host,
key, severity, message and opening time, and its evidence cut to fit 90,000
bytes. It is signed with the secret in `x-helios-signature`, as `sha256=`
and the hex HMAC-SHA256 of the body.

Each incident is sent at most once. Before the request goes out, Helios
writes a marker beside the incident, in
`/var/lib/bedrock/incidents/<id>/loom.json`, and never sends that incident
again while the marker is there. A request that never went out, one cut
off while it was written, or a 429, takes the marker back, so it is tried
again like any way that failed. It is tried until Loom takes it, even after
the outage has recovered or eased to a warning, and until then
`helios alerts show <id>` reads NOT DELIVERED. The daemon keeps that retry
in memory, so a restart drops it for an outage that has already recovered
or eased.
Otherwise the marker ends in one of these, which `helios alerts show <id>`
reads back:

- **delivered**: any 2xx.
- **refused**: a 3xx, 400, 401, 404, 405, 409, 410 or 413. The task turned
  it away, and it isn't sent again. It counts as this way's failed test, so
  `host:alerts` warns through the other ways until
  `helios alerts test --leg loom_webhook` passes or Loom takes a later
  incident.
- **ambiguous**: any other answer, or none, once the request went out, such
  as a 504 or a timeout. Loom may have opened the thread or may not. Helios
  won't risk a second one, so it isn't sent again: look for its thread in
  Loom. `helios alerts show` reads `ambiguous 504, not resent`.
- **sending**: the daemon stopped partway through. That too isn't sent
  again.

In Loom's connection settings, turn on "Hold webhook requests while this
computer is offline". The relay then keeps a request for up to 24 hours and
answers 202. Without it, an incident sent while Loom is offline gets a 503
or 504, which is ambiguous, and no thread opens. Loom checks a request the
relay held only once it is back, so a held incident is delivered but clears
no refusal, and a held probe or test shows nothing: `helios alerts test`
says the relay held it and keeps the last result.

`helios alerts test`, and the daemon's Monday test, send the task a probe
signed with a random key. A task that checks the signature turns it away
with a 401 and opens no thread, and that is a pass: the relay, the URL and
the signature check all work. A task that takes the probe would open a
thread for anyone who has its URL, so the test fails and says how to set
the check. `--leg loom_webhook` sends a test signed with the real secret,
which opens a thread whose prompt should stop at once. Neither leaves a
marker. A probe that passes never clears a refusal or a failed signed test;
a signed test that passes does.

## What Helios keeps an eye on

The daemon watches every app and the machine once a minute: containers
running, health paths and checks answering through the edge, certificates
valid and renewing, disk and memory, backups fresh (the machine's own too) and
drills passing, each workload able to write the volumes it mounts (checked
hourly), an operation holding the machine's operation lock for over 4 hours
(backups, drills and deploys wait behind it), backup retention deferred for
over 3 days, a backup bucket that grows unusually or holds mostly data no
snapshot uses, a removed app's bucket that could not be deleted, a nightly
storage sweep that failed or stopped, and any URL added with
`helios watch add` (the other machine's sites, say). A problem has to hold for three rounds before it becomes an
alert, one alert per app, and you hear once when it starts, once a day while
it lasts, and once when it recovers. An alert that grows graver, a warning
that becomes an outage, is told as soon as the graver state has held three
rounds too, rather than at the next daily repeat. One that eases, an outage
back to a warning, stays the outage until the milder state has held two
rounds, so an outage that flaps is told once.

A URL registered with `helios watch add` must use HTTP or HTTPS and a public
path. Paths appear in the watch list and alerts. User information, queries
and fragments are refused, including on redirects. An older registration
with one of these fields is disabled. Use the identifier shown by
`helios watch` with `helios watch remove`, then register a public health URL.
A watch can follow a redirect to another public site. Connections from public
checks use publicly routed addresses, including after DNS lookup or a redirect.
To monitor a local service, register its numeric address and port explicitly.
Only that socket receives the exception. A manifest's edge checks always use
public destinations. Application checks go directly to the app container.

A machine that is down can't say so, so machines that run Helios watch each
other with `helios peer`. Every minute each server asks the others for a
short summary over the mesh, checks their edge over the mesh, and checks their
public URLs from the outside. Together the three answers tell a machine that
is down from a Helios that has stopped, a broken mesh or a failing edge, and
one healthy machine sends the page for all of them. A peer that answers none
of the three is critical once most of the machines watching it agree. The
summary also shows what is quietly wrong on a peer: a backup over 36 hours
old, an overdue restore drill, or a way of sending alerts that has delivered
nothing in 8 days. A Mac can add its own view every minute and never pages.
See [peer watch](docs/features/peer-watch.md).

Before sending an email or phone alert, Helios checks the title and body
against the machine's retained credentials and, for app alerts, the app's
retained credentials and revision environment. When those details cannot be
checked, the alert gives the incident number so the operator can inspect it
on the machine. Retries and recovery notices use the same checks.

Alerts go out every way that is set up, all at once, and every incident told
in a round goes out together, so a slow way, such as Loom while it collects
an outage's evidence, never holds back a page. Email goes through the
`email` mail server, and through `email2` only when the first one fails, so the
same mail never arrives twice. Pushover or ntfy brings warnings and critical
incidents to a phone. A critical incident rings through Pushover every minute
until you acknowledge it, for up to an hour, and its recovery stops the
ringing. A way that fails is tried again on its own, with the wait between
tries growing to 15 minutes, so the ways that worked don't repeat themselves.
ntfy needs no account and can run on your own server, but it can't ring until
acknowledged, and a server of your own reaches an iPhone at once only with
`upstream-base-url: https://ntfy.sh` in its config.

`helios alerts test` sends a test alert each way and says how each did;
`--leg pushover` tests one. The daemon runs the same test every Monday at
09:15 UTC, and a way that fails becomes a warning the others deliver.

`helios alerts show <id>` shows one incident: when it opened and resolved,
when you were told, any alert that wasn't delivered, and how its Loom thread
went. `--evidence` adds what was known about it. For an app, that is the
last deploy or rollback and its steps, the logs from the 10 minutes before
the incident opened, and the app's signals over 6 hours. For the machine, it
is the deploys and rollbacks in the hour before. Both get the key's earlier
incidents. When any incident opens, the daemon collects local evidence once,
alongside alert delivery, even on machines without Loom. It redacts credentials
and private addresses and omits logs, step notes and messages if it cannot
read the secrets. Each snapshot has a 20-second collection budget and a
256 KiB file limit. A daily sweep expires snapshots after 30 days on disk.
Loom collects its own freshly redacted copy with upstream status at send time.

If the opening capture fails, the daemon logs the failure. The next
`alerts show --evidence` or `alerts review` retries when no snapshot is
available. A late collection may miss expired logs. A partial snapshot keeps
the opening context and records which sources failed. `--json` prints the
incident, its Loom delivery and its evidence.

`helios alerts review <id>` prints a blameless review in Markdown for you to
finish. Its timeline is filled in from the change before the incident, the
operations around it, the alerts and the Loom delivery, and the key's
earlier incidents. Log lines and step notes are left out of it. The blank
review is [docs/operations/incident-review.md](docs/operations/incident-review.md).

A backup stops an app's writers for at most 30 minutes. A writer the backup
stopped is not an alert until the pause has lasted 35 minutes, and then it is
a critical one.

A disk with under 5 GB free is critical. The daemon also keeps how much of the
disk is in use each hour for 90 days, and each minute of the last 6 hours in
memory. It fits a trend through each that a few odd samples can't swing. A lone
step each way, such as a cleanup or a large download, is set aside so only
steady growth counts. The 12 samples either side of a step say its size, so a
temp file that sits for a few samples can't pass for one. A passing bump, such
as a temp file or a nightly dump, is smoothed over, and so is a step undone
within 24 samples. Repeated steps, such as a nightly import, are read as the
rhythm they are. A disk the 7 day trend fills within 14 days is a warning, and
within 48 hours it is critical. A disk the 6 hour trend fills within 6 hours, as
a runaway log does, is critical too, but only while usage still climbs at half
that rate or more. Usage still climbs while it has reached its high, give or
take the noise, within the last 40 minutes, or while it comes in bursts, three
or more in a row, and the next is no later than one and a half times the longest
wait between them so far. It has to climb both as sampled and with the steps
set aside. A cleanup doesn't stop the climb: up to 40 minutes of a real fall
don't count, and after it the climb counts again from the bottom. The rate
counts only the rises, across whole bursts in the last 2 hours, or else the
newest two, so a runaway that writes every hour reads the same between its
bursts as at them. One download is one burst, so the disk goes quiet 40 minutes
after it ends. A runaway that has slowed stays critical while its slower rate
still fills the disk within 6 hours, and the alert then goes by that rate. The
alert, about free disk space, says how fast the disk is filling and which app's
data grew most. A disk with under 10% free is critical until there are 2 days of
hourly samples. After that it is a warning while the 7 day trend lasts beyond 14
days or isn't growing.

| Command | Shows |
|---|---|
| `helios alerts` | what is wrong now, and what was |
| `helios peer ls` | the machines this one watches, and the ones that may read it |
| `helios status` | health beside each app's requests, errors, p95, CPU, memory and disk |
| `helios ls` | the registry: owner, hosts, repository, last deploy, last backup |
| `helios exposure` | what each container may do and what reaches it |
| `helios doctor` | what to fix on this machine; changes nothing |

## Backups that restore

Backups go to one bucket per app with restic, encrypted with a password made
once per storage account.

App backups drain Helios-managed jobs, stop running workloads gracefully,
stop the object store, dump PostgreSQL, and snapshot the unchanged volume
files. **This is a maintenance window**: the app is unavailable for the capture
and upload, bounded to 30 minutes. Backups then restart exactly the containers
that were running, with the object store first. Retention runs after service is
restored. A forced shutdown aborts the capture instead of certifying an
inconsistent snapshot.

A volume the app rebuilds or fetches again, such as a cache, build output or a
local copy of data kept elsewhere, can stay out of its backups:

```yaml
data:
  volumes:
    state: {}
    cache:
      backup: false
```

The backup's plan names each volume it leaves out. Such a volume is empty after
every restore, drill and move: Helios creates it with nothing in it and says so,
and a drill gives it to its workload's user as a deploy does. Keep anything the
app can't rebuild in a volume that is backed up. A release's safety checkpoint
still copies every volume, so a rollback puts each back as it was. The
PostgreSQL dump is always backed up, and leaving out every volume of an app
with no database fails validation; to back up none of it, set `backup.off:
true` instead.

Every restic call a backup makes has a limit, so one stuck call can't hold the
machine's operations: opening the repository and clearing stale locks 5 minutes
each, a machine backup's upload 2 hours, forgetting old snapshots 15 minutes
and the prune that follows 1 hour. A machine backup also copies each data app's
pinned snapshot in with a 2 hour limit per app and archives the workload images
with a 1 hour limit. In the step that copies them, connecting to Docker, and
resolving and sizing the workload images, have a 2 minute limit each. A call
that runs out of time is stopped, and restic gets a minute to release its
repository lock. When retention fails or runs out of time after a snapshot was
taken, the snapshot is kept and the backup still counts as good:
`helios backups` shows "retention deferred" with the reason (so does
`helios status <app>` for an app's last good backup), and the next backup
applies retention again. Helios only forgets snapshots it has on record as
captured on this machine. Releases before 0.7.10 recorded an ID's first eight
characters. Such a record counts when the log of a backup on this machine names
the same snapshot, and stands for the one taken at the recorded time, to the
millisecond, if no other ID under the policy starts with the same eight. If
another machine's snapshot occupies a keep slot, Helios defers retention to
preserve the local restore point. A foreign removal candidate stays in place
and defers pruning. A successful retention check
prunes even when it forgot nothing, rewriting at most 2 GB. Once a week per
repository the prune after a backup runs without that cap, within the same
1 hour limit, so a repository with a lot to reclaim is caught up in one run; a
week with no backup catches up at the next one. Retention deferred on every
backup for over 3 days raises an alert, and so do three weekly full prunes in
a row that start and never finish. No successful machine backup for 36 hours raises a warning.
Before each backup Helios runs `restic unlock`, which removes only locks restic
considers stale (not refreshed for 30 minutes). It never removes a live lock,
so if a stopped call couldn't release its lock, a backup started within the
next 30 minutes can still find the repository locked and fail; the next
scheduled run goes through.

| Command | What it does |
|---|---|
| `helios backup <app>` | run one now |
| `helios backup helios` | preserve state, sealed secrets, images and pinned app recovery data |
| `helios drill <app>` | restore the latest snapshot beside the app, start it, verify, clean up |
| `helios restore <app>` | bring data onto a machine that doesn't run the app yet |
| `helios backups` | list what happened |
| `helios storage` | what each bucket holds, how it grew in 7 days and how much of it is dead data |
| `helios storage sweep` | measure storage and check removed apps for bucket expiry at 30 days |
| `helios storage keep <app>` | cancel the expiry of a removed app's bucket |
| `helios storage purge <app>` | apply the expiry checks to a removed app's bucket now |

What is stored is what is billed, so Helios watches it. Every night at 05:00
UTC, after the backups, a sweep records each bucket's size, snapshot count and
used bytes, keeping 35 days of samples. `helios storage` prints one row per
bucket this machine owns, and lists apart the buckets under its prefix that it
does not own; those are reported and never touched. A bucket half as large
again as a week before (and over 1 GB larger), one over 5 GB that is more than
20 times its newest snapshot, or one over 5 GB that is more than half dead
data raises a warning. A new repository's first week raises nothing. See
[storage watch](docs/features/storage-watch.md) for the thresholds, the expiry
rules and what the storage key must be allowed to do.

A completed release with a known start time can be rolled back through
exactly day 30. Its local checkpoint stays protected from routine retention
through day 31, giving an approved rollback time to finish. After day 31
the ordinary retention policy can keep or forget the checkpoint. Restoring
the checkpoint or removing the app can end protection earlier. See
[release safety](docs/features/release-safety.md#when-a-checkpoint-expires).

`helios drill` uses an internal network with no outbound access, starts all
long-running workloads before probing readiness, and never runs release or cron
jobs. Privileged workloads cannot be safely drilled, and workloads that require
external services may fail their drill readiness check. A drill also fails when
a restored volume holds files its workload's user can't write, such as a
database copied in by hand as root: that app would answer its health check and
then fail its first save.

Before it restores anything, a drill checks that the snapshot fits with 5 GB
or a tenth of the disk to spare, whichever is larger: the floors
`helios watch` warns at. It checks every disk it writes to: its working
directory, each scratch volume and the scratch database's volume. The
size is what the snapshot's backup read, or restic's own count when the
snapshot doesn't record it, plus a 4 KB block for each file, so a volume of many
small files can't fill a disk its bytes alone would fit. A drill whose restore
can't be counted or won't fit removes what it made and fails with the reason in
its record, and the next drill waits for its scheduled time. A PostgreSQL
database loaded from its dump takes more room than its snapshot, which the
reserve only partly covers. `helios rehearse`, `helios move test` and the copy
of each app's data in `helios backup helios` keep the same reserve.
`helios restore`, a move's restore and a release rollback refuse only a
snapshot that can't fit at all, say how much the disk keeps free, and go ahead
without a check when restic can't count the snapshot.

Before it copies any app data, `helios backup helios` adds up every data app's
pinned snapshot, as its backup recorded it, and the workload images. It checks
the total fits in `backups/machine` with that reserve, and refuses a pin whose
backup finished before the app's active revision. A backup of an app or the
machine that fails while it prepares or snapshots removes what it staged. One
that is stopped keeps it for its operation to resume: a resumed prepare stages
it again from nothing, and a resumed snapshot snapshots the copy it kept, or
fails and removes it if the stopped one had begun its upload. A failure after
the upload began first stops any restic helper still reading the copy, such as
one a killed daemon left running, and keeps the copy, saying so, while it
can't. The next backup of that app or the machine replaces anything left there
once it has stopped any such helper, and refuses the same way while it can't.
A stopped backup's run shows as running in `helios backups` until the
resumed attempt closes it with its own result. When its operation ends without
resuming instead, because the plan changed or can't be rebuilt in the
meantime, the run is closed as failed with that reason, as is one a killed
daemon left. A move's capture records the run it began beside its staging, in
`moves/<app>/capture.run.json`, so its steps, resumed or not, take up that run
and never one another backup or capture left open, and its run is closed the
same way when its operation ends without resuming.

`helios drill <app> --skip-next --reason <text>` skips the next scheduled
drill when you know it can't run, such as while a disk is being resized. Its
plan names the drill it skips and the one after it, and running it again skips
the following one too. A skip is not a failed drill: `helios backups` lists it
as skipped by operator with the reason, `helios status` shows it, and the
daemon sends it as a notice. That notice becomes a warning when no drill has
passed yet, or when the drill after the skip would find the last good drill
more than 14 days old. Backups are never skipped this way; turning them off is
a change to `helios.yaml`.

After restoring, a drill runs SQLite's integrity check on every SQLite database
in the restored volumes, up to 64. A database that is corrupt or won't open
fails the drill by its path in its volume, and the drill's record lists the
sound ones. A database whose indexes sort by a collation its own app defines
can't be checked without that app, so the record names it as not checked.

A workload that can't write its own volume is the same problem on the live app.
The daemon raises it as an alert, and `helios doctor` names the files and the
`chown` and restart that give them back. Helios never changes the ownership of
files inside a volume on its own.

For an ordinary app restore, `--snapshot` accepts a full ID or a unique
lowercase hexadecimal prefix. Helios resolves it against the app's snapshot
list before replacing staging, then uses the full ID throughout the restore.

Before restoring app data, import the original secrets used by the revision
that made the snapshot. Each new app backup keeps a private comparison of
that revision's application and service credentials inside the encrypted
snapshot. Restore checks the destination values before restoring volumes or a
database and checks again on resume. Someone with the encrypted snapshot's
metadata and backup password can test guesses about weak application secrets.
Each guess costs 600,000 PBKDF2-HMAC-SHA256 iterations. Both hosts need the
updated reader and writer for this verification. The destination can use a
different local secret version number. Helios can rebuild manifest literals, derived
values and the conventional database URL from matching inputs.

Keep the backup password used at capture with the recovery materials. A
portable app restore needs that password both to open the restic repository
and to verify the snapshot. During password rotation, keep the old password
valid in restic for as long as you need those snapshots, and take fresh app
backups with the new password.

Older snapshots of apps without secret dependencies remain usable. An older
key-dependent app snapshot can also be restored on its original host if the
journal identifies the full snapshot as a local capture,
the captured revision matches, and its original sealed key history remains.
Release rollback uses the same local evidence for its exact checkpoint. On
another host, whole-machine recovery uses the catalog and sealed history
from its machine backup.

> [!IMPORTANT]
> The pause journal survives daemon restarts: the daemon restores paused
> containers before accepting work, and a failed restart retains the journal and
> reports the error. Only that app is held up: its jobs and commands stay
> refused until Helios has started its containers or found them running. It tries
> that at the app's next backup or data release and whenever the daemon starts.
> Every other app runs as usual. A paused container that no longer exists is
> skipped, and removing an app removes its pause journal. Cron,
> `helios run --stdin`, `helios exec` and `helios psql` share the backup lock.
> Direct Docker or SQL writes and external database writers are outside this
> contract: do not run them during a backup.
> All app writers must be Helios-managed. Pick `backup.schedule` for an
> acceptable maintenance window, and note that an app must not use its own
> paused object store as its backup destination. Offsite storage remains the
> recovery target.

## Machine recovery and release rehearsal

A new machine backup contains a self-contained catalog, immutable workload
images and embedded app data from each app's last successful backup. An app
whose backups are off comes back with empty data. Keep the
source recovery identity, storage password and snapshot inventory separately.
`helios recover <source-host> --snapshot <id> --identity-file <protected-file>`
restores onto a clean target with its own identity and validates workloads
privately. `--rehearsal` proves the restore in scratch isolation. Live traffic
requires a separate `recover cutover`. See
[whole-machine recovery](docs/features/machine-recovery.md) for preparation,
reports, retries and abandonment.

`helios rehearse ./candidate --snapshot <id>` runs candidate release jobs and
checks on isolated restored data, retaining a proof of the exact source,
manifest, images and snapshot. A manifest can declare
`release.data_compatibility: backward-compatible` or `restore-required`.
Unknown and restore-required releases retain a quiesced checkpoint before
changing existing data, for as long as a rollback could restore it, and block
unsafe code-only rollback.
`rollback --restore-data <exact-checkpoint>` deliberately replaces live data
and discards writes since that checkpoint. See
[release safety](docs/features/release-safety.md) for the full contract.

## Secrets

The credentials Helios itself uses are integrations, kept sealed like any
secret: `helios integration set storage` (Backblaze B2 or any S3 store),
`helios integration set email` (SMTP, for alerts),
`helios integration set email2` (a second mail server, tried when the first
fails), `helios integration set pushover` or `helios integration set ntfy`
(alerts on a phone; the ntfy topic URL is kept secret, since anyone who knows
it can read the topic),
`helios integration set cloudflare` (checked against the API before it is
kept), `helios integration set loom` (a Loom Core's verify endpoint, for
routes behind a sign-in) and `helios integration set loom_webhook` (a Loom
task's webhook URL and signing secret, for
[a thread per critical incident](#a-loom-thread-for-each-critical-incident)).
At an interactive prompt, a blank answer keeps the current value. In piped
input, omit a field to keep it. An explicit empty value follows the field’s
default, optional or required rule. First-time storage setup can generate a password. Only an interactive terminal
displays it. In automation, supply a password from your recovery records or
back up the sealed integration and its age identity independently of restic. `helios integration list` shows nonsecret fields, which integrations
are set and when each was last used. Credential values stay hidden.

An email integration's `from` can include a display name, such as
`Helios <helios@example.com>`. Alerts keep that name in the message header
and use only the address for the SMTP envelope. Each mail server has its own
sender setting; changing `email` leaves `email2` unchanged.

<details>
<summary><b>Moving a secret between machines</b></summary>

<br>

`helios secret recipient` initializes the machine identity if needed and prints
only its public age recipient. Keep `/etc/bedrock/secrets.key` in your recovery
process; automation never prints its private recovery key.

`helios secret export core TOKEN runner --recipient age1...` emits only
ciphertext. Pipe that to `helios secret import runner TOKEN` on the receiving
machine through pinned SSH connections. Transfers expire after ten minutes, are
bound to the receiving app and name, and are idempotent. Integration credentials
use explicit `integration export` and `integration import` transfers.
`helios move secrets <app> --to <age1...>` does the same
for every secret an app holds at once, which is what a move needs.

</details>

## Validation and saved diagnostics

`helios check .` validates a manifest and its source paths offline, with
field locations in errors. `--json` returns one structured report.
`helios check . --host` adds deploy-plan preconditions for integrations,
secret names, and route and port ownership. Deployment verifies builds,
runtime readiness, DNS and certificates. Use `doctor` to inspect current host
capacity; aggregate workload capacity is not predicted by the source check. The generated
[editor schema](schema/README.md) keeps authoring aligned with the Go parser.

Checks can declare `context: application` or `context: edge`. Guarded routes
check application content directly and independently verify anonymous denial
at the edge. An explicit edge check can use `headers_from_secrets`, mapping
HTTP header names to app secret names, for an authenticated assertion.
Helios loads the credentials from the deployed revision for requests to the app’s
own HTTPS route on port 443. A redirect must stay on the original origin and
match a route owned by the same app. On a shared hostname, a more specific
route owned by another app is outside that scope. Logs and receipts record
only the secret names.

`helios alerts --limit N` always includes every open incident plus N resolved
incidents. Use `--limit 0` for open incidents only.
`helios history --app api --kind app.deploy --failed --since 24h` filters
operations before applying the limit. `helios history ID --output` retrieves
saved diagnostic tails, optionally with `--step NAME` or a one-based step
position. Saved tails contain up to 40 lines per execution, rather than a
complete log, and become available when an execution finishes.

App workloads and jobs log to systemd's journal, so their output outlives
their containers. `helios host setup`, and `helios host reconcile`, keep the
journal on disk for 14 days, at most 1G, with a rate limit loose enough for
a noisy app; `helios doctor` shows the cap. A container made before Helios
logged to the journal keeps its old log driver until it is replaced. The
database, object store, backups and edge keep Docker's own logs, five files
of 20m.

Every app takes two Docker networks, and Docker's own address pools hold 31.
Host setup keeps those pools, so a network keeps its subnet, and adds
10.200.0.0/16 as 256 more /24s for apps, drills, recoveries and rehearsals.
A machine set up before 0.7.24 gets them at its next `helios host reconcile`,
which restarts Docker once; live restore keeps containers running.

`helios logs <app> [workload] --revision <id>` shows a revision's output,
from Docker while its containers exist and from the journal once they are
removed, even after `helios gc` has forgotten the revision. `--follow` takes
one workload, and a removed container has nothing more to follow.
`helios logs <app> --job <id>` shows a job run's output, by the ID
`helios jobs` shows. When the journal has nothing for a run, say one older
than its 14 days, the 40 lines kept with the run are shown instead. A
container removed before Helios logged to the journal took its output with
it. Helios filters literal selected credential values from new job records
and operation output. A job adopted after a restart uses its revision's
pinned secrets and omits its saved output if they cannot be loaded. Docker
and the system journal receive the container's original output. Reading the journal takes root or the `systemd-journal` group. A machine
on an older Helios says to upgrade it before `--revision`, `--job`,
`alerts show` or `alerts review` work.

## Commands

| | |
|---|---|
| **Machine** | `target` · `artifacts` · `capabilities` · `host` · `daemon` · `doctor` · `upgrade` · `version` · `status` · `alerts` · `watch` · `peer` |
| **Apps** | `init` · `check` · `launch` · `deploy` · `preview` · `rollback` · `remove` · `move` · `ls` · `ps` · `logs` · `history` · `gc` |
| **Data** | `backup` · `backups` · `storage` · `restore` · `recover` · `rehearse` · `drill` · `psql` |
| **Access** | `secret` · `integration` · `git` · `exec` · `run` · `jobs` · `cron` |
| **Network** | `dns` · `edge` · `exposure` |

Run `helios <command> --help` for any of them.

Every operation on the machine, from a deploy or a backup to a host setup
or an upgrade, takes `--plan` to see it first and `--digest` to apply only
what was seen; the settings commands (`secret set`, `integration set`,
`git allow`, `watch add`) apply at once. Between reading a plan and applying
it the manifest or the machine can move, so the digest is how an agent, or a
person, applies the plan they actually approved:

```sh
helios deploy ./app --plan --json | jq -r .digest
helios deploy ./app --digest <hex>
```

A plan that has changed runs nothing and records nothing. `--digest` implies
`--yes`, because naming the plan is the approval.

Deploy approvals also bind the source bytes, file modes and safe relative links.
Helios captures that source privately before initialization or builds begin,
so edits to the original checkout cannot change an operation already in progress.
See [deployment sources](docs/features/deployment-sources.md) for recovery,
cleanup and disk-space behavior.

Traffic from a hostname shared by several apps is omitted from per-app summaries:
the edge counters identify the hostname, not which app handled each request.
Dedicated-host traffic, workload resource usage and volume usage remain measured.
During Docker or state outages, existing incidents remain open until a fresh
observation can confirm recovery.

## Build

```sh
make check   # lane fixture checks, gofmt, vet, Go tests
make build   # bin/helios for the build host
make linux   # bin/helios-linux-amd64 for the machines
```

One static binary, no runtime to install.

<details>
<summary><b>Cutting a release</b></summary>

<br>

Run tests and the lane proof, commit, then run
`HELIOS_RELEASE_SIGNING_KEY=<release key .pub> scripts/build-release.sh 0.7.16 /tmp/helios-release-0.7.16`
from a clean checkout. It builds static Linux and macOS binaries for amd64
and arm64 plus `SHA256SUMS`, stamped with the version and exact source
commit, and signs the sums into `SHA256SUMS.sig`. Publish those exact files
on the matching GitHub release.

**Signing.** Releases are signed with an Ed25519 SSH key used for nothing
else. Its private half stays in the key holder's SSH agent, so the build
script only ever sees the public half. The script signs with
`ssh-keygen -Y sign -n helios-release`, so the signature can't pass for one
the same key made for anything else, and checks the result against
`release/allowed_signers`. Without `HELIOS_RELEASE_SIGNING_KEY` it builds,
leaves the sums unsigned and prints the command the key holder runs. An
unsigned release is never published.

**Verifying.** Every build of Helios pins the release keys in
`internal/release/trust.go`. CLI upgrades and bootstrap downloads verify
the signature on `SHA256SUMS` with a pinned key in the `helios-release`
namespace before fetching the build. `helios upgrade` prints the signer's
fingerprint, and the upgrade plan and its receipt name it. To check a release
by hand:

```sh
ssh-keygen -Y verify -f release/allowed_signers -I helios-release \
  -n helios-release -s SHA256SUMS.sig < SHA256SUMS
```

For CLI upgrades and bootstrap downloads, a checksum supplied from reviewed
source must also match the signed entry for the selected platform. Releases
before 0.7.16 have no signed sums. Production installs require signed sums.
When using the standalone installer, leave both `HELIOS_SHA256` and
`BEDROCK_SHA256` unset. Either override selects its legacy checksum-only
path. Use CLI bootstrap when an additional checksum pin is required.

**Rotating.** Add the new key to `internal/release/trust.go` and
`release/allowed_signers` (a test keeps the two equal), and publish that
release signed by the old key. Machines that install it trust both keys, so
the release after it can be signed by the new key alone. The old key leaves
both lists the same way. If a release key may have leaked, pause upgrades.
Establish the replacement key over an independent trusted channel, update
the verifier on each host from that trusted source, then verify the new
release with the replacement key before installation.

Consumers pin the version and SHA-256 in reviewed source, verify before
execution, and never pipe a downloaded script into a shell. An artifact
replacement needs a new reviewed pin; do not overwrite published assets.

</details>

## Status and docs

0.7 is the first Go release. Helios is the Go rewrite of Ophelia; the Python
0.6 line is archived on the `ophelia-0.6` branch and the `ophelia-0.6-final`
tag, and stays there.

Helios stays on 0.7.x. There is no 0.8 or 0.9: a finished feature is a patch
release, cut when that feature is done rather than when a group of them is.

A machine already running helios upgrades itself. For a signed release (0.7.16 onward), the default download verifies the
checksums against a pinned Helios release key. For example:

```sh
helios upgrade --version 0.7.16
```

`helios --target <name> host bootstrap --profile <file>` provisions a machine
from a reviewed portable profile. `scripts/install-release.sh 0.7.16 <host>...`
remains available for initial binary installation.

| Document | What it covers |
|---|---|
| [docs/direction.html](docs/direction.html) | what Helios is for, where it stands, and what is next |
| [docs/ideas.html](docs/ideas.html) | the 37 ideas, and which are tabled |
| [docs/plan.html](docs/plan.html) | the 0.7 plan, delivered and closed |
| [docs/blueprint.html](docs/blueprint.html) | why the rewrite happened, written under an older name |
| [docs/features/targets-and-bootstrap.md](docs/features/targets-and-bootstrap.md) | named machines, portable profiles and integration transfer |
| [docs/features/compatibility.md](docs/features/compatibility.md) | API/state contracts and upgrade checkpoints |
| [docs/features/machine-recovery.md](docs/features/machine-recovery.md) | self-contained recovery and rehearsals |
| [docs/features/safe-moves.md](docs/features/safe-moves.md) | source fencing and deliberate target cutover |
| [docs/features/release-safety.md](docs/features/release-safety.md) | release rehearsal, data-aware rollback and when a checkpoint expires |
| [docs/features/storage-watch.md](docs/features/storage-watch.md) | the storage report, the growth alert, expiring buckets and the weekly full prune |
| [docs/features/deployment-sources.md](docs/features/deployment-sources.md) | approved source captures, safe retries and cleanup |
| [docs/features/peer-watch.md](docs/features/peer-watch.md) | machines that watch each other, and which one pages |
| [docs/operations/incident-review.md](docs/operations/incident-review.md) | the blank review `helios alerts review` fills in |
| [docs/technical/performance.md](docs/technical/performance.md) | benchmark workloads, repeated comparisons and optimization results |
| [docs/technical/minio-image-availability.md](docs/technical/minio-image-availability.md) | open object-service image distribution issue |
| [lane/README.md](lane/README.md) | the proving ground |

The disposable lane reports which operational workflows ran and which need
public DNS, external storage or other explicit prerequisites. Unit checks and
operational proofs are recorded separately.

Fresh pulls of the pinned MinIO object-service image currently return HTTP 401.
The [dependency issue](docs/technical/minio-image-availability.md) records the
evidence and required compatibility checks for a replacement.

## License

Apache 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
