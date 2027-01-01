---
title: Release 0.1.0 preview
description: What the first Kognition release is, which platforms it supports, what it publishes and the limits and open gates it ships with.
---

# Release 0.1.0 preview

This page defines the first release. It states what the release claims and, as
plainly, what it does not. Evidence behind a claim is linked or dated; a claim
without evidence is listed as a limit.

The release is a **preview of the `v1alpha1` APIs**. Resource definitions, the Helm
values and the `kognitionctl` commands can change incompatibly in a later release.
Nothing here is a production certification.

## Supported targets

These are the targets the preview is meant for. The last column says what has actually
been run; a target is only as verified as that column says.

| Target | What backs it | What has been run |
| --- | --- | --- |
| kind (local Kubernetes) | The `access-e2e`, `access-e2e-chart` and `action-api-e2e` workflows install the chart on a disposable kind cluster and exercise human access and the aggregated action API. | Nightly in CI, and on pushes to `main` that touch the code they cover. |
| AKS | [AKS setup](../getting-started/aks.md). The reviewed Cilium network profile is pinned in [Testing](../testing.md). | Run manually. Most recently `0.1.0-rc.5` on 2026-12-29, upgraded in place from `rc.4` with [manual steps](#known-limits) and checked for approval gates; on 2026-12-31 it came back healthy after a cluster stop and start and a team workflow completed. The last fresh install from published packages recorded here is [`0.1.0-rc.1`](#release-candidate-010-rc1). Not in CI. |
| Rancher Desktop (k3s) | The generic [Kubernetes setup](../getting-started/kubernetes.md) with the fresh installer, after installing Cilium and cert-manager. | Run manually on 2026-12-17 with the same published packages and sample bundle as AKS; third-party images came from a local registry. 39 Agents and 4 KnowledgeBases Ready. The evaluation sample failed on judge-step timeouts with the sample's 30 second judge timeout and passed with 120 seconds (#154; see [Release candidate 0.1.0-rc.1](#release-candidate-010-rc1)). Not in CI. |
| Standalone (Compose) | [Compose setup and recovery limits](../standalone-compose.md), which describes it as a local development deployment. | **Nothing in CI starts it.** It is documented, not tested. |
| EKS, GKE and other conformant clusters | Expected to work through the generic Helm profile; see the caveats below. | Nothing. |

### Caveats for clusters that were not tested

- **The fresh installer requires Cilium.** `kognition-install` forces
  `stdioIsolationProfile=cilium` and requires the `cilium.io/v2` API. The chart itself
  defaults to the plain `network-policy` profile, so install with Helm directly to
  avoid the installer's requirement.
- **Network paths differ per platform.** The API server must reach the admission
  webhooks and the aggregated action API. Rules for that path and for NetworkPolicy
  enforcement are specific to each platform and are not verified here. Run the
  [aggregation platform check](aggregation-platform-check.md) first.
- **Nothing has run there.** Report the first install result as a qualification, not as
  support.

## What the release publishes

Published by the `release` workflow on a `v*.*.*` tag, to `ghcr.io/microsoft`:

- the container images the chart references (control plane, gateways, controllers,
  the action server, `kognitionctl`, the runtime profiles and the knowledge ingester
  and provider images), for `linux/amd64` and `linux/arm64`;
- the three Helm charts, as OCI artifacts under `charts/`.

It also creates a **GitHub Release** with the downloads below, after everything else was
published, so no release page exists for a build that failed part-way. A prerelease is
marked as one and is not the latest release.

Images carry build provenance and an SBOM. Each image is tagged with the release version.
**Only a final release moves `latest`**, and only forward: a prerelease such as
`0.1.0-rc.1`, or a final release older than one that already exists (a `0.1.1` backport
after `0.2.0`), is reached by its own tag only. A prerelease is marked as one by its tag,
so the backport is a normal release that is not the latest. A real publish runs only from
`main` or from a version tag, and publishes queue one behind another.

A manual dispatch of the workflow is a **dry run by default**: it builds every image
without pushing, packages the charts, builds the archives and keeps the assembled release
assets, `SHA256SUMS` included, as a workflow artifact for seven days. Publishing requires
a tag push or an explicit `dry_run: false`.

The release is a set of packages that users download and install, not a running
service: it is qualified by installing from the published packages, not by operating a
hosted instance.

## Downloads

The GitHub Release attaches, for each of `linux`, `darwin` and `windows` on `amd64` and
`arm64`, one archive (`.tar.gz`, `.zip` on Windows) named
`kognition-<version>-<os>-<arch>`. Each holds `kognitionctl` and `kognition-install`
and the `LICENSE.TXT`, `NOTICE` and `PRIVACY` files that the images carry. The three Helm
charts are attached as `.tgz`, and `SHA256SUMS` lists every file.

```bash
sha256sum --check --ignore-missing SHA256SUMS
gh attestation verify kognition-<version>-linux-amd64.tar.gz --repo microsoft/kognition
kognitionctl version
kognition-install version
```

The binaries are statically linked and built with `-trimpath`, so they carry no
build-machine paths. A build from source reports `dev`. `kubectl-kognition` is not
attached; use `kognitionctl`.

`NOTICE` preserves the legal texts of the Go dependencies. As for the images, its own
statement stands that completeness is not certified and that distribution-specific
review is needed before external publication.

## Known limits

| Area | Limit |
| --- | --- |
| API stability | `v1alpha1`; breaking changes are allowed. |
| Signatures | Release images and charts are not signed. Provenance and SBOM are attached to the images, and the downloads have a GitHub build-provenance attestation. [Artifact signing](../artifact-signing.md) covers Tool and Model artifacts only. |
| Release notes | Generated from the merged pull requests only. |
| Installers | No package-manager packages (Homebrew, winget, krew) and no `kubectl-kognition` download. |
| Uninstall | A full uninstall needs `kognitionctl retire-runtime-approvals`. Tombstones are held 90 days and block namespace and CRD deletion otherwise. See [Bootstrapping](../bootstrapping.md). |
| Human access control | Rotation of the action server's CA key is manual, and the action server's NetworkPolicy is off by default and needs platform-specific values. See [Action API operations](action-api.md). |
| Upgrades | There is no supported in-place upgrade yet; [`kognition-install upgrade`](../adr/0037-in-place-upgrade.md) is accepted but not implemented. A plain `helm upgrade` is unsupported: it does not verify admission again, it needs the controller's replica count and the CRDs applied by hand, and up to `rc.5` it also needs the completed `kognition-migrations-*` Job deleted first. No upgrade test runs in CI. |
| Scale | No scale qualification. |
| Upgrade notice | Upgrade from `0.1.0-rc.4` or earlier: `rc.5` fixes approval gate defects. |

## Open gates

These are tracked in `BACKLOG.md`. Decided 2026-12-15:

| Gate | Source | Decision | State |
| --- | --- | --- | --- |
| Current-candidate release acceptance | T-0186 | Must close before the tag | Open until the release owner accepts the evidence. The published `0.1.0-rc.1` packages installed and ran the governed samples on AKS, and installed with the samples applied on Rancher Desktop, where the evaluation sample needed a longer judge timeout (#154). They also installed on a disposable kind cluster (see [Release candidate 0.1.0-rc.1](#release-candidate-010-rc1)). Not covered: the skipped collaboration and external-agent samples, CI, and the unattended repeatability of the sample run |
| Reproducible runtime image matrix with fresh scans | T-0187 | Must close before the tag | Open. The `image-scan` workflow passed for all 19 images on `linux/amd64`, unsuppressed, on `main` at `b1191498` on 2026-12-16 ([run 49945642327](https://github.com/microsoft/kognition/actions/runs/49945642327)), and for all 19 on both `linux/amd64` and `linux/arm64` (38 jobs, arm64 on native runners) on `main` at `b8270475` on 2026-12-17 ([run 50100907883](https://github.com/microsoft/kognition/actions/runs/50100907883)); the Go images build with Go 1.26.12. The published `0.1.0-rc.1` images are multi-platform with provenance and an SBOM, checked on `kognition-apiserver` only. Still needed: recorded installed versions and image-owned test results, and the SBOM and provenance of every published image |
| Active GitOps update and recovery acceptance | T-0189 | Ships as a stated limit | Open |
| Knowledge provider security gate | [Security gate backlog](../development-plans/features/knowledge-provider-execution/security-gate-backlog.md) | Blocks the knowledge-provider features: they are not part of the supported preview until it closes | Blocked for production activation |
| Security-owner review of the retirement design | [#98](https://github.com/microsoft/kognition/issues/98) | Ships as a stated limit | No sign-off on record |

## Decisions

1. **The `latest` tag.** Only a final release moves it (decided 2026-12-15).
2. **Publication.** Pushing to GHCR is an external publication and needs explicit
   approval each time, including for a release candidate.
3. **Gates.** As in the table above.

## If a publishing run fails

**Re-run all jobs**, not "Re-run failed jobs". A retried job keeps the outputs of the jobs
that succeeded, including the decision whether this release may move `latest`, and that
decision can be stale if a newer release shipped in between. A real publish therefore
refuses to continue in a later attempt unless `resolve-tag` ran again in it. A full re-run
pushes the images and charts again under the same tag and replaces its own artifacts.

The GitHub Release is created last, as a draft that is made public only after every asset
is attached. If the release step failed, delete the leftover draft (and the release, if it
was published) before re-running; the tag stays. A publish also refuses a tag that already
exists on a different commit than the one being built, so a release cannot attach this
build to other source.

## How to rehearse

Dispatch the workflow from the branch you want to try; the default is a dry run, and a
dry run may run from any branch:

```bash
gh workflow run release.yml --ref <branch> -f tag=0.0.0-dryrun.1
```

A dry run passes only when every image builds for both platforms, the chart lint, render
and regression suites pass, the archives build, and the `release-assets-<tag>` artifact
holds the archives, the chart packages and `SHA256SUMS`. It cannot exercise the
attestation or the GitHub Release themselves.

Last rehearsed on 2026-12-16 from `main` at `b1191498`
([run 49919120119](https://github.com/microsoft/kognition/actions/runs/49919120119)):
every job passed. The six archives and three chart packages in the artifact matched
their nine `SHA256SUMS` entries. The Windows and Linux `amd64` archives hold
`kognitionctl`, `kognition-install` and the three legal files. Only the two binaries in
the Windows `amd64` archive were executed: `kognitionctl.exe` reported version `0.1.0`
and that commit, and `kognition-install.exe` reported version `0.1.0` (the release stamps
it with a version only, so it prints no commit). The other four archives were checked by
checksum alone.

## Release candidates

| Candidate | Published | Added since the previous one |
| --- | --- | --- |
| `0.1.0-rc.1` | 2026-12-17 | First publication; see below. |
| `0.1.0-rc.2` | 2026-12-18 | Release publishing, sample and dependency fixes (#150..#157). |
| `0.1.0-rc.3` | 2026-12-23 | Reliability fixes for delegation, tools, team context and output validation (#158..#169). |
| `0.1.0-rc.4` | 2026-12-24 | Output contracts that ask the model for JSON (#170). |
| `0.1.0-rc.5` | 2026-12-29 | Approval gate fixes (#171..#173). |

The latest weekly `image-scan` run on `main` passed on 2026-12-28
([run 52241632385](https://github.com/microsoft/kognition/actions/runs/52241632385),
`c153a108`).

## Release candidate 0.1.0-rc.1

Published on 2026-12-17 from `main` at `2745d668`, as a prerelease that is not the latest
release ([run 50118701204](https://github.com/microsoft/kognition/actions/runs/50118701204),
second attempt; the first attempt failed to tag a chart on GHCR, which the full re-run
cleared, and #155 now retries a failed chart push). Two defects surfaced only by real
publishing runs and were fixed before it:
the tag guard queried the commit with a ref the API rejects (#148), and the workflow also
pushed every image under a second, unprefixed name that collided with an existing
`tool-gateway` package (#149).

What was checked on the published packages:

- 28 of 28 jobs passed. The GitHub Release is a public prerelease with the six archives,
  three chart packages and `SHA256SUMS`; the latest release did not change.
- All nine files match `SHA256SUMS`, and `gh attestation verify` accepts the Linux
  `amd64` archive. The Windows `amd64` binaries run: `kognitionctl` reports `0.1.0-rc.1`, the
  commit and Go 1.26.12; `kognition-install` reports `0.1.0-rc.1`.
- The `kognition` chart pulled from `ghcr.io/microsoft/charts` is byte-identical to the
  release asset. The images carry only the version tag and no `latest`. `kognition-apiserver`
  is a `linux/amd64` and `linux/arm64` index with provenance and an SBOM.
- On a disposable kind cluster with Cilium 1.20.2 and cert-manager 1.21.3, the downloaded
  `kognition-install fresh` installed the chart pulled from GHCR with images from
  `ghcr.io/microsoft`. The admission and migration checks passed and every pod was Running
  or Completed.
- On AKS and on Rancher Desktop, after the wipe in [Bootstrapping](../bootstrapping.md#8-uninstall),
  the downloaded `kognition-install fresh` installed the chart pulled from GHCR with the
  controller and runtime images pinned by digest and every other Kognition image at
  `0.1.0-rc.1`, all from `ghcr.io/microsoft`. The pgvector knowledge provider chart came from
  GHCR too. Third-party images (PostgreSQL with pgvector and the sample fixtures) came from a
  private registry on AKS and a local one on Rancher Desktop.
- On both clusters the sample bundle installed with 39 of 39 Agents and 4 of 4 KnowledgeBases
  Ready, 13 Workflows applied (Workflows carry no Ready condition) and no pod outside Running or
  Completed. The collaboration and external-agent samples were skipped because those
  capabilities are not enabled. A scan of every namespaced `kognition.dev` kind found no failed
  resource on AKS. It found **failed resources on Rancher Desktop**, listed next.
- **The evaluation sample failed on Rancher Desktop, and the cause is the judge's timeout.** It
  failed in both installs there (the first also failed `hello-agent-quality-manual`; the second
  failed `hello-agent-quality-g1`). The judge (`hello-agent-judge`) handles one session at a time
  and the Evaluation starts one judge job per case, so the jobs queue (the runtime answered
  `409 Conflict`) and the wait counts toward the judge's 30 second `runtime.timeout`; the judge
  sessions hit `SessionTimeoutExceeded`, and the Evaluation, its EvaluationRun and the AgentJobs
  ended `Failed`. On AKS the same sample passed, each case taking 11 to 13 seconds; on Rancher
  Desktop the cases took 10 to 22 seconds. With the judge's timeout raised to 120 seconds on the
  live cluster, the Evaluation and both EvaluationRuns were recreated and passed 3 of 3 cases
  each, with no failed instance or job. The sample change is #154. The target `hello-agent` keeps
  its 30 second timeout; its slowest case took 22 seconds there.
- Earlier on Rancher Desktop, while the bundle was first being installed, model calls also
  stalled or failed: an `AgentInstance` hit its 30 second timeout twice, a five-agent
  `WorkflowRun` step hit its 5 minute timeout, and a later run failed with a 401 from the model
  provider. Each cleared on a retry, and a separate verification run completed all five steps
  with real model output. These were not isolated.
- **The sample installer did not report the failed Evaluation.** `make samples-full-install`
  said "no terminal failed resources" because its health check covers a fixed list of kinds that
  carry the bundle label, and it does not include `evaluations` or `evaluationruns`; the
  AgentJobs the evaluation controller creates are not labelled. #153 adds both kinds. Until it
  merges, treat that message as covering the old list only.

Known leftovers: the failed first publish created unprefixed packages in `ghcr.io/microsoft`
(`apiserver`, `ctl`, `migrate`, `controller-manager` and 13 others). Nothing refers to them and
removing them needs package delete access that the release owner did not have.
