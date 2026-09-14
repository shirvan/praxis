package template

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type policyExampleScenario struct {
	name         string
	template     string
	variables    map[string]any
	violation    bool
	pathContains string
}

type policyExampleCase struct {
	name      string
	path      string
	scenarios []policyExampleScenario
}

func policyExampleCases() []policyExampleCase {
	return []policyExampleCase{
		{
			name: "security-baseline",
			path: "examples/policies/security-baseline.cue",
			scenarios: []policyExampleScenario{
				{name: "encrypted-storage-passes", template: encryptedStorageTemplate(true)},
				{name: "public-bucket-encryption-disabled", template: s3Template("bucket", "assets", `encryption: enabled: false`), violation: true, pathContains: "encryption.enabled"},
				{name: "ec2-root-volume-unencrypted", template: ec2Template("server", "web", `rootVolume: {sizeGiB: 20, volumeType: "gp3", encrypted: false}`), violation: true, pathContains: "rootVolume.encrypted"},
				{name: "ebs-volume-unencrypted", template: ebsTemplate("data", "data", `sizeGiB: 100, volumeType: "gp3", encrypted: false`), violation: true, pathContains: "encrypted"},
				{name: "rds-storage-unencrypted", template: rdsTemplate(false), violation: true, pathContains: "storageEncrypted"},
				{name: "aurora-storage-unencrypted", template: auroraTemplate(false), violation: true, pathContains: "storageEncrypted"},
			},
		},
		{
			name: "network-hardening",
			path: "examples/policies/network-hardening.cue",
			scenarios: []policyExampleScenario{
				{name: "private-bucket-dns-and-private-ssh-pass", template: networkTemplate("private", true, "10.0.0.0/8")},
				{name: "public-bucket-rejected", template: s3Template("website", "website-assets", `acl: "public-read"`), violation: true, pathContains: "acl"},
				{name: "vpc-without-dns-rejected", template: vpcTemplate(false, false), violation: true, pathContains: "enableDnsSupport"},
				{name: "public-ssh-rejected", template: securityGroupTemplate("tcp", 22, 22, "0.0.0.0/0"), violation: true, pathContains: "cidrBlock"},
				{name: "public-all-traffic-rejected", template: securityGroupTemplate("-1", 0, 0, "0.0.0.0/0"), violation: true, pathContains: "cidrBlock"},
			},
		},
		{
			name: "cost-controls",
			path: "examples/policies/cost-controls.cue",
			scenarios: []policyExampleScenario{
				{name: "approved-compute-and-storage-pass", template: costTemplate("t3.large", 500, "gp3", 500, "gp2")},
				{name: "unapproved-instance-type", template: costTemplate("m5.4xlarge", 100, "gp3", 100, "gp3"), violation: true, pathContains: "instanceType"},
				{name: "oversized-root-volume", template: costTemplate("t3.small", 501, "gp3", 100, "gp3"), violation: true, pathContains: "sizeGiB"},
				{name: "provisioned-iops-root-volume", template: costTemplate("t3.small", 100, "io2", 100, "gp3"), violation: true, pathContains: "volumeType"},
				{name: "oversized-standalone-volume", template: costTemplate("t3.small", 100, "gp3", 501, "gp3"), violation: true, pathContains: "sizeGiB"},
				{name: "provisioned-iops-standalone-volume", template: costTemplate("t3.small", 100, "gp3", 100, "io2"), violation: true, pathContains: "volumeType"},
			},
		},
		{
			name: "approved-regions",
			path: "examples/policies/approved-regions.cue",
			scenarios: []policyExampleScenario{
				{name: "approved-region-and-global-kind-pass", template: approvedRegionTemplate("us-west-2")},
				{name: "unapproved-region-rejected", template: s3InRegionTemplate("eu-central-1"), violation: true, pathContains: "region"},
			},
		},
		{
			name: "naming-convention",
			path: "examples/policies/naming-convention.cue",
			scenarios: []policyExampleScenario{
				{name: "environment-suffix-passes", template: s3Template("bucket", "assets-prod", "")},
				{name: "missing-environment-suffix", template: s3Template("bucket", "assets", ""), violation: true, pathContains: "metadata.name"},
				{name: "uppercase-name-rejected", template: s3Template("bucket", "Assets-prod", ""), violation: true, pathContains: "metadata.name"},
			},
		},
		{
			name: "required-tags",
			path: "examples/policies/required-tags.cue",
			scenarios: []policyExampleScenario{
				{name: "complete-tags-pass", template: taggedBucketTemplate(`owner: "platform", environment: "prod", costCenter: "CC-1042"`)},
				{name: "missing-owner-rejected", template: taggedBucketTemplate(`environment: "prod", costCenter: "CC-1042"`), violation: true, pathContains: "tags.owner"},
				{name: "invalid-environment-rejected", template: taggedBucketTemplate(`owner: "platform", environment: "production", costCenter: "CC-1042"`), violation: true, pathContains: "tags.environment"},
				{name: "invalid-cost-center-rejected", template: taggedBucketTemplate(`owner: "platform", environment: "prod", costCenter: "platform"`), violation: true, pathContains: "tags.costCenter"},
				{name: "non-taggable-kind-rejected", template: dashboardTemplate(), violation: true, pathContains: "spec.tags"},
			},
		},
		{
			name: "prod-guardrails",
			path: "examples/policies/prod-guardrails.cue",
			scenarios: []policyExampleScenario{
				{name: "production-compliant", template: productionTemplate(true, "private", true, true), variables: map[string]any{"environment": "prod"}},
				{name: "development-is-not-constrained", template: productionTemplate(false, "public-read", false, false), variables: map[string]any{"environment": "dev"}},
				{name: "production-monitoring-disabled", template: productionTemplate(false, "private", true, true), variables: map[string]any{"environment": "prod"}, violation: true, pathContains: "monitoring"},
				{name: "production-public-bucket", template: productionTemplate(true, "public-read", true, true), variables: map[string]any{"environment": "prod"}, violation: true, pathContains: "acl"},
				{name: "production-versioning-disabled", template: productionTemplate(true, "private", false, true), variables: map[string]any{"environment": "prod"}, violation: true, pathContains: "versioning"},
				{name: "production-dns-hostnames-disabled", template: productionTemplate(true, "private", true, false), variables: map[string]any{"environment": "prod"}, violation: true, pathContains: "enableDnsHostnames"},
			},
		},
		{
			name: "template-capacity",
			path: "examples/policies/template-capacity.cue",
			scenarios: []policyExampleScenario{
				{name: "bounded-capacity-passes", template: capacityTemplate(), variables: map[string]any{"instanceCount": 3, "instanceType": "t3.medium"}},
				{name: "too-few-instances-rejected", template: capacityTemplate(), variables: map[string]any{"instanceCount": 1, "instanceType": "t3.medium"}, violation: true},
				{name: "unapproved-instance-type-rejected", template: capacityTemplate(), variables: map[string]any{"instanceCount": 3, "instanceType": "m5.large"}, violation: true, pathContains: "instanceType"},
			},
		},
	}
}

