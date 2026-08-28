// network-hardening.cue — Network security hardening policy.
//
// Prevents common networking misconfigurations:
//   - Security groups must not allow SSH (22) from 0.0.0.0/0
//   - S3 buckets must never be public-read
//   - VPCs must enable DNS support
//
// Suggested scope: global. See examples/policies/README.md for registration.

resources: [_]: {
	kind: string
	if kind == "S3Bucket" {
		spec: acl: "private"
	}
	if kind == "VPC" {
		spec: enableDnsSupport: true
	}
	if kind == "SecurityGroup" {
		// The open-list element constraint checks every ingress rule. Public
		// HTTPS remains valid; only rules whose port range includes 22 are gated.
		spec: ingressRules: [...{
			protocol: string
			fromPort: int
			toPort:   int
			if protocol == "-1" || (protocol == "tcp" && fromPort <= 22 && toPort >= 22) {
				cidrBlock: !="0.0.0.0/0"
			}
		}]
	}
}
