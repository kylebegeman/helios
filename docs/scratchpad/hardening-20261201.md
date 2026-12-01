# Helios hardening review, 2026-12-01

Local review of branch `burn/hardening-20261201`, starting at `ddd30c0` on
`origin/next`. The other worktree owns the Linux proof VM. This review uses
the Mac, disposable files and fixture providers. Live infrastructure, release
artifacts and publication are outside its scope.

At the first handoff, the isolated Mac check passed 108
Python fixtures and all 28 Go packages with tests, plus vet, formatting and
shell checks. Darwin/arm64 and Linux/amd64 builds passed. The [decisions and rollout order](#decisions-and-rollout-order) settle the
policy questions raised at that handoff. The official advisory results and
host evidence remain release prerequisites.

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

## Verified changes through socket authorization

The isolated full check passed through 8b8fd5f (Go packages, vet, formatting,
ShellCheck and Python fixtures). The earlier deadline and local socket fixture
failures were corrected in aae6483 and aebadd5. Security test evidence follows.

| Control and priority | Fixture evidence | Commit |
| --- | --- | --- |
| Medium, confirmed. Manifest byte and nesting limits on both load and offline check | TestManifestResourceLimitsAtEachEntryPoint | 79cbf3b |
| Medium, confirmed. CI third-party references are immutable, checkout credentials discarded, workflow permissions read-only | ActionPolicy.test_external_actions_use_full_commits and ci.yml | eab3c2d |
| High, confirmed. First-use identity and storage recovery output require interactive handling | internal/cli/integration_test.go | 6526c39 |
| High, confirmed. Enrolled and stored origin-pull CAs must name the route host | TestStoredOriginPullTrustOnlyUsesTheHostsOwnCA | 3f9105f |
| High, confirmed. Provider records must match the requested DNS name before reconciliation | TestScopedListingChecksEveryReturnedRecordName | f645a78 |
| High, confirmed. Authenticate the B2 session endpoint before accepting its token | TestB2ValidatesTheStorageEndpointBeforeAcceptingTheSession | 6196fed |
| High, confirmed. Keep outbound provider and notification calls at configured endpoints | TestPhoneNotificationsRequireTheConfiguredEndpoint and shared redirect policy | bcc5820 |
| High, confirmed. Check age identity permissions on the same open descriptor used to read | TestAllStoreIdentityReadsRequirePrivatePermissions | b5ff69c |
| High, confirmed. Check signed webhook body, registered repo and branch, fetched tip and duplicate successful tip | TestAWebhookFetchesTheBranchAndDeploysIt, webhook_lifetime_test.go | 8b8fd5f |
| High, confirmed. Authorize HTTP reads, plans and runs against the local Unix peer UID | TestSocketHandlerRequiresAnIdentifiedCaller, TestSocketRolesAndGitRequestScope, TestSocketIdentifiesLocalOperator | d55a289 |

The socket permits root and the daemon owner to operate. The Git service account
can read the version and submit a deploy from its app export with the input
fields its hook produces. Other UIDs receive no API grant. The service account
remains trusted to implement its per-key SSH restrictions and attest which
commit it exported. A Mac peer-credential fixture passed; Linux runtime
ownership and service configuration require the owner's host-side check.

The lane contains govulncheck but no official vulnerability database snapshot.
The scan stopped at database initialization. Reachability and dependency upgrade
decisions remain open until the database is staged.

## Further confirmations

| Priority and result | Evidence | Fix |
| --- | --- | --- |
| High, confirmed. A checksum pin used to permit an unsigned build or a checksum absent from the signed sums. CLI and bootstrap downloads now require the pinned release key and any additional operator checksum to agree. | TestPinRequiresSignedSumsBeforeFetchingTheBuild, TestPinMustMatchTheSignedAsset | cc73846 |
| High, confirmed. The selected manifest and Git commit could change while a plan digest stayed equal. The digest now includes the selection, parsed manifest, commit and signer. Git deploys supply full object IDs. | TestDeployApprovalBindsManifestSelectionAndCommit; the two assertions failed separately before the fix | b665589 |
| High, confirmed. CLI webhook enrollment would hand its new signing secret to redirected output. It now requires an interactive handoff before enrollment. | TestWebhookEnrollmentRequiresAnInteractiveSecretHandoff | 154a377 |
| High, confirmed. A credentialed edge check could select an unrelated initial origin. Check the app route, HTTPS port and longest active route on requests and redirects. | TestCheckContextsAndCredentialNamesAreValidated, TestCredentialedCheckNeverForwardsSecretsToAnotherOrigin | 1d20730 |
| High, confirmed. Restic error output could carry a repository credential into a backup failure record. Filter helper diagnostics before exposing them to logging and errors. | TestRepositoryCredentialsStayOutOfHelperDiagnostics | 3ae1799 |
| Medium, confirmed. A socket without an assigned service group received group access. Assign and check group ownership before enabling its group mode. An unconfigured or non-root daemon uses an owner-only socket. | TestListenReplacesAStaleSocket (0660 before, 0600 after on this Mac), TestSocketGroupPreservesSharedParentPermissions | bfede2f |
| Medium, confirmed. A release metadata or asset redirect could leave the distribution origins. All hops must stay with the original origin or GitHub's designated release asset hosts. | TestReleaseDownloadStaysAtItsExpectedOrigin | ca99efd |

The standalone installer still accepts an explicit checksum without a signature.
Its source is read-only for this review. Require the same signature-plus-pin
policy in that script when the maintainer can change and test it. The host
upgrade checks candidate capabilities and schema compatibility and rehashes
the candidate on switch. A compatible older version can be explicitly approved.

## Additional control evidence

- Operator and remote commands use argument vectors until the SSH protocol
  requires a command string. The target builder quotes each remote argument,
  enforces batch mode and host-key checking. Local evidence includes
  TestShellArgumentsRemainData and TestKnownHostsPathIsOneLiteralSSHConfigurationValue.
  Webhook Git fetches share a private known-hosts file in the configured sources directory and enroll a host key on first use.
- Source captures check regular files and links within an opened root. Docker
  checks the chosen Dockerfile in its build context. See
  TestDeploySourceCaptureRefusesEscapingLinksAndItsOwnStateTree,
  TestBuildRefusesExternalDockerfileSymlink and
  TestDeployRefusesSourceChangesBetweenPlanningAndCapture.
- A saved operation digest binds the displayed plan to application. An explicit
  operator or configured automatic deployment can approve the current plan.
  TestInteractiveApprovalPinsTheDisplayedPlan covers the interactive path.
- Peer handlers are limited to summary and observations, authenticate the key,
  pin observer attribution, validate subjects and bound request bytes. Mesh
  connections validate resolved addresses. See TestPeerListenerServesNoDaemonAPI,
  TestViewIsAttributedToTheKeyOwner and TestAMeshNameResolvingOffTheMeshNeverGetsTheKey.
- Caddy admin traffic uses a local Unix socket. The protected response requires
  a successful status and the expected authorization header. Configuration
  selects a separate client CA for each SNI host. See
  TestATwoHundredAloneDoesNotOpenAGuardedRoute and TestEachOriginPullHostGetsItsOwnTLSPolicy.
  The generated Docker firewall transactions and rule-order inspection have
  IPv4/IPv6 fixture coverage in internal/host/webguard_ipv6_test.go.
- DNS selects the most specific zone, verifies the returned record name and
  rechecks ownership before deletion. TestADropStopsWhenTheRecordMovedSinceThePlan
  covers drift. TLS and real provider authorization remain host-side checks.
- Restic credentials use a 0700 directory, 0600 file, read-only mount and
  in-container shell import. Docker receives only the repository and cache
  locations as configured environment. TestTheRepositoryPasswordNeverReachesTheContainersEnvironment
  and TestResticRemovesItsHelperAfterAStartFailure cover this boundary.
- Machine recovery verifies the source identity, imports sealed secret versions,
  preserves the target identity and checks revision provenance.
  TestRecoverySourceIdentityIsSealedBoundAndReused,
  TestRecoveryResealsEveryVersionAndInstallsIdempotently and
  TestRecoveryProvenanceRejectsOldCodeEvenWhenLayoutIsIdentical exercise these checks.
- Jobs bind command arguments, revision and extra secret names. Cleanup verifies
  container ownership and cron adopts existing runs. See
  TestRunApprovalBindsArgumentsRevisionAndExtraSecretNames,
  TestJobCleanupDoesNotRemoveAForeignContainerRejectedAtStart and
  TestCronDoesNotOverlapAnAdoptedRunAfterDaemonRestart.
- Loom delivery signs the body and redacts incident evidence. See
  TestTheSignatureIsWhatLoomChecks and
  TestTheBodysKeyAndMessageAreRedactedAndCutAsTheEvidenceIs.
  The workflow has five SHA-pinned Action references, read-only contents
  permission and no contributor-controlled expressions in shell commands.

## Provider, runtime and recovery findings

Each row names a local fixture that exposed the missing control and the commit
on this review branch. Provider replies, addresses and credentials were fixtures.

| Priority and result | Evidence | Fix |
| --- | --- | --- |
| High, confirmed. Restart configurations containing edge credentials now have mode 0600. The admin socket and boot directories use mode 0700. | TestRestartConfigIsPrivateInAnExistingBootDirectory | 39a0752 |
| High, confirmed. Cloudflare diagnostic output retains status and numeric provider codes. Response sizes are checked before decoding. | TestCloudflareResponseErrorsKeepOnlyStatusAndCode, TestCloudflareRefusesAnOversizedAnswerWithACompleteJSONPrefix | 402b49d |
| Medium, confirmed. Cloudflare pagination checks bounds, page numbers and cumulative result size before returning a listing. | TestCloudflareListsValidatePageBounds | 685f2ef |
| High, confirmed. SMTP diagnostics omit peer reply and authentication challenge text. | TestMailErrorsOmitServerTextAndPreserveSMTPRefusalCodes, TestLoginErrorsOmitTheChallenge | a1ed73a |
| High, confirmed. B2 and S3 diagnostics omit free-form provider response text and retain recognized error classifications. | TestStorageResponseErrorsKeepOnlyKnownClassifications | 2742ccd |
| High, confirmed. B2 renewal, bucket and file listings bind results to the authorized account and selected bucket before consuming a page. | TestB2RenewalKeepsTheOriginalAccount, TestB2ChecksTheWholePageScopeBeforeUsingFileVersions | 5e4d14c |
| Medium, confirmed. B2 listing requires progress and bounds consecutive empty pages. | TestB2RejectsNonadvancingOrIncompleteMarkersBeforeUsingThePage, TestB2BoundsEmptyPagesWithAdvancingMarkers | b6394d4 |
| High, confirmed. Recovery cleans up the stopped restic helper's own private credential mount after removal. | TestRecoveryRemovesOnlyTheStoppedHelpersCredentialFile | 7d592f9 |
| High, confirmed. Local exec, psql and current workload logs verify container identity under the application lock and use the verified Docker ID. | TestOperatorExecRequiresVerifiedContainerIdentity | bdb375a |
| High, confirmed. Deploy approvals and resumed data steps bind restore destinations, size, digest and the captured files. | TestDeployRestoreApprovalBindsContentAndDestination, TestDeployRestoreKernelRecoveryChecksOwnershipAndRecordedPins | c01350b |
| High, confirmed. Ordinary app restore verifies the source revision's effective secrets before a volume write and uses the verified values for PostgreSQL. | TestRestoreChecksOriginalPinnedValuesAcrossMachinesAndOnReplay, TestRestoreFetchChecksPrivateSnapshotMetadataBeforeVolumeCreation | 692c3f8 |
| High, confirmed. A move pins verified secret values for rehearsal, staged candidate and cutover. | internal/app/move_secret_provenance_test.go | f3e3b6b |
| High, confirmed. Public watch registration, saved diagnostics and notification rendering keep private URL components out of results. Legacy entries have removable redacted handles. | TestWatchRejectsPrivateURLComponentsAndLetsAnOperatorRemoveOldRegistrations, TestWatchProbeAndStoredRecoveryExposeOnlyPublicDiagnostics | b9a0fe9 |

Provider packages and six callers passed focused Mac checks. New provider
tests passed with the race detector on the delegated branch. ae5e0b0 moved the
existing remote SMTP policy fixture onto loopback so the complete package can
run locally. The exec and restore-capture regression group also passed on its
integration source. Advisory scan attempts for Linux/amd64 and Darwin/arm64
stopped before analysis because the lane has no Go vulnerability database.

## Additional findings and cross-branch verification

| Priority and result | Evidence | Fix |
| --- | --- | --- |
| Medium, confirmed. A Git transport error could put provider text into the webhook result, notification and log. | TestWebhookFetchReportsOnlyLocalDiagnostics | 348bb3c |
| High, confirmed. Selected workload, extra job and database credentials could enter streamed operation output, saved job tails and adopted runs. | TestSelectedJobSecretsStayOutOfRunAndOperationOutput, TestCredentialFilterAcrossDockerFrames, TestRecoveredJobTailUsesThePinnedBundleIncludingOneOffSecrets | a60feda |
| High, confirmed. Person-facing alerts, Loom evidence and delivery retries needed to filter retained secret versions and suppress unverifiable detail. | TestDeliveryRedactsStoredAppDiagnosticsBeforePersonLegsReceiveThem, TestShortAppCredentialsNeverReachNotificationTextOrLoomEvidence | f2105bd |
| High, confirmed. Public checks could connect to local addresses selected by DNS or redirects. Check the resolved destination for each connection. An operator can explicitly register one numeric watch socket. | TestManifestPublicCheckRequiresAPublicDestination, TestRegisteredNumericWatchIsLimitedToItsSelectedLocalEndpoint, TestPublicProbeChecksTheResolvedAddressOfEachConnection | 8c4a6e2 |
| High, confirmed. Firewall inspection counted hooks without checking whether each preceded other DOCKER-USER rules. | TestWebGuardHooksPrecedeDockerUserRules failed for both IPv4 and IPv6 rule listings, then passed for both | 119a9ec |
| High, confirmed. More than one account could supply the same zone name. Reconciliation now requires one ID for the most specific matching zone. | TestZoneSelectionRequiresOneIDForTheMostSpecificName | c75168a |
| High, confirmed. Record metadata that named a different zone could reach reconciliation. | TestRecordListChecksOptionalZoneIdentity | 0f83cf3 |
| High, confirmed. Null, partial or inconsistent DNS lists could be interpreted as a complete inventory. | TestCloudflareListsRequireCompleteResults | 2b083bd |
| Medium, confirmed. Concurrent copies of the same authenticated body could retry a failed job, and coalescing could lose a separate push back to a previous tip. | TestWebhookCoalescesActiveDeliveriesAndKeepsNewPushes failed in both cases, passed twice with the race detector | 6c066a8 |
| High, confirmed. The restic entrypoint did not recheck the mounted credential file's permissions before reading it. | TestBackupHelperGetsCredentialsOnlyFromItsReadOnlyMount failed with the group-readable fixture and passed with the permission check from the parallel review | 04ea28a |
| High, confirmed. Snapshot writers on the two development branches initially produced incompatible key checks. The writer and reader now share a versioned, stretched proof and a fixed interoperability vector. | TestPortableRestoreProofV1 | 114ff47 |
| High, confirmed. New release checkpoints also need the previous revision's key proof for ordinary restore. | TestNewReleaseCheckpointCarriesItsPreviousRevisionsSecretProof | 1f671bd |
| High, confirmed. A legacy same-host restore requires the full locally written snapshot ID, original revision, manifest and authenticated sealed history. A change to the staged manifest is also checked when it declares no secret. | TestAppRestoreLegacyNeedsLocalCaptureAndOriginalSealedVersion, TestRestoreRechecksSnapshotManifestWhenSecretDeclarationsChange | 9d27e83 |

The parallel backup review independently exercised credential file permissions
and identified an unrelated 50 ms restic fixture deadline that could expire
before the fake created its helper. The reused fixture checks per-operation
deadlines separately from removal of a running helper (8e60e7b). Real restic
and Docker remain host-side checks.

## Documentation coverage

The cold read and corrected task index distinguish offline validation from
the edge actually serving a protected route. A pass over 17 maintained Markdown
pages checked 304 command examples or fragments, 93 CLI paths and 190 long
option occurrences against the command inventory. The 69 extracted repository
paths and all 12 referenced Make target names resolved. A separate scan of the
maintained guides matched the ten named HELIOS, BEDROCK and lane settings in
source or the Docker test opt-in. This lexical check does not validate operator
credentials, live network configuration or every historical example.

The static, web/PostgreSQL, worker and cron scaffolds and the local bootstrap
profile write/check ran in the lane. The quick start now creates a static site
that passes the offline checker (b024dc9). The bootstrap profile example uses
a signed release (21fb89c, 5ebdc0f), the peer guide describes observation
submission (3eb7a95), and the README describes the route and redirect rules on
a credentialed edge check (43f26f7). Historical release notes describe older
versions. SSH, Linux host, provider and publishing examples were checked from
source only.

## Proposals at the first handoff

| Priority and label | Disposition and evidence |
| --- | --- |
| High, confirmed design exposure. Workload secrets can be persisted in Docker configuration or raw journald output. | Docker container creation supplies selected values in Config.Env, logging uses journald, and the CLI can read those logs directly. TestTheDefaultDatabaseURLNamesTheAppsOwnUser inspects the generated Docker environment; the job-output fixtures cover later Helios-owned records. Helios now filters its own job records and alerts. Introduce read-only secret files for applications and service images that support them, filter before durable host logging, migrate the two hosts and retire old copies under their retention policies. Inspect historical access and rotate affected credentials if warranted. |
| High, plausible. A peer credential is reusable at other registered receivers. | The observer presents its bearer token over mesh HTTP and recipients store its fingerprint. The application depends on the mesh for transport encryption and peer endpoint identity. Provision receiver-specific credentials or authenticated mutual TLS with an overlap period. Cross-host credential rotation, ACLs and receiver impersonation were not exercised here. |
| Medium, plausible. Webhook replay protection after a restart is limited to the last successful commit. | The SQLite git_hooks row retains one result. The receiver checks the signed body, branch tip, enrollment and active deliveries. Persist a receipt keyed by enrollment and the digest of the signed body, link it to the accepted operation and resume by operation ID. A failed or uncertain receipt needs an explicit retry policy. Delivery GUIDs are unsigned. A schema/retry decision is needed before implementing durable delivery receipts. |
| High, plausible. The standalone installer accepts a checksum-only override. | Source inspection of scripts/install-release.sh shows that a supplied pin bypasses the signed-sums path. Require both checks in the installer when release-script changes are authorized. The CLI and bootstrap have a passing signature-plus-pin fixture. |
| High, plausible policy boundary. Automatic deploys carry the workload privileges granted by a repository's manifest. | Git push and webhook deployment pass the approved source through the ordinary deployment and isolation code. An explicit privileged workload is supported by the parser and Docker spec. Decide which enrolled repositories are trusted to request host-level workloads. A host-owned per-app grant or separate approval for privilege increases would preserve automatic deployment of ordinary revisions. Review existing privileged workloads before changing that policy. |

- Stage a current, dated official Go vulnerability database at
  `space/data/vulndb` under the lane. The scanner is available offline; it
  needs the database to compute Darwin/arm64 and Linux/amd64 reachability.
  No dependency updates were selected without advisory evidence.
- Review the credential delivery and webhook receipt proposals above. New
  portable app snapshots need the backup password used at capture. Preserve it
  through rotation and review the cross-branch compatibility fixture before
  shipping. Existing key-dependent snapshots require independently verifiable
  history.
- Validate Unix socket group and Git service access, Docker/journald behavior,
  kernel firewall ordering and IPv6 availability, active Caddy guarded routes,
  per-host origin-pull enrollment, private mesh ACLs and provider scopes on
  the intended hosts. Release and rollout of the next 0.7.x patch are the
  maintainer's steps.

### Repeating the offline advisory checks

Both commands below exited at database initialization. The scanner binary was
built with Go 1.27.1 and reports `golang.org/x/vuln (devel)`. Its SHA-256 is
`1b7df739324342bbc06f695a3c570e666cfdd52ea1016469e65df72bb112cc15`.
The target build selected Go 1.27.3. Stage the official v1 database with
`index/db.json`, `index/modules.json` and the corresponding uncompressed
`ID/GO-*.json` files directly beneath the directory passed to the scanner.
Record the snapshot date alongside the result.

```sh
lane/check-macos.sh env GOOS=linux GOARCH=amd64 CGO_ENABLED=0 "$LOOM_LANE_TMP/review/bin/govulncheck" -db "file://${LOOM_LANE_TMP%/tmp}/data/vulndb" ./...
lane/check-macos.sh env GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 "$LOOM_LANE_TMP/review/bin/govulncheck" -db "file://${LOOM_LANE_TMP%/tmp}/data/vulndb" ./...
```

## Final integration

| Priority and result | Evidence | Fix |
| --- | --- | --- |
| Medium, confirmed. Git webhook fetches needed to preserve the known-hosts path through both the Git shell and SSH option parsing. | TestWebhookUsesOneKnownHostsPathForGitSSH used argument recorders for spaces, quotes, backslashes and control characters. | f992e86 |
| High, confirmed. The machine catalog and restored sealed history must agree on the keys used to capture app data before recovery declares it ready. | TestAppRestoreLegacyMachineBackupChecksTheArchivedSecretCopy, TestRecoveryChecksAppCaptureAgainstResealedSourceKeys | dac3edc |
| High, confirmed. A conflict in a later app's secret history could leave earlier apps partially installed. Preflight all histories before installation. | TestRecoveryChecksEveryTargetHistoryBeforeInstallingAnyApp failed twice in four runs, then passed all four; the idempotent install also passed | a3caed2 |

The wire-format disagreement arose between two unreleased implementations
during this review. It is distinct from the missing restore-key check in
the starting branch. The final format appears in private snapshot metadata
and protected machine catalogs. Ordinary reports expose snapshot identifiers
and status. With the capture password and metadata, a repository reader can
check guesses about a weak selected value if the others are known. The portable
format charges each guess 600,000 PBKDF2-HMAC-SHA256 iterations. The adopted policy for this trade-off and compatible readers appears under
[decisions and rollout order](#decisions-and-rollout-order).
After a change to deploy plan inputs, review the newly displayed digest before
resuming a previously approved deployment.

### Coordination with the backup review

The parallel branch `burn/tests-20261201` owns the raw storage cleanup and
retention fixes. The following separate changes belong in release review.
The associated test and fix commits were inspected locally; the parallel
branch owns their execution evidence.

| Priority and result | Evidence on the parallel branch | Fix there |
| --- | --- | --- |
| High, confirmed. Restic retention must establish local writer ownership before expiring snapshots in a shared repository. | TestBackupRetentionRequiresLocalCaptureOwnership | ec396ab |
| High, confirmed. Guarded bucket deletion must hold mutable entries and preserve provider versions added after inspection. | TestS3GuardedDeletionKeepsObjectsWithoutImmutableVersions, TestB2GuardedDeletionPreservesVersionsAbsentFromInspection | d876ebe, 94caf98 |
| High, confirmed. Unattributed packs, repository metadata or unfinished uploads cannot authorize an intact bucket purge. | TestBucketCleanupRequiresEvidenceForPacksAndRepositoryMetadata, TestStorageCleanupRequiresACompleteInventoryWithoutUnfinishedUploads | 3b9ba1f, 9138da5, d6bd4ec |

Keep the holds in effect until the provider and local writer evidence suffices.
The provider's final emptiness check and bucket delete are separate requests;
the two production providers' semantics and retained-storage cost are owner
decisions. The VM proof harness also constructs its own SSH options. Review its
known-hosts paths with the owner if a guest lane path contains special characters.

### Verification at handoff

- `lane/check-macos.sh make check` exited 0. Its run used the final production
  sources at a3caed2 and the startup fixture correction in 0fbd95d. All 108
  Python fixtures passed, as did formatting, vet and the 28 Go packages with
  tests. ShellCheck was installed. The capture is in
  `$LOOM_LANE_TMP/helios-final-check.paV2CE`.
- The preceding integration run caught the machine recovery comparison test
  while its implementation was in progress and a startup fixture that stopped
  waiting for cleanup before the server's own shutdown budget elapsed. The test
  now joins the server before releasing its store and notification socket. It
  passed twice independently and in the full check. Retention timeout, retry
  and cleanup fixtures also passed three times after c4fc0c4.
- `make build`, the built binary's version command and the bundled offline site
  check passed through the same wrapper. The site returned `valid: true`. The
  final Linux/amd64 CGO-disabled cross-build passed. Package tests used the
  Docker and provider fakes. The review did not run the optional real Docker
  test, a Linux guest, netfilter, real provider calls, SSH connections or a release.
- Public-provider and release trust configuration, DNS, mesh, real container
  isolation and actual edge enforcement require host-side confirmation.
  The explicit checksum path in the standalone installer remains a proposal.
  No Go module upgrade was applied. Advisory reachability is open pending the
  database described above.
- The review branch and the five delegated documentation, provider, runtime,
  notification and restore worktrees retain their commits for local review.
  The recovery follow-up intentionally keeps inventory verification for full
  snapshot IDs. Review both branches together before selecting release commits.

## Decisions and rollout order

These decisions supersede the open policy questions in the first handoff.
The two production machines and their provider accounts were outside the review.

| Decision | Consequence for the two hosts |
| --- | --- |
| Require a release signature from the pinned key. Use the CLI or bootstrap for an additional digest pin. | Both overrides on the standalone installer must be unset. Its checksum-only path still exists. Requiring both checks in that script remains a release-maintenance change. See e1936de and 4a002f0. |
| Hold a release on a reachable Go advisory or a scanner error on any published platform. | CI uses govulncheck v1.10.0 for Linux and macOS on amd64 and arm64. Review all four results for the exact candidate before release. The job definition and release policy are in 7854ce4 and 47ccf7d. |
| Adopt the shared v1 restore proof on compatible readers and writers. Retain the capture password with the recovery materials. | Use generated, high-entropy application credentials. The proof lets a repository reader with the password and the other selected values check a guess for a weak remaining value. The 600,000-iteration cost raises the cost of each guess. Keep weak or unverified legacy captures on the independently verified whole-machine recovery path. |
| Preserve held storage and pay the retention cost when ownership or inventory is ambiguous. | Keep expiry on hold across mixed host versions. The parallel backup branch owns the full writer-history, immutable-version and unfinished-upload checks. Even an empty tombstoned bucket needs writer history. Before enabling raw deletion, require those checks in the candidate and provider assurance that a bucket with new contents cannot be deleted. |
| Use receiver-specific peer credentials over the authenticated, encrypted mesh. | Today a sender has one token and a receiver has one fingerprint per observer. Two servers can use distinct tokens in opposite directions. An observer monitoring both still reuses its token. Add per-receiver selection and a bounded overlap for two fingerprints under the same observer name before rotating anything. |
| Migrate workloads to native secret-file consumption, one compatible image at a time. | Today Docker receives selected values through its environment. Add per-revision and per-job read-only mounts, readable by the intended workload UID, outside backups. Cover restart, rollback, jobs and recovery before turning the option on. Check the exact Postgres, MinIO and application images. Start on one host and migrate the second after a successful rehearsal. |
| Prevent sensitive output before the process writes stdout or stderr. | Docker and journald see output before Helios filters it. Use an allowlist of diagnostic fields in each application. Retain the existing 1 GB / 14 day journal configuration and five 20 MB Docker JSON files where that driver is in use. SQLite tails, backup copies and delivered notifications follow separate retention policies. Rotate confirmed exposed credentials and retain protected recovery material for historical snapshots. |

For a recovery rollout, preserve full snapshot IDs and working recovery
materials. Upgrade the destination reader first, then the source writer.
Take fresh app and machine captures, verify the source keys, and rehearse
on the destination. Keep routes, DNS and source writes on their existing
path until a separately approved move reaches cutover. Signing, publication,
host validation and rollout take place in the normal release process.

For peer migration, install compatible readers on both endpoints. Stage the
new fingerprint at its receiver, switch the sender for that receiver alone,
and verify a fresh authenticated summary or observation. Repeat in the
opposite direction with an independent credential. Remove the old pin after
verification. During overlap, roll back the sender before withdrawing its
receiver registration. A revoked or compromised credential stays revoked.

### Advisory gate evidence

The pinned scanner returned 0 for a clean fixture and 3 for a harmless
fixture that called a symbol listed in a synthetic advisory, on all four
target platforms. The first synthetic entry lacked the URL metadata expected
by the scanner's text renderer. Completing the fixture produced the intended
exit status. The eight runs validate the release gate's behavior.
All four scans of Helios itself returned 1 before analysis because the
official database directory was absent. The offline lane cannot establish
current Go vulnerability reachability. No Go module upgrade was applied.

**CI follow-up.** In CI, the advisory job failed on every push from 6ae3e2a
to ba15d2d. setup-go puts the `go` directive's Go 1.26.10 on PATH. The
scanner calls that `go`, so it type-checked the Go 1.27 standard library at
language version 1.26, and every scan stopped with a scanner error. The job
now puts the module's selected toolchain first on PATH, builds the scanner
with it and checks the binary's Go version. Running that way against the
official database, the scan found two reachable advisories on all four
platforms:

- GO-2026-6859, an HTTP/1 server crash in `net/http`, fixed in Go 1.27.4;
- GO-2026-6974, in `go.opentelemetry.io/otel/trace` v1.35.0, fixed in v1.47.0.

The toolchain moved to Go 1.27.4 and the OpenTelemetry modules to v1.47.0.
`go mod tidy` also marked `spf13/pflag` as direct. All four scans then
returned 0 reachable vulnerabilities, with 3 unreachable in required modules.
`make check` passed once through the isolated Mac wrapper.

### Git policies implemented after the first handoff

| Priority and result | Decision and evidence | Commit |
| --- | --- | --- |
| High, confirmed. Elevated workloads require local operator approval. | A Git push, uploaded tree or webhook can automatically deploy only when both the proposed and active revisions have unprivileged workloads with no added Linux capabilities. The policy covers cron and release workloads and remains in effect on recovery. A local operator can review the displayed plan and apply its digest. TestDeployRequiresHostApprovalForElevatedWorkloads, TestGitSocketRechecksMutableSourceAtPlanAndCapture and TestRecoverDeployChecksAuthorityOnThePrivateCapture cover planning, socket scope and recovery. | eed67bb |
| Medium, confirmed. A signed delivery is accepted at most once per enrollment. | SQLite commits the signed-body hash before dispatch. Repeated deliveries remain claimed after failure, interruption or restart. An interrupted acceptance can leave zero completed deployments. Check operation history and review a fresh plan if a deployment is still required. TestWebhookRetainsDeliveryAfterFailureOrInterruption and TestWebhookClaimHasOneWinnerAndExpiresOnlyWithEnrollment cover the receiver and journal. | d0e1331 |

Existing and machine-recovered webhook enrollments pause until they receive
fresh signing credentials. Re-enroll each hook and update its Git provider
secret and its read-only deploy key when used. The signing key's separate
storage entry also prevents an older receiver from using a new enrollment.
SQLite retains registration and body hashes for the enrollment's lifetime.
An ordinary new push remains eligible for deployment. The two controls share
the same webhook handler on the integration branch.

### Local landing evidence

On the combined Git implementation at 8df004f, the targeted Git deployment,
app, daemon, CLI, state and integration checks passed through the isolated
Mac wrapper. The Linux/amd64 cross-build also passed. Actionlint accepted the
advisory workflow. The preceding full-suite results are recorded separately
under verification at handoff. The control-specific race fixtures passed in
the webhook checkout. All changes in this hardening review were selected for
local next. The separate backup branch owns its combined storage integration.

### Delegated recovery changes reconciled against local next

The combined backup and hardening landing at c9d20d8 included the staged
manifest check from 417d908 and the historical checkpoint behavior from
2d5aef5. TestRestoreRechecksSnapshotManifestWhenSecretDeclarationsChange
and TestCheckpointRestoreConsumesOriginalDerivedValueFromSealedRevision
exercise them. The README already described the restic capture password and
rotation. Commit 677c598 makes that guidance explicit and checks the portable
proof with a rotated password and a fresh capture.

For 5630930, the missing behavior was selection of a unique app snapshot
prefix shorter than eight characters. The six-character fixtures failed at
planning and passed after 1e97d7d. Ordinary restore resolves the prefix
in the app's inventory and pins the full ID. Missing or unreadable inventory
stops the restore before staging, including for a full ID. Machine recovery
retains its eight-character minimum. The other three delegated branches
were patch-equivalent to local next.

The isolated app, restic and CLI package suites passed. The focused restore
selection, manifest, checkpoint, replay and password-rotation checks passed.