func TestPolicyExampleCasesCoverEveryPolicyFile(t *testing.T) {
	root := repositoryRoot(t)
	files, err := filepath.Glob(filepath.Join(root, "examples", "policies", "*.cue"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	covered := make(map[string]bool, len(policyExampleCases()))
	for _, tc := range policyExampleCases() {
		assert.False(t, covered[tc.path], "duplicate policy example case for %s", tc.path)
		covered[tc.path] = true
	}

	for _, file := range files {
		rel, err := filepath.Rel(root, file)
		require.NoError(t, err)
		rel = filepath.ToSlash(rel)
		assert.True(t, covered[rel], "%s has no pass/fail policy scenarios", rel)
		delete(covered, rel)
	}
	assert.Empty(t, covered, "policy cases reference files that do not exist")
}

func TestPolicyExamplesPassAndRejectDocumentedScenarios(t *testing.T) {
	root := repositoryRoot(t)
	eng := NewEngine(filepath.Join(root, "schemas", "aws"))

	for _, tc := range policyExampleCases() {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := os.ReadFile(filepath.Join(root, tc.path))
			require.NoError(t, err)

			for _, scenario := range tc.scenarios {
				t.Run(scenario.name, func(t *testing.T) {
					result, err := eng.EvaluateBytesWithPolicies([]byte(scenario.template), []PolicySource{{Name: tc.name, Source: policy}}, scenario.variables)
					if !scenario.violation {
						require.NoError(t, err)
						assert.NotEmpty(t, result.Resources)
						return
					}

					require.Error(t, err)
					var templateErrs TemplateErrors
					require.ErrorAs(t, err, &templateErrs)
					assertPolicyViolation(t, templateErrs, tc.name, scenario.pathContains)
				})
			}
		})
	}
}

