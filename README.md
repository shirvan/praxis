# Praxis

**Declarative infrastructure automation — without the cluster.**

[Why Praxis](#why-praxis) · [Get Started](#get-started) · [Docs](#documentation) · [Future](docs/FUTURE.md)

---

> Praxis is in alpha, with limited real world testing. Alpha upgrades may change wire contracts, durable state, saved plans, and templates; upgrade Core, all driver packs, the CLI, and chart together, and regenerate saved artifacts when required.

Infrastructure-as-code tools stop paying attention the moment `apply`
returns. A security group opened "temporarily" in the console, a tag removed
by a script, a queue policy deleted by hand — none of it surfaces until the
next time someone runs `plan`. The tools that do watch continuously, like
Crossplane and Kubernetes operators, require running a cluster just to
manage cloud resources.

Praxis does both halves without the cluster. You declare resources in typed,
validated [CUE](https://cuelang.org/) templates; Praxis provisions them in
dependency order, then keeps checking: every resource is re-compared against
reality on a five-minute interval, drift is corrected (or just reported —
your choice per resource), with deployment and drift transitions recorded in an event stream.
The whole stack runs from Docker Compose on a laptop or as a self-hosted
deployment with Restate.

```bash
# Declare a bucket in a CUE template (typed, validated, with defaults)
cat > bucket.cue <<'CUE'
resources: archive: {
    apiVersion: "praxis.io/alpha"
    kind:       "S3Bucket"
    metadata: name: "orders-archive"
    spec: {
        region:     "us-east-1"
        versioning: true
        tags: team: "payments"
    }
}
CUE

praxis plan bucket.cue --account prod      # see exactly what would change
praxis deploy bucket.cue --account prod --key orders --wait

# From now on the bucket is reconciled every five minutes. Disable
# versioning in the console and it's re-enabled, with a drift event logged.
praxis observe Deployment/orders
```

Praxis is built on [Restate](https://restate.dev), a durable execution
engine. Durable Restate RPC invocations survive process crashes and resume
from their journal. Provider calls can still be retried after an ambiguous
network outcome, so each driver must use provider idempotency and observe-before-act checks. Each resource is a single-writer stateful object, so there are no
racing updates and no distributed locks.

For the full reasoning behind the design, read the
[Architecture document](docs/PRAXIS_ARCHITECTURE.md).

```mermaid
graph TD
    CLI["Praxis CLI / API"] --> Restate["Restate<br/>durable execution engine"]
    Restate --> Core["Praxis Core<br/>commands, workflows, templates, events"]
    Core -->|"Restate RPC"| Drivers

    subgraph Drivers["Driver Packs"]
        Storage
        Network
        Compute
        Identity
        Monitoring
    end

    Storage --> AWS["AWS APIs"]
    Network --> AWS
    Compute --> AWS
    Identity --> AWS
    Monitoring --> AWS
```

---

## Why Praxis

Managing cloud infrastructure today means choosing between extremes:

- **Terraform** gives you plan-and-apply but no continuous reconciliation, no drift correction, and state file contention at scale.
- **Crossplane** gives you Kubernetes-native reconciliation but requires operating a full cluster just to manage cloud resources.
- **CDK / Pulumi** give you real programming languages but the same imperative plan-apply model underneath.

None of them let you declare infrastructure, have it continuously converged, and run it all from a Docker Compose stack.

### What Praxis Does Differently

| | Terraform | Crossplane | Praxis |
| --- | --- | --- | --- |
| **Execution model** | Plan → Apply (imperative, manual) | Continuous reconciliation | Continuous reconciliation |
| **Runtime requirement** | CLI + state backend | Kubernetes cluster | Restate server (single binary) |
| **Drift detection** | Manual (`terraform plan`) | Automatic | Automatic |
| **Coordination guarantee** | None (can leave partial state) | At-least-once | **Durable RPC journaling** |
| **Crash recovery** | Manual intervention | Controller restart + re-reconcile | Automatic journal replay |
| **Dependency resolution** | Provider-determined | Composition functions | DAG from output expressions |
| **Template language** | HCL | YAML + Compositions | CUE |

### Key Capabilities

**Durable Execution.** Restate journals the durable RPC steps around each driver operation. A crashed invocation can resume from its journal, while AWS requests remain subject to provider retries, idempotency, and ambiguous outcomes.

**Continuous Reconciliation.** Drivers automatically detect and correct configuration drift on a 5-minute interval using Restate's durable timers. No external cron, no polling infrastructure.

**Single-Writer Guarantee.** Each resource is a Restate Virtual Object with exclusive handler execution. No racing updates, no distributed locks, no optimistic concurrency conflicts.

**Dependency-Aware Orchestration.** Templates declare cross-resource dependencies via output expressions (`${resources.<name>.outputs.<field>}`). The orchestrator builds a DAG and dispatches resources with maximum parallelism as dependencies complete.

**Plan Before Apply.** Preview exactly what would change before committing — per-field diffs for every resource, including those with cross-resource expression references. Expression-bearing resources are resolved at plan time using live driver state, just like `terraform plan`.

**Import Existing Resources.** Adopt cloud resources already running in your account. Praxis captures their current state as a baseline and begins managing or observing them.

**Data Sources.** Reference existing cloud resources in templates without managing them. A `data` block performs read-only lookups that inject outputs (VPC IDs, ARNs, CIDR blocks) into managed resource specs — no state stored, no lifecycle tracked. All 51 resource kinds use the generic lookup contract.

**CUE Templates.** Platform teams define typed, validated templates in CUE. End users fill in variables. Output expressions wire resource outputs into downstream specs. Policy constraints enforce organizational standards via CUE unification.

**Lifecycle Protection.** Mark resources with `preventDestroy` to block accidental deletion, or `ignoreChanges` to let external systems co-manage specific fields without Praxis fighting for control.

**Approval Gates.** Mark a workspace as protected and every deployment into it suspends durably with no active worker while it waits for `praxis approve` or `praxis reject`; its persisted state survives restarts. Decisions land in the deployment event stream with the caller-supplied identity, comment, and event time. The identity is an input to the command, so protect ingress access accordingly.

**Point-in-Time Rollback.** Every apply snapshots its plan as a generation. `praxis rollback <key> --to <generation>` replays a known-good generation: changed specs are reverted, resources added since are deleted, resources removed since are re-provisioned — and the rollback itself becomes a new, roll-back-able generation.

**Lightweight Operations.** The entire stack runs in Docker Compose. No etcd, no API server, no cluster to maintain. Drivers are grouped by AWS domain into independent driver packs that register with Restate.

---

## Get Started

Praxis alpha supports a self-hosted Restate runtime, from the single Docker
Compose stack on a laptop through a centralized deployment.

### Try Praxis alpha locally

The supported evaluation path downloads published artifacts. It does not require
Go, `just`, or a repository clone.

#### Prerequisite

- [Docker](https://www.docker.com/) with Docker Compose

#### Download the CLI and stack

Open the [Praxis alpha release](https://github.com/shirvan/praxis/releases/tag/alpha)
and download:

- the CLI archive for your operating system and architecture
- `checksums.txt`
- `praxis-alpha-quickstart.tar.gz`

Verify the downloaded files against `checksums.txt`, place the `praxis`
binary on your `PATH`, then extract and start the stack:

```bash
tar -xzf praxis-alpha-quickstart.tar.gz
cd praxis-alpha-quickstart
./praxis-up
praxis version
```

The bundle pulls the six `:alpha` Praxis images from GHCR and starts them with
Restate and Moto. It compiles nothing locally.

#### Plan and deploy

```bash
praxis plan bucket.cue --account local
praxis deploy bucket.cue --account local --key quickstart --yes --wait
praxis get Deployment/quickstart
praxis delete Deployment/quickstart --yes --wait
./praxis-down
```

Praxis alpha is one mutable contract. Update the CLI, all service images,
schemas, chart, and templates together. Backwards compatibility between alpha
revisions is not supported.

For source builds and contributor workflows, clone the repository and follow
the [developer guide](docs/DEVELOPERS.md).

### Centralized Deployment (Kubernetes)

For team environments, deploy Praxis on Kubernetes with the Helm chart attached
to the same GitHub alpha release. The chart deploys all Praxis components with
the bundled Restate runtime.

```bash
# Deploy with bundled Restate
helm install praxis https://github.com/shirvan/praxis/releases/download/alpha/praxis-alpha-chart.tgz \
  --namespace praxis-system --create-namespace \
  --wait --timeout 10m

# (Optional) Enable autoscaling for driver packs
helm upgrade praxis https://github.com/shirvan/praxis/releases/download/alpha/praxis-alpha-chart.tgz \
  --namespace praxis-system \
  --wait --timeout 10m \
  --set drivers.network.autoscaling.enabled=true \
  --set drivers.compute.autoscaling.enabled=true
```

Use `--wait` and a deployment timeout on every install or upgrade. The chart's
post-install/post-upgrade registration hook runs after the workloads become
ready and then registers their service endpoints. If a chart-managed Secret is
replaced, its checksum rolls the workloads automatically; content changes to
an externally managed Secret require rerunning `helm upgrade --reuse-values`
to restart the workloads.

Raw YAML manifests (without Helm) are available in [`examples/ops/k8s/`](examples/ops/k8s/) for environments where Helm is not an option.

#### Production Readiness

Restate is built for production workloads:

- **Restate data protection** — [S3 partition snapshots](https://docs.restate.dev/server/snapshots) alone are not a complete backup. Protect Restate metadata, logs, partition store, effective configuration, and the data directory together; for a single node, stop Restate or take an atomic volume snapshot before archiving.
- **High availability** — Multi-node Restate clusters with replicated log storage for fault tolerance.

Managed Restate is not a supported Praxis alpha deployment mode. It requires
an authenticated, externally reachable callback path that this release does
not ship.

See the [Operator Guide](docs/OPERATORS.md) for Praxis-specific deployment, configuration, and monitoring details. See the [Restate documentation](https://docs.restate.dev/category/restate-server) for Restate server configuration, HA setup, and backup strategies.

### Talk to Praxis

Praxis offers three ways to interact — pick what fits your workflow.

#### CLI

The `praxis` binary is the primary interface. Every command goes through the Restate ingress endpoint.

```bash
./bin/praxis deploy dev-instance --account prod -f examples/ec2/dev-instance.vars.json --key myapp --wait
./bin/praxis get Deployment/myapp
./bin/praxis plan examples/ec2/dev-instance.cue --account prod -f examples/ec2/dev-instance.vars.json
```

See the [CLI Reference](docs/CLI.md) for the full command set.

#### API

Everything the CLI does is an HTTP call to the Restate ingress. Integrate Praxis into CI/CD pipelines, scripts, or internal tools directly:

```bash
curl -X POST http://localhost:8080/PraxisCommandService/Apply \
  -H 'content-type: application/json' \
  -d '{"template": "dev-instance", "account": "prod", "variables": {"env": "staging"}}'
```

See the [API Reference](docs/API.md) and the [OpenAPI spec](api/openapi.yaml).

#### AI Agents

Praxis is built to be driven by any AI agent harness (Claude Code, Copilot,
Cursor, your own loop) — no embedded assistant required:

- Every CLI command supports `-o json`; errors come back as a JSON envelope
  with [stable exit codes](docs/CLI.md#exit-codes).
- `praxis list schemas` and `praxis get schema <Kind>` expose the full CUE
  spec for every resource kind, offline.
- The HTTP API is documented in [docs/API.md](docs/API.md) with a
  machine-readable [OpenAPI spec](api/openapi.yaml).
- [`AGENTS.md`](AGENTS.md) is the repo entry point for agents, with
  step-by-step [skills](skills/MANIFEST.md) — including
  [migrating Terraform/CloudFormation/Crossplane to CUE](skills/migrate-template/SKILL.md).

### Plan Output

```text
Praxis will perform the following actions:

  # S3Bucket "my-bucket" will be created
  + resource "S3Bucket" "my-bucket" {
      + bucketName  = "my-bucket"
      + region      = "us-east-1"
      + versioning  = true
      + tags {
          + env = "staging"
        }
    }

  # SecurityGroup "vpc-0abc123~web-sg" will be updated in-place
  ~ resource "SecurityGroup" "vpc-0abc123~web-sg" {
      ~ description = "old desc" => "new desc"
      - sslPolicy  = "ELBSecurityPolicy-2016-08"
    }

Plan: 1 to create, 1 to update, 0 to delete, 2 unchanged.
```

Symbols: `+` create, `~` update, `-` delete. Fields within an update that change to empty are shown as deletions with the `-` prefix.

---

## AWS Coverage

51 drivers across five domains:

| Domain | Resources |
|--------|-----------|
| **Network** (18) | VPC, Security Group, Subnet, Route Table, Internet Gateway, NAT Gateway, Network ACL, Elastic IP, VPC Peering, Hosted Zone, DNS Record, Health Check, ALB, NLB, Target Group, Listener, Listener Rule, ACM Certificate |
| **Compute** (11) | EC2 Instance, AMI, Key Pair, Lambda Function, Lambda Layer, Lambda Permission, Event Source Mapping, ECR Repository, ECR Lifecycle Policy, EKS Cluster, ECS Cluster |
| **Storage** (12) | S3 Bucket, EBS Volume, RDS Instance, DB Subnet Group, DB Parameter Group, Aurora Cluster, DynamoDB Table, SNS Topic, SNS Subscription, SQS Queue, SQS Queue Policy, SSM Parameter |
| **Identity** (7) | IAM Role, IAM Policy, IAM User, IAM Group, IAM Instance Profile, KMS Key, Secrets Manager Secret |
| **Monitoring** (3) | Log Group, Metric Alarm, Dashboard |

### Limitations

- **AWS only.** No GCP, Azure, or other cloud providers yet.
- **No cross-stack references.** One deployment cannot reference the outputs of another deployment yet.
- **No automatic rollback.** Failed deployments stop and report — they don't automatically revert completed resources. Operators can manually trigger a targeted rollback with `praxis delete Deployment/<key> --rollback`, which deletes only confirmed-provisioned resources in reverse dependency order.

See [FUTURE.md](docs/FUTURE.md) for what's coming next and [`examples/`](examples/) for ready-to-use templates.

---

## Documentation

| Document | Audience | Description |
| ---------- | ---------- | ------------- |
| [Index](docs/INDEX.md) | Everyone | One-table directory of all documentation |
| [Architecture](docs/PRAXIS_ARCHITECTURE.md) | Everyone | How Praxis works — Restate-powered core, modular drivers, design tradeoffs |
| [Codebase](docs/CODEBASE.md) | Contributors | Directory map, binaries, key files, entry points for common tasks |
| [Glossary](docs/GLOSSARY.md) | Everyone | A–Z definitions of Praxis terms |
| [Drivers](docs/DRIVERS.md) | Contributors | Driver model, contract, state management, reconciliation, building new drivers |
| [Orchestrator](docs/ORCHESTRATOR.md) | Contributors | Deployment workflows, DAG scheduling, state lifecycle, delete flow |
| [Templates](docs/TEMPLATES.md) | Platform Engineers | CUE template system, expression evaluation, registry, policy enforcement, data sources |
| [Auth & Workspaces](docs/AUTH.md) | Everyone | Credential management, workspace isolation, account selection |
| [CLI Reference](docs/CLI.md) | Users | All commands, output formats, exit codes, timeouts |
| [API Reference](docs/API.md) | Integrators / Agents | The HTTP API — every operation as a Restate ingress call, OpenAPI spec |
| [Operator Guide](docs/OPERATORS.md) | Operators | Deployment, configuration, registration, monitoring, troubleshooting |
| [Error Handling](docs/ERRORS.md) | Contributors | Error classification, status codes, error codes |
| [Events](docs/EVENTS.md) | Contributors | CloudEvents pipeline, event types, webhook sinks, retention |
| [Developer Guide](docs/DEVELOPERS.md) | Contributors | Building, testing, project structure, contributing |

---

## Contributing

Praxis is Apache 2.0 licensed. See [LICENSE](LICENSE).

If you are interested in becoming a contributor, contact me via email.

See [docs/DEVELOPERS.md](docs/DEVELOPERS.md) for building, testing.

## License

Licensed under the Apache License, Version 2.0.
