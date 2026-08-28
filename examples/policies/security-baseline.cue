// security-baseline.cue — Encryption baseline for persistent data.
//
// Enforces organization-wide encryption requirements across all templates:
//   - S3 buckets must have encryption enabled
//   - EC2 root volumes must be encrypted
//   - Standalone EBS volumes must be encrypted
//   - RDS instances and Aurora clusters must use storage encryption
//
// Suggested scope: global. See examples/policies/README.md for registration.

resources: [_]: {
	kind: string
	if kind == "S3Bucket" {
		spec: encryption: enabled: true
	}
	if kind == "EC2Instance" {
		// Optional preserves the provider default when rootVolume is omitted,
		// while rejecting an explicitly unencrypted root volume.
		spec: rootVolume?: encrypted: true
	}
	if kind == "EBSVolume" {
		spec: encrypted: true
	}
	if kind == "RDSInstance" {
		spec: storageEncrypted: true
	}
	if kind == "AuroraCluster" {
		spec: storageEncrypted: true
	}
}
