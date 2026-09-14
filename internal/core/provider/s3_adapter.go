// S3Bucket provider adapter — descriptor for the GenericAdapter.
//
// Key scope: global (bucket names are globally unique).
// Key parts: bucket name alone.
// Buckets are globally unique so the key is just the bucket name with no
// region prefix.
package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers/s3"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

// S3Adapter is the descriptor-driven adapter for S3Bucket. The generic
// adapter owns plan and data-source lookup execution.
type S3Adapter struct {
	*GenericAdapter[s3.S3BucketSpec, s3.S3BucketOutputs, s3.ObservedState]
}

func s3Descriptor() GenericDescriptor[s3.S3BucketSpec, s3.S3BucketOutputs, s3.ObservedState] {
	return GenericDescriptor[s3.S3BucketSpec, s3.S3BucketOutputs, s3.ObservedState]{
		Kind:  s3.ServiceName,
		Scope: KeyScopeGlobal,

		RegionFromSpec: func(spec s3.S3BucketSpec) string { return spec.Region },

		DecodeSpec: func(rawSpec json.RawMessage, metadataName string) (s3.S3BucketSpec, error) {
			var spec struct {
				Region     string            `json:"region"`
				Versioning bool              `json:"versioning"`
				ACL        string            `json:"acl"`
				Encryption s3.EncryptionSpec `json:"encryption"`
				Tags       map[string]string `json:"tags"`
			}
			if err := json.Unmarshal(rawSpec, &spec); err != nil {
				return s3.S3BucketSpec{}, fmt.Errorf("decode S3Bucket spec: %w", err)
			}
			name := strings.TrimSpace(metadataName)
			if name == "" {
				return s3.S3BucketSpec{}, fmt.Errorf("S3Bucket metadata.name is required")
			}
			if strings.TrimSpace(spec.Region) == "" {
				return s3.S3BucketSpec{}, fmt.Errorf("S3Bucket spec.region is required")
			}
			return s3.S3BucketSpec{
				BucketName: name,
				Account:    "",
				Region:     spec.Region,
				Versioning: spec.Versioning,
				Encryption: spec.Encryption,
				ACL:        spec.ACL,
				Tags:       spec.Tags,
			}, nil
		},

		KeyFromSpec: func(spec s3.S3BucketSpec, _ string) (string, error) {
			if err := ValidateKeyPart("bucket name", spec.BucketName); err != nil {
				return "", err
			}
			return spec.BucketName, nil
		},

		ImportKey: func(_, resourceID string) (string, error) {
			if err := ValidateKeyPart("resource ID", resourceID); err != nil {
				return "", err
			}
			return resourceID, nil
		},

		PrepareSpec: func(spec s3.S3BucketSpec, _ string, account string) s3.S3BucketSpec {
			spec.Account = account
			return spec
		},

		NormalizeOutputs: func(out s3.S3BucketOutputs) map[string]any {
			return map[string]any{
				"arn":        out.ARN,
				"bucketName": out.BucketName,
				"region":     out.Region,
				"domainName": out.DomainName,
			}
		},

		PlanIdentity: storedPlanIdentity[s3.S3BucketSpec](func(out s3.S3BucketOutputs) string { return out.BucketName }),

		NewPlanProbe: func(cfg aws.Config) PlanProbeFunc[s3.S3BucketSpec, s3.S3BucketOutputs, s3.ObservedState] {
			return s3Probe(s3.NewS3API(awsclient.NewS3Client(cfg)))
		},
		NewLookupProbe: func(cfg aws.Config) LookupProbeFunc[s3.S3BucketOutputs] {
			return s3LookupProbe(s3.NewS3API(awsclient.NewS3Client(cfg)))
		},

		DiffFields: func(desired s3.S3BucketSpec, observed s3.ObservedState, _ s3.S3BucketOutputs) []types.FieldDiff {
			return s3.ComputeFieldDiffs(desired, observed)
		},
	}
}

