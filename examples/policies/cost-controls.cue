// cost-controls.cue — Cost control policy.
//
// Prevents expensive resource configurations:
//   - EC2 instances restricted to approved types
//   - EC2 root volumes and standalone EBS volumes capped at 500 GiB
//   - Root and standalone volumes restricted to gp2/gp3
//
// Suggested scope: global when these limits are universal; otherwise attach
// it to selected registered templates. See examples/policies/README.md.

resources: [_]: {
	kind: string
	if kind == "EC2Instance" {
		spec: {
			instanceType: "t3.micro" | "t3.small" | "t3.medium" | "t3.large" | "t3.xlarge"
			rootVolume?: {
				sizeGiB:    <=500
				volumeType: "gp2" | "gp3"
			}
		}
	}
	if kind == "EBSVolume" {
		spec: {
			sizeGiB:    <=500
			volumeType: "gp2" | "gp3"
		}
	}
}