func TestPolicyExampleProdGuardrailsAddsLifecycleProtection(t *testing.T) {
	root := repositoryRoot(t)
	policy, err := os.ReadFile(filepath.Join(root, "examples", "policies", "prod-guardrails.cue"))
	require.NoError(t, err)

	eng := NewEngine(filepath.Join(root, "schemas", "aws"))
	result, err := eng.EvaluateBytesWithPolicies(
		[]byte(productionTemplate(true, "private", true, true)),
		[]PolicySource{{Name: "prod-guardrails", Source: policy}},
		map[string]any{"environment": "prod"},
	)
	require.NoError(t, err)

	for name, raw := range result.Resources {
		var resource struct {
			Lifecycle struct {
				PreventDestroy bool `json:"preventDestroy"`
			} `json:"lifecycle"`
		}
		require.NoError(t, json.Unmarshal(raw, &resource), name)
		assert.True(t, resource.Lifecycle.PreventDestroy, "%s should receive production delete protection", name)
	}
}

func assertPolicyViolation(t *testing.T, errs TemplateErrors, policyName, pathContains string) {
	t.Helper()
	foundPolicy := false
	foundPath := pathContains == ""
	for _, item := range errs {
		if item.Kind == ErrPolicyViolation && strings.Contains(item.PolicyName, policyName) {
			foundPolicy = true
			if strings.Contains(item.Path, pathContains) {
				foundPath = true
			}
		}
	}
	assert.True(t, foundPolicy, "expected a violation attributed to %q; got: %v", policyName, errs)
	assert.True(t, foundPath, "expected violation path containing %q; got: %v", pathContains, errs)
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	return root
}

func s3Template(key, name, extra string) string {
	return `resources: ` + key + `: {
	kind: "S3Bucket"
	metadata: {name: "` + name + `", labels: {}}
	spec: {region: "us-east-1", tags: {}, ` + extra + `}
}`
}

func s3InRegionTemplate(region string) string {
	return `resources: bucket: {
	kind: "S3Bucket"
	metadata: {name: "assets", labels: {}}
	spec: {region: "` + region + `", tags: {}}
}`
}

func ec2Template(key, name, extra string) string {
	return `resources: ` + key + `: {
	kind: "EC2Instance"
	metadata: {name: "` + name + `", labels: {}}
	spec: {
		region: "us-east-1"
		imageId: "ami-0885b1f6bd170450c"
		instanceType: "t3.small"
		subnetId: "subnet-abc123"
		tags: {}
		` + extra + `
	}
}`
}

func ebsTemplate(key, name, extra string) string {
	return `resources: ` + key + `: {
	kind: "EBSVolume"
	metadata: {name: "` + name + `", labels: {}}
	spec: {region: "us-east-1", availabilityZone: "us-east-1a", tags: {}, ` + extra + `}
}`
}