// s3Probe adapts the driver API to the generic plan probe shape.
func s3Probe(api s3.S3API) PlanProbeFunc[s3.S3BucketSpec, s3.S3BucketOutputs, s3.ObservedState] {
	return func(runCtx restate.RunContext, input PlanProbeInput[s3.S3BucketSpec, s3.S3BucketOutputs]) (s3.ObservedState, bool, error) {
		bucketName := input.Identity
		obs, err := api.DescribeBucket(runCtx, bucketName)
		if err != nil {
			if s3.IsNotFound(err) {
				return s3.ObservedState{}, false, nil
			}
			return s3.ObservedState{}, false, err
		}
		return obs, true, nil
	}
}

func s3LookupProbe(api s3.S3API) LookupProbeFunc[s3.S3BucketOutputs] {
	return func(ctx restate.RunContext, filter LookupFilter) (s3.S3BucketOutputs, bool, error) {
		observed, err := lookupS3Bucket(ctx, api, filter)
		if err != nil {
			if isLookupNotFound(err, s3.IsNotFound) {
				return s3.S3BucketOutputs{}, false, nil
			}
			return s3.S3BucketOutputs{}, false, err
		}
		if !matchesS3Filter(observed, filter) {
			return s3.S3BucketOutputs{}, false, nil
		}
		return s3.S3BucketOutputs{
			ARN:        fmt.Sprintf("arn:aws:s3:::%s", observed.BucketName),
			BucketName: observed.BucketName,
			Region:     observed.Region,
			DomainName: bucketDomainName(observed.BucketName, observed.Region),
		}, true, nil
	}
}

// NewS3AdapterWithAuth builds the production adapter; plan-time credentials
// are resolved through the Auth Service. The apiFactory closure creates a real
// AWS API client from the resolved aws.Config for Observe/Lookup calls.
func NewS3AdapterWithAuth(auth authservice.AuthClient) *S3Adapter {
	return &S3Adapter{
		GenericAdapter: NewGenericAdapter(s3Descriptor(), auth),
	}
}

// NewS3AdapterWithAPI injects a fixed S3 planning API used for both the plan
// probe and the Observe/Lookup paths. This is primarily useful in tests.
func NewS3AdapterWithAPI(api s3.S3API) *S3Adapter {
	return &S3Adapter{
		GenericAdapter: NewGenericAdapterWithProbes(s3Descriptor(), s3Probe(api), s3LookupProbe(api)),
	}
}

// DefaultTimeouts provides a longer delete timeout for bucket deletion.
func (a *S3Adapter) DefaultTimeouts() types.ResourceTimeouts {
	return types.ResourceTimeouts{Delete: "10m"}
}

func lookupS3Bucket(ctx restate.RunContext, api s3.S3API, filter LookupFilter) (s3.ObservedState, error) {
	name := strings.TrimSpace(filter.ID)
	if name == "" {
		name = strings.TrimSpace(filter.Name)
	}
	if name == "" && len(filter.Tag) > 0 {
		resolved, err := api.FindByTags(ctx, filter.Tag)
		if err != nil {
			return s3.ObservedState{}, err
		}
		name = strings.TrimSpace(resolved)
	}
	if name == "" {
		return s3.ObservedState{}, fmt.Errorf("not found")
	}
	return api.DescribeBucket(ctx, name)
}

func matchesS3Filter(observed s3.ObservedState, filter LookupFilter) bool {
	if strings.TrimSpace(filter.ID) != "" && observed.BucketName != strings.TrimSpace(filter.ID) {
		return false
	}
	if strings.TrimSpace(filter.Name) != "" && observed.BucketName != strings.TrimSpace(filter.Name) {
		return false
	}
	for key, value := range filter.Tag {
		if observed.Tags[key] != value {
			return false
		}
	}
	return true
}

func bucketDomainName(name, region string) string {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(region) == "" {
		return ""
	}
	return fmt.Sprintf("%s.s3.%s.amazonaws.com", name, region)
}
