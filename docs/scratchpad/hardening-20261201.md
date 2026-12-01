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