func rdsTemplate(encrypted bool) string {
	return `resources: database: {
	kind: "RDSInstance"
	metadata: {name: "orders-db", labels: {}}
	spec: {
		region: "us-east-1"
		engine: "postgres"
		engineVersion: "16.1"
		instanceClass: "db.t3.small"
		storageType: "gp3"
		storageEncrypted: ` + boolString(encrypted) + `
		tags: {}
	}
}`
}

func auroraTemplate(encrypted bool) string {
	return `resources: database: {
	kind: "AuroraCluster"
	metadata: {name: "orders-cluster", labels: {}}
	spec: {
		region: "us-east-1"
		engine: "aurora-postgresql"
		engineVersion: "16.1"
		masterUsername: "admin"
		masterUserPassword: "example-only"
		storageEncrypted: ` + boolString(encrypted) + `
		tags: {}
	}
}`
}

func encryptedStorageTemplate(encrypted bool) string {
	return `resources: {
	bucket: {
		kind: "S3Bucket"
		metadata: {name: "assets", labels: {}}
		spec: {region: "us-east-1", encryption: enabled: ` + boolString(encrypted) + `, tags: {}}
	}
	server: {
		kind: "EC2Instance"
		metadata: {name: "web", labels: {}}
		spec: {
			region: "us-east-1", imageId: "ami-0885b1f6bd170450c", instanceType: "t3.small"
			subnetId: "subnet-abc123", rootVolume: {sizeGiB: 20, volumeType: "gp3", encrypted: ` + boolString(encrypted) + `}, tags: {}
		}
	}
	volume: {
		kind: "EBSVolume"
		metadata: {name: "data", labels: {}}
		spec: {region: "us-east-1", availabilityZone: "us-east-1a", sizeGiB: 100, volumeType: "gp3", encrypted: ` + boolString(encrypted) + `, tags: {}}
	}
	database: {
		kind: "RDSInstance"
		metadata: {name: "orders-db", labels: {}}
		spec: {region: "us-east-1", engine: "postgres", engineVersion: "16.1", instanceClass: "db.t3.small", storageType: "gp3", storageEncrypted: ` + boolString(encrypted) + `, tags: {}}
	}
	cluster: {
		kind: "AuroraCluster"
		metadata: {name: "orders-cluster", labels: {}}
		spec: {region: "us-east-1", engine: "aurora-postgresql", engineVersion: "16.1", masterUsername: "admin", masterUserPassword: "example-only", storageEncrypted: ` + boolString(encrypted) + `, tags: {}}
	}
}`
}

func networkTemplate(acl string, dns bool, sshCIDR string) string {
	return `resources: {
	bucket: {
		kind: "S3Bucket"
		metadata: {name: "assets", labels: {}}
		spec: {region: "us-east-1", acl: "` + acl + `", tags: {}}
	}
	network: {
		kind: "VPC"
		metadata: {name: "main", labels: {}}
		spec: {region: "us-east-1", cidrBlock: "10.0.0.0/16", enableDnsSupport: ` + boolString(dns) + `, tags: {}}
	}
	access: {
		kind: "SecurityGroup"
		metadata: {name: "access", labels: {}}
		spec: {
			region: "us-east-1", groupName: "access", description: "restricted access", vpcId: "vpc-abc123", tags: {}
			ingressRules: [
				{protocol: "tcp", fromPort: 22, toPort: 22, cidrBlock: "` + sshCIDR + `"},
				{protocol: "tcp", fromPort: 443, toPort: 443, cidrBlock: "0.0.0.0/0"},
			]
		}
	}
}`
}

func vpcTemplate(dnsSupport, dnsHostnames bool) string {
	return `resources: network: {
	kind: "VPC"
	metadata: {name: "main", labels: {}}
	spec: {
		region: "us-east-1", cidrBlock: "10.0.0.0/16"
		enableDnsSupport: ` + boolString(dnsSupport) + `
		enableDnsHostnames: ` + boolString(dnsHostnames) + `
		tags: {}
	}
}`
}

