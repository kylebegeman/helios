# Helios hardening review, 2026-12-01

Local review of branch `burn/hardening-20261201`, starting at `ddd30c0` on
`origin/next`. The other worktree owns the Linux proof VM. This review uses
the Mac, disposable files and fixture providers. Live infrastructure, release
artifacts and publication are outside its scope.

## Agent documentation

Read the command entrypoints, CLI routing, daemon registry, edge admin client,
manifest, restic helper, secret store, release trust code, Makefile and lane
check before comparing the operator documentation. The main CLI can fall back
from a missing socket to an in-process kernel. A temporary state directory
alone does not redirect the host profile, signing policy, edge or Docker.

The agent entrypoint and task index are in 1bedaeb and 9001763. The cold
read used a protected static route. It prompted effc9ba, which distinguishes
local manifest validation from testing the generated authorization policy.
4ad3e61 supplies the isolated Mac recipe. The operator corrections cover
preview removal, backup coverage, secret delivery to containers, peer bearer
credentials, signed downloads, firewall ranges and CI triggers (61cee91,
123cb33, d8dfbc3, 939d0d5). The build, version and bundled static manifest
check ran locally. Operator procedures requiring a host were read from source.

## Review map

Assume the operator controls each host and trusts its kernel and Docker
administrators. A repository author can change application input. A webhook
sender, a socket group member, an observer peer and a provider have distinct
authorities. The review prioritizes host operation authority, secret material,
traffic isolation and recoverability as described in SECURITY.md.

| Caller and boundary | Assets and authority | Owning code and control under review |
| --- | --- | --- |
| Operator CLI, target files and SSH | Host selection, argument boundaries, plan approval | internal/cli, internal/remote, internal/bootstrap. Check target validation, host-key pinning and shell quoting. |
| Local socket group to daemon | Root daemon registry, journal and output | internal/api and internal/daemon. Check socket ownership, operation dispatch, caller scope and body bounds. |
| Git host or push key to deploy | App selection, branch, source bytes and commit signer | internal/gitdeploy, internal/app/deploy_source.go. Check raw HMAC, configured mirror, branch, replay, frozen plans and signer policy. |
| App repository to manifest loader and Docker | Host files, build context, ingress, job inputs | internal/manifest, internal/app, internal/docker. Check rooted paths, schema, parser limits, routes, argv and workload privileges. |
| Peer observer to mesh listener | Summary and observation attribution | internal/peer. Check source address, bearer key, allowed methods and subjects, redirects, time and body limits. |
| Operator stdin and sealed integration settings | Age identity, provider credentials and recovery materials | internal/secrets, internal/integration and internal/cli. Check key modes and each output channel, including interactive setup. |
| Restic helper and restored input | Repository credentials, application keys, data volumes | internal/restic, internal/app/restore.go and machine recovery. Check scoped mounts, helper cleanup and identity checks before cutover. |
| Release server and local upgrade candidate | Executable installed as root | internal/release and internal/host/upgrade.go. Check signature, digest, compatibility and downgrade policy. |
| Incoming web request and edge admin client | Protected routes and active Caddy config | internal/edge, internal/app/originpull.go. Check guard result, admin transport, SNI and per-host CA selection. |
| Provider answers to DNS, firewall and object store | DNS records, permitted source ranges, backing store accounts | internal/cloudflare, internal/dns, internal/host/webguard.go, internal/objectstore. Check ownership, response scope, list bounds and outbound credentials. |
| Incidents to mail, phones and Loom | Notification data and destination credentials | internal/watch, internal/incident, internal/mail. Check content selection, signing, redirects and handling of provider errors. |
| Operator or scheduler to run, exec, jobs and cron | Container identity, secret scope, argv and recorded output | internal/cli/exec.go, internal/app/jobs.go, internal/daemon/schedule.go. Check approvals, labels, command vectors and recovery. |
| Contributor and CI dependencies | Build inputs, runner permissions and release trust | .github/workflows/ci.yml, go.mod, internal/release/trust.go. Check Action references, workflow expressions and Go advisory reachability. |

## Local checks

The first make check stopped in two Python fixture deadline tests before Go
verification. A focused rerun also caught the fake transport being interrupted
during a non-atomic rewrite of its own JSON state. Both are fixture checks.
