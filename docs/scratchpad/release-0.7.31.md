# Helios 0.7.31

This patch fixes several ways in which removing an app could harm the others
on the machine. It also moves to Go 1.27.5, which fixes three security
advisories. Let app removals finish before you switch binaries. Webhooks keep
their enrollment and apps need no redeployment.

## What changes for operators

- **Interrupted removals.** A removal that was interrupted could end with
  "the plan changed" and leave containers or DNS records behind. It now
  finishes, also when the last deploy had failed. If the edge is down during a
  removal, the app's routes no longer come back with it. If Cloudflare refuses
  a record of the live revision, the removal stops. Set a working token or
  remove the integration, as the error says, and run it again. Without the
  integration the records stay, and no app with `dns:` can be deployed.
- **DNS records.** Taking `dns:` off a route no longer deletes the record. It
  is yours to look after from then on, also when the route or the app goes. A
  record also stays while a name that is routed here is a CNAME to it in the
  same zone. A removal now also takes records that only an older or failed
  deploy asked for. Plans name the hosts whose records can go, and the output
  says why an address record or CNAME stayed.
  [DNS records](../../README.md#deploying-without-a-pipeline)
- **Volumes and images.** Volume `api-data` of an app `shop` and volume `data`
  of an app `shop-api` are the same Docker volume. A deploy or staged move
  that brings an app a new volume is now refused if another app names that
  volume. Rename the volume or the app. A new name starts empty. Volumes the
  app already has never hold up its deploys. The plan says if one is shared.
  After a removal, all volumes of the app count as new.
  - If a damaged old revision of another app can't be read, a new volume is
    refused too. The message names the revision and the way on, which takes
    that other app down until you deploy it again.
  - `helios remove <app> --data` is refused for an app that shares a volume.
    Run it without `--data` first, then again with `--data`. The shared volume
    stays with the other app.
  - When you clear what a removed app left, a volume that may belong to an app
    with a longer name stays, and the plan names it.
  - An image that another app's revision uses stays.
- **Backups and secrets.** The plan of `helios remove <app> --data` now gives
  the date of the last backup on record here, or says there is none. It
  doesn't look into the bucket, so run `helios drill <app>` first, while the
  app is still deployed. `--data` also removes the app's sealed secrets, and
  the plan says when its backups can't be restored without them.
  - To restore an app that is still deployed, follow the order in
    `helios restore --help`. It carries the secrets over the removal. This
    doesn't work for a snapshot from before 0.7.30 of an app with secrets.
  - Don't count on the machine backup for a removed app's secrets. It keeps
    them only as long as its own snapshots last: 7 daily, 4 weekly and
    6 monthly. It can be recovered only onto a machine without apps.
    [Backups that restore](../../README.md#backups-that-restore)
- **What others lose.** Removing the app that answers the `auth: loom` sign-in
  is refused while another app here has a guarded route. The refusal names the
  ways on. The plan also warns when Helios itself needs the app, for example
  for backup storage or alerts, and when a shared host stops asking for
  Cloudflare's certificate. These warnings don't stop the removal, so read
  them before you approve.
- **Backup pauses.** A container that was gone or wouldn't start after a
  backup kept the whole daemon from starting. A missing container is now
  skipped. One that won't start holds up only its own app, whose jobs and
  commands are refused. Fix the cause. Helios tries again at the app's next
  backup or data release and whenever the daemon starts.
- **Webhooks on a shared host.** When several apps share a host, a push could
  be answered with 401 or 404. It now goes to the app whose secret signed it.
  [Git webhook deliveries](../features/deployment-sources.md#git-webhook-deliveries)

## Upgrade

1. **Let app removals finish.** Run `helios history --kind app.remove` and
   wait until none is `applying`. The new version can't resume a removal that
   the switch cuts off. It ends as failed, and the app's containers can go on
   running without routes. `helios upgrade` waits for a running operation. A
   binary switched by hand or by the install script doesn't.
   [Compatibility and upgrades](../features/compatibility.md)
2. Check for other active operations, check app and backup health, and confirm
   the last successful machine backup on each host.
3. On each host run `helios upgrade --version 0.7.31 --plan`, inspect the
   candidate and signer, then apply
   `helios upgrade --version 0.7.31 --digest <inspected-plan-digest>`.
4. Check `helios version`, the upgrade receipt, the daemon, apps and edge.
   Look for `stays paused for a backup` in the daemon's log.
5. Run `helios history --kind app.remove --failed`. If an app in that list
   should still go, run its removal again with the same flags. Review the new
   plan first. A digest from a removal plan made on 0.7.30 is refused.
6. If GitHub shows deliveries refused with 401 or 404 for a shared host,
   redeliver the latest one there or push a new commit.

**Downgrading.** 0.7.30 does not start while a container that a backup paused
is gone or won't start. Before you go back, let app removals finish and make
sure that no `*.quiesce.json` file is left in `locks` in the state directory.
[Compatibility and upgrades](../features/compatibility.md) says how to end
such a pause. Then inspect and apply the plan for 0.7.30 as in step 3. The
state schema is unchanged. On 0.7.30 the next deploy of an app can again
delete the record of a host whose route lost its `dns:`. The volume, image and
sign-in checks are gone, so a removal can again take what another app needs.
The three Go advisories are back.

## Verification

Go 1.27.5 fixes GO-2026-7051 (IDNA processing in `net/http`), GO-2026-7052
(many trailers through the `net/http/httputil` reverse proxy) and GO-2026-7038
(errors while decoding with `encoding/json`).

On source commit `d0dbcf4`, the four Go advisory jobs reported zero reachable
vulnerabilities on Linux and macOS, amd64 and arm64. Format, vet, tests, builds
and the disposable Linux daemon recovery proof passed. `make check` also passed
on a Mac. The separate lane VM proofs were skipped for this release.
[Source CI](https://github.com/kylebegeman/helios/actions/runs/51690831363)

The checks of the release commit, the build, its signature and the rollout are
recorded here after publication.
