# AICR Roadmap

AICR provides reproducible GPU Kubernetes configurations, published validation
evidence, and stable integration interfaces.

## How to read this roadmap

Each focus area states an outcome, the initiative or epic that tracks it, and
the groups of work that lead to it. Priority and sequencing change as work
lands and capacity shifts, so they live in the tracking issues rather than
here. This file changes when an outcome is added, met, or retired.

Listing work here is not a support claim. A recipe coordinate is Supported only
under the [maturity](#maturity) rules below.

## Next six months

We aim to deliver three technical outcomes.

- Demonstrate one partner-run integration. The partner maintains the catalog,
  uses its existing deployment tools, and publishes signed validation results
  from its own CI.
- Qualify selected Run:ai inference configurations with a real model serving
  requests, and publish the performance results.
- Test one upgrade and rollback between AICR releases. Verify that a
  representative GPU workload runs before the upgrade, after the upgrade,
  and after rollback.

For contributors, we plan to publish a single integrations guide, hold
regular public community meetings, and document who reviews changes,
makes project decisions, and manages releases.

## Focus areas

| Focus area | Outcome | Tracking |
|---|---|---|
| [Run more GPU-accelerated Kubernetes systems with proven configurations](#run-more-gpu-accelerated-kubernetes-with-proven-configurations) | Selected environments gain reusable recipes with maintained qualification evidence | [#3153](https://github.com/NVIDIA/aicr/issues/3153), [#3076](https://github.com/NVIDIA/aicr/issues/3076) |
| [Enable Kubernetes ecosystem integrations](#enable-kubernetes-ecosystem-integrations) | Partners maintain catalogs, validate their environments, and publish evidence through their own platforms | [#3920](https://github.com/NVIDIA/aicr/issues/3920) |
| [Reach production workloads faster](#reach-production-workloads-faster) | Users run selected workloads with verifiable artifacts, useful diagnostics, and qualified change paths | [#1041](https://github.com/NVIDIA/aicr/issues/1041), [#3154](https://github.com/NVIDIA/aicr/issues/3154) |

### Run more GPU-Accelerated Kubernetes with proven configurations

Expand recipe breadth across hardware and Kubernetes services, and deepen
workload and platform coverage where users and maintainers can sustain it.

- **Qualified configurations.** Add selected hardware, OS, and managed-stack
  combinations with real-cluster evidence and explicit ownership
  ([#3153](https://github.com/NVIDIA/aicr/issues/3153)).
- **Recipe authoring.** Make new recipes easier to derive from criteria and
  shared mixins, without copying configuration that later drifts
  ([#2117](https://github.com/NVIDIA/aicr/issues/2117)).
- **Continuing qualification.** Maintain UAT and evidence for supported
  configurations, with declared test depth, hardware access, and cadence
  ([#3076](https://github.com/NVIDIA/aicr/issues/3076)).

**Boundaries:** A recognized criteria value does not imply qualified support.
New coordinates need an acceptance owner and continuing qualification access.
Broader matrix and scale expansion depend on committed demand and capacity.

### Enable Kubernetes ecosystem integrations

Let partners use AICR's configuration and validation through the deployment
engines they already own, and maintain their integrations upstream.
[ADR-032](docs/design/032-portable-integrations.md) proposes shared,
vendor-neutral contracts for catalogs, discovery, validation, and evidence.

- **Portable catalogs.** Carry partner-maintained catalogs through discovery,
  recipe resolution, bundling, and validation
  ([#3920](https://github.com/NVIDIA/aicr/issues/3920)).
- **Partner evidence.** Validate explicitly selected, externally managed
  components and publish portable, verifiable results
  ([#3923](https://github.com/NVIDIA/aicr/issues/3923),
  [#3933](https://github.com/NVIDIA/aicr/issues/3933)).
- **Developer and contributor experience.** Test how contributors use coding
  agents to configure AICR and diagnose failures. Fix the problems those tests
  uncover. Improve guides for catalog authoring, validation, and evidence
  publication.
- **CNCF AI Conformance.** Extend the existing checks and improve integration
  with the upstream test suite
  ([#3710](https://github.com/NVIDIA/aicr/issues/3710)).
- **Integration and adoption guides.** Publish an integrations page that shows
  how to get started, who maintains each integration, and where to find
  qualification evidence. Document how adopters use AICR in practice, with
  examples they agree to share.

**Boundaries:** AICR-maintained and partner-maintained integrations share the
same bar: real-hardware validation, published evidence, and ongoing maintenance.
Start with concrete integrations; broader adapter or accelerator expansion
needs its own maintainer and acceptance criteria.

### Reach production workloads faster

Shorten AICR's part of "time to production token": from an available Kubernetes
cluster to an inference service that serves requests and passes the recipe's
declared health, conformance, and performance checks. Apply the same
qualification discipline to training workloads, with published evidence for
the configuration tested.

- **Near-term Run:ai milestone.** Complete real-workload qualification and
  publish evidence for selected Run:ai inference configurations, including the
  required performance gate. LWS, Knative, and NIM integration has landed;
  qualification is the remaining milestone
  ([#3302](https://github.com/NVIDIA/aicr/issues/3302)).
- **Targeted workload gaps.** Requalify Dynamo configurations after stack
  changes and close the standalone Slurm topology-membership validation gap
  ([#3882](https://github.com/NVIDIA/aicr/issues/3882),
  [#2998](https://github.com/NVIDIA/aicr/issues/2998)).
- **Security and transparency.** Verify the exact artifacts users consume,
  harden recipe-controlled workload defaults, and maintain runtime AI BOM
  inventory ([#3958](https://github.com/NVIDIA/aicr/issues/3958),
  [#4203](https://github.com/NVIDIA/aicr/issues/4203),
  [#4083](https://github.com/NVIDIA/aicr/issues/4083)).
- **Operational visibility.** Qualify telemetry changes and their upgrade paths
  so operators can diagnose workload and runtime failures
  ([#3445](https://github.com/NVIDIA/aicr/issues/3445)).

#### Know whether a cluster is ready for workloads

Build on published validation and existing workload journeys. Fix specific
execution, freshness, and diagnostic gaps, and preserve what ran, failed, or
was skipped ([#3155](https://github.com/NVIDIA/aicr/issues/3155)).

Performance checks remain bounded and qualified for the workload and
configuration tested ([#2683](https://github.com/NVIDIA/aicr/issues/2683),
[#1044](https://github.com/NVIDIA/aicr/issues/1044)). NVCRE execution remains
opt-in, with bounded node footprint, duration, and cleanup. Fix existing
scale-related defects independently of a larger qualification program; new
scale claims need an explicit contract and booked test capacity
([#2427](https://github.com/NVIDIA/aicr/issues/2427)).

#### Change components without disrupting workloads

Preserve resource identity and explain component transitions against the
installed state ([#3154](https://github.com/NVIDIA/aicr/issues/3154),
[#2424](https://github.com/NVIDIA/aicr/issues/2424)). Qualify a real
release-to-release upgrade and rollback with retained evidence
([#2534](https://github.com/NVIDIA/aicr/issues/2534)). For the selected
release pair, verify a representative GPU workload before the change, after
the upgrade, and after rollback.

The opt-in [AICR Operator](https://github.com/NVIDIA/aicr/issues/3285) is one
adoption path. Additional orchestration surfaces need an adopter and a
maintenance owner. A tested version pair does not qualify a range, and a
fresh-install result does not establish upgrade safety.

## Project governance and release practices

- **Maintainer responsibilities and decisions.** Keep the public roster current
  with maintainer affiliations, responsibilities, and review ownership.
  Document the nomination and voting process, and propose rules for balancing
  representation across organizations and resolving tied votes.
- **Community participation.** Hold a recurring public community meeting,
  publish notes and project decisions, and document where contributors can ask
  questions, propose changes, and get involved in reviews.
- **Security and release continuity.** Keep vulnerability and Code of Conduct
  reporting contacts and escalation paths current. Publish the project's
  security self-assessment and repository safeguards, work toward the OpenSSF
  Best Practices passing badge, and review licenses for artifacts AICR
  distributes. Test that users can verify both older and newer releases and
  validation results when signing identities change.

## Established capabilities

Maintain these delivered capabilities rather than treating their completed
implementation as new roadmap investment.

### Let teams deploy their parts of the stack

Helm-local `core` and `ops` bundles separate owners within one verified,
same-generation configuration ([#3156](https://github.com/NVIDIA/aicr/issues/3156)).
Maintain class boundaries, ordering, verification, and non-split parity.
Additional classes, GitOps splitting, independent artifacts, and
mixed-generation compatibility need separate demand and qualification.

### Recover unhealthy nodes safely

Maintain the monitoring and opt-in recovery baseline
([#2623](https://github.com/NVIDIA/aicr/issues/2623)), with one owner per
state-changing action and diagnostics before remediation. New failure modes
need bounded, platform-specific acceptance; existing recipes remain
monitoring-only unless an operator opts in.

## Established in v1

These foundations shipped in v1.0.0. They stay in force and keep improving, but
they are no longer open roadmap outcomes.

### API stability

Each public surface has a committed compatibility baseline and a gate that
fails on unintended breakage. The gates run in `make qualify` and the merge
gate.

| Surface | Baseline and gate |
|---|---|
| CLI flags and subcommands | `pkg/cli/testdata/cli-surface.golden`, gated by `pkg/cli/surface_test.go` |
| REST API | `api/aicr/v1/server.baseline.yaml`, gated by `make openapi-diff` |
| Go SDK facade | `pkg/client/v1` exported surface, gated by `make api-diff` against the latest stable release |
| Bundle layout and artifact schemas | `pkg/bundler/testdata/layout/manifests/` and `api/aicr/v1/schemas/baseline/`, gated by `make test` |

An integrator can implement the snapshot, recipe, bundle, validate, and
evidence workflows through `aicr.run/pkg/client/v1` without
importing another AICR `pkg/*` package. [RELEASE.md](RELEASE.md#deprecation-policy)
defines breaking changes and the deprecation policy for every surface; breaking
changes after v1 require a major version bump, apart from the exceptions it
lists. Artifact maturity is a separate axis, governed by [ADR-022](docs/design/022-artifact-maturity-and-deprecation.md).

### Maturity

Coverage is expressed as recipe coordinates across service, accelerator, OS,
intent, and platform. A file's presence alone is not evidence that a coordinate
works.

- **Supported:** the upstream recipe resolves and bundles, deploys on real
  hardware, passes its declared validation phases, and has published,
  verifiable evidence.
- **Preview:** the recipe path and evidence are useful for early adoption, but
  AICR does not yet make the complete production support and lifecycle
  commitment required for Supported status. Current Preview coordinates are
  listed in [recipe development](docs/integrator/recipe-development.md#current-preview-coordinates).
- **Planned:** tracked work that is not yet part of AICR's support contract.

[AICR Recipe Validation](https://validation.aicr.run/) is the canonical public
evidence channel. It publishes recipe coordinates, AICR and Kubernetes
versions, per-source and per-test results, evidence identities, historical
runs, and reproducible `aicr evidence verify` commands. Validation measures the
artifact a recipe actually ships, not a test-only fixture.

Evidence trust class is not part of the Supported definition. Supported
requires that the evidence signer is recorded, allowlisted in
`recipes/evidence/allowlist.yaml`, and verifiable, not that it is first-party.

### Supply chain

The supply-chain baseline is complete under
[#1149](https://github.com/NVIDIA/aicr/issues/1149): build provenance, bundle
and evidence signing and verification, offline and private trust modes,
KMS-backed verification, signed recipe data, verify-on-deploy guidance, and
end-user verification documentation. Binding artifacts and evidence to exactly
what was assessed continues under
[Change components without disrupting workloads](#change-components-without-disrupting-workloads).

### Contribution path

AICR keeps its user, integrator, and contributor documentation, recipe quality
checks, KWOK coverage, and community contribution path. Self-service
contributor checks, such as static recipe validation before a pull request,
continue under epic [#3155](https://github.com/NVIDIA/aicr/issues/3155).