func securityGroupTemplate(protocol string, fromPort, toPort int, cidr string) string {
	return `resources: access: {
	kind: "SecurityGroup"
	metadata: {name: "access", labels: {}}
	spec: {
		region: "us-east-1", groupName: "access", description: "restricted access", vpcId: "vpc-abc123", tags: {}
		ingressRules: [{protocol: "` + protocol + `", fromPort: ` + intString(fromPort) + `, toPort: ` + intString(toPort) + `, cidrBlock: "` + cidr + `"}]
	}
}`
}

func costTemplate(instanceType string, rootSize int, rootType string, volumeSize int, volumeType string) string {
	return `resources: {
	server: {
		kind: "EC2Instance"
		metadata: {name: "web", labels: {}}
		spec: {
			region: "us-east-1", imageId: "ami-0885b1f6bd170450c", subnetId: "subnet-abc123", tags: {}
			instanceType: "` + instanceType + `"
			rootVolume: {sizeGiB: ` + intString(rootSize) + `, volumeType: "` + rootType + `", encrypted: true}
		}
	}
	volume: {
		kind: "EBSVolume"
		metadata: {name: "data", labels: {}}
		spec: {
			region: "us-east-1", availabilityZone: "us-east-1a", encrypted: true, tags: {}
			sizeGiB: ` + intString(volumeSize) + `
			volumeType: "` + volumeType + `"
		}
	}
}`
}

func approvedRegionTemplate(region string) string {
	return `resources: {
	bucket: {
		kind: "S3Bucket"
		metadata: {name: "assets", labels: {}}
		spec: {region: "` + region + `", tags: {}}
	}
	group: {
		kind: "IAMGroup"
		metadata: {name: "developers", labels: {}}
		spec: {inlinePolicies: {}}
	}
}`
}

func taggedBucketTemplate(tags string) string {
	return `resources: bucket: {
	kind: "S3Bucket"
	metadata: {name: "assets", labels: {}}
	spec: {region: "us-east-1", tags: {` + tags + `}}
}`
}

func dashboardTemplate() string {
	return `resources: dashboard: {
	kind: "Dashboard"
	metadata: {name: "operations", labels: {}}
	spec: {region: "us-east-1", dashboardBody: "{}"}
}`
}

func productionTemplate(monitoring bool, acl string, versioning, dnsHostnames bool) string {
	return `variables: environment: "dev" | "staging" | "prod"
resources: {
	server: {
		kind: "EC2Instance"
		metadata: {name: "web", labels: {}}
		spec: {
			region: "us-east-1", imageId: "ami-0885b1f6bd170450c", instanceType: "t3.small"
			subnetId: "subnet-abc123", monitoring: ` + boolString(monitoring) + `, tags: {}
		}
	}
	bucket: {
		kind: "S3Bucket"
		metadata: {name: "assets", labels: {}}
		spec: {region: "us-east-1", acl: "` + acl + `", versioning: ` + boolString(versioning) + `, tags: {}}
	}
	network: {
		kind: "VPC"
		metadata: {name: "main", labels: {}}
		spec: {
			region: "us-east-1", cidrBlock: "10.0.0.0/16", enableDnsSupport: true
			enableDnsHostnames: ` + boolString(dnsHostnames) + `, tags: {}
		}
	}
}`
}

func capacityTemplate() string {
	return `variables: {
	instanceCount: int
	instanceType: string
}
resources: server: {
	kind: "EC2Instance"
	metadata: {name: "web", labels: requestedCount: "\(variables.instanceCount)"}
	spec: {
		region: "us-east-1", imageId: "ami-0885b1f6bd170450c", subnetId: "subnet-abc123", tags: {}
		instanceType: variables.instanceType
	}
}`
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func intString(value int) string {
	return strconv.Itoa(value)
}
