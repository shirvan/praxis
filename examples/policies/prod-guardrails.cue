// prod-guardrails.cue — Production environment guardrails.
//
// Restricts production workloads to approved configurations:
//   - EC2 monitoring must be enabled
//   - S3 buckets must be private with versioning enabled
//   - VPCs must have DNS support for service discovery
//   - Every production resource receives preventDestroy protection
//
// Suggested scope: template. Attach it to a registered template that declares
// variables.environment. Praxis has no account- or workspace-scoped policy;
// this explicit variable is the policy's source of environment context.
// See examples/policies/README.md for registration.

// The default keeps the standalone policy concrete enough to compile. A named
// template's evaluated variable value overrides it during unification.
variables: environment: *"dev" | "staging" | "prod"

if variables.environment == "prod" {
	resources: [_]: {
		kind: string
		lifecycle: preventDestroy: true
		if kind == "EC2Instance" {
			spec: monitoring: true
		}
		if kind == "S3Bucket" {
			spec: {
				acl:        "private"
				versioning: true
			}
		}
		if kind == "VPC" {
			spec: {
				enableDnsSupport:   true
				enableDnsHostnames: true
			}
		}
	}
}
