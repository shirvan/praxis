# Policy examples

These files are CUE constraints for the Praxis policy engine. They are examples,
not active configuration: cloning the repository or deploying Praxis does not
register them automatically.

## Coverage matrix

| Example | Suggested scope | Pattern demonstrated |
|---------|-----------------|----------------------|
| `security-baseline.cue` | Global | Conditional constraints by resource kind |
| `network-hardening.cue` | Global | Safe defaults plus per-item list constraints |
| `cost-controls.cue` | Global or template | Allowlists and numeric upper bounds |
| `approved-regions.cue` | Global | Optional-field constraint that skips global AWS kinds |
| `naming-convention.cue` | Global | Regular-expression naming standard |
| `required-tags.cue` | Template | Required cloud tags for templates containing only taggable kinds |
| `prod-guardrails.cue` | Template | Environment-conditional rules and lifecycle protection |
| `template-capacity.cue` | Template | Bounds on template input variables |

Global policies apply to every inline and registered template evaluation in a
Praxis installation. Template policies apply only when the named registered
template is evaluated. There is no deployment, workspace, or AWS-account policy
scope in the alpha contract, and policy changes are not retroactive to running
deployments.

## Register through the HTTP API

The current CLI does not expose policy-management commands. Use the public
`PraxisCommandService` handlers instead. This example uses `jq --rawfile` so the
CUE source is encoded safely as a JSON string:

```bash
jq -n --rawfile source examples/policies/security-baseline.cue \
  '{name: "security-baseline", scope: "global", source: $source,
    description: "Encryption baseline for persistent data"}' |
curl -sS -X POST http://localhost:8080/PraxisCommandService/AddPolicy \
  -H 'content-type: application/json' --data-binary @-
```

For a template-scoped policy, include both the scope and registered template
name:

```bash
jq -n --rawfile source examples/policies/prod-guardrails.cue \
  '{name: "prod-guardrails", scope: "template", templateName: "my-app",
    source: $source, description: "Production guardrails for my-app"}' |
curl -sS -X POST http://localhost:8080/PraxisCommandService/AddPolicy \
  -H 'content-type: application/json' --data-binary @-
```

Global policies can also be seeded by setting `PRAXIS_POLICY_DIR` before Praxis
Core starts. Every `.cue` file directly in that directory is registered as a
global policy; this mechanism cannot create template-scoped policies.

## Validate the behavior

Policy enforcement happens during template evaluation, before cloud changes.
Run the template-engine tests to exercise a compliant and violating scenario
for every file in this directory:

```bash
go test ./internal/core/template -run PolicyExample -count=1
```

When adding a policy, add its pass/fail scenarios to the policy example table in
`internal/core/template/policy_examples_test.go`. The coverage test fails if a
`.cue` file is present here without a corresponding case.
