---
title: Security model
description: Credentials, ingress trust, secrets, and lifecycle protections in Praxis.
sidebar:
  order: 4
---

Praxis treats its ingress boundary as trusted operator access. Protect Restate ingress and administration endpoints with the network and identity controls appropriate for your environment.

## AWS credentials

Credential configurations are named aliases. The first successful STS
resolution binds each alias permanently to its 12-digit AWS account ID, and
resource identities use that ID rather than the mutable alias. Drivers request
credentials at provider-call time through the Auth Service. Prefer workload
identity or role assumption for real AWS environments so long-lived access
keys are not stored in templates or deployment specifications.

## Template secrets

Templates can reference values through the supported SSM secret protocol. Secret material should not be committed to CUE files, variables files, or example plans.

## Plan review

Saved plans can be reviewed separately from application. They require a
32-byte-or-longer HMAC key shared by CLI and Core. Core verifies the signature,
age, source, schemas, dependency graph, resource identities, and current
policies before use. The HMAC is not encryption, so saved plan files and
Restate storage must be protected as sensitive data. Protected workspaces can
suspend deployments at a durable approval gate.

## Destructive operations

Use `lifecycle.preventDestroy` for resources whose deletion needs explicit template change. Replacement remains a destructive operation and requires explicit command policy when an immutable field changes.

## Events and outputs

Treat event sinks, stored outputs, CLI JSON, and Restate state as operational data. Avoid exposing provider secrets as resource outputs. Restrict sink destinations and protect the complete Restate recovery set: metadata,
logs, partition store, effective configuration, and the data directory. S3
partition snapshots alone are not a complete backup.

:::tip[Full reference]
For credential sources and account boundaries, see [Accounts and authentication](https://github.com/shirvan/praxis/blob/main/docs/AUTH.md). For production hardening and operational controls, see the [operator guide](https://github.com/shirvan/praxis/blob/main/docs/OPERATORS.md).
:::
