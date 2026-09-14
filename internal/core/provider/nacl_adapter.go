// NetworkACL provider adapter — descriptor for the GenericAdapter.
//
// Key scope: custom (VPC-scoped).
// Key parts: VPC ID + ACL name.
// Network ACLs are scoped to a VPC, so the key combines the VPC ID and ACL name.
package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers/nacl"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

// NetworkACLAdapter is the descriptor-driven adapter for NetworkACL.
type NetworkACLAdapter = GenericAdapter[nacl.NetworkACLSpec, nacl.NetworkACLOutputs, nacl.ObservedState]

func naclDescriptor() GenericDescriptor[nacl.NetworkACLSpec, nacl.NetworkACLOutputs, nacl.ObservedState] {
	return GenericDescriptor[nacl.NetworkACLSpec, nacl.NetworkACLOutputs, nacl.ObservedState]{
		Kind:  nacl.ServiceName,
		Scope: KeyScopeCustom,

		RegionFromSpec: func(spec nacl.NetworkACLSpec) string { return spec.Region },

		DecodeSpec: func(spec json.RawMessage, metadataName string) (nacl.NetworkACLSpec, error) {
			var parsed nacl.NetworkACLSpec
			if err := json.Unmarshal(spec, &parsed); err != nil {
				return nacl.NetworkACLSpec{}, fmt.Errorf("decode NetworkACL spec: %w", err)
			}
			name := strings.TrimSpace(metadataName)
			if name == "" {
				return nacl.NetworkACLSpec{}, fmt.Errorf("NetworkACL metadata.name is required")
			}
			if strings.TrimSpace(parsed.Region) == "" {
				return nacl.NetworkACLSpec{}, fmt.Errorf("NetworkACL spec.region is required")
			}
			if strings.TrimSpace(parsed.VpcId) == "" {
				return nacl.NetworkACLSpec{}, fmt.Errorf("NetworkACL spec.vpcId is required")
			}
			if parsed.Tags == nil {
				parsed.Tags = make(map[string]string)
			}
			if parsed.Tags["Name"] == "" {
				parsed.Tags["Name"] = name
			}
			parsed.Account = ""
			return parsed, nil
		},

		KeyFromSpec: func(spec nacl.NetworkACLSpec, metadataName string) (string, error) {
			if err := ValidateKeyPart("VPC ID", spec.VpcId); err != nil {
				return "", err
			}
			name := strings.TrimSpace(metadataName)
			if err := ValidateKeyPart("network ACL name", name); err != nil {
				return "", err
			}
			return JoinKey(spec.VpcId, name), nil
		},

		ImportKey: func(region, resourceID string) (string, error) {
			if err := ValidateKeyPart("region", region); err != nil {
				return "", err
			}
			if err := ValidateKeyPart("resource ID", resourceID); err != nil {
				return "", err
			}
			return JoinKey(region, resourceID), nil
		},

		PrepareSpec: func(spec nacl.NetworkACLSpec, key, account string) nacl.NetworkACLSpec {
			spec.Account = account
			spec.ManagedKey = key
			return spec
		},

		NormalizeOutputs: func(out nacl.NetworkACLOutputs) map[string]any {
			return map[string]any{
				"networkAclId": out.NetworkAclId,
				"vpcId":        out.VpcId,
				"isDefault":    out.IsDefault,
				"ingressRules": out.IngressRules,
				"egressRules":  out.EgressRules,
				"associations": out.Associations,
			}
		},

		PlanIdentity: storedPlanIdentity[nacl.NetworkACLSpec](func(out nacl.NetworkACLOutputs) string { return out.NetworkAclId }),

		NewPlanProbe: func(cfg aws.Config) PlanProbeFunc[nacl.NetworkACLSpec, nacl.NetworkACLOutputs, nacl.ObservedState] {
			return naclProbe(nacl.NewNetworkACLAPI(awsclient.NewEC2Client(cfg)))
		},
		NewLookupProbe: func(cfg aws.Config) LookupProbeFunc[nacl.NetworkACLOutputs] {
			return naclLookupProbe(nacl.NewNetworkACLAPI(awsclient.NewEC2Client(cfg)))
		},

		DiffFields: func(desired nacl.NetworkACLSpec, observed nacl.ObservedState, _ nacl.NetworkACLOutputs) []types.FieldDiff {
			return nacl.ComputeFieldDiffs(desired, observed)
		},
	}
}

func naclLookupProbe(api nacl.NetworkACLAPI) LookupProbeFunc[nacl.NetworkACLOutputs] {
	return func(ctx restate.RunContext, filter LookupFilter) (nacl.NetworkACLOutputs, bool, error) {
		networkACLID := strings.TrimSpace(filter.ID)
		if networkACLID == "" {
			return nacl.NetworkACLOutputs{}, false, restate.TerminalError(
				fmt.Errorf("NetworkACL lookup supports id; name-only and tag-only lookup are not available"),
				400,
			)
		}
		observed, err := api.DescribeNetworkACL(ctx, networkACLID)
		if err != nil {
			if isLookupNotFound(err, nacl.IsNotFound) {
				return nacl.NetworkACLOutputs{}, false, nil
			}
			return nacl.NetworkACLOutputs{}, false, err
		}
		if observed.NetworkAclId != networkACLID || !matchesLookupTags(observed.Tags, LookupFilter{Name: filter.Name, Tag: filter.Tag}) {
			return nacl.NetworkACLOutputs{}, false, nil
		}
		return nacl.NetworkACLOutputs{
			NetworkAclId: observed.NetworkAclId, VpcId: observed.VpcId, IsDefault: observed.IsDefault,
			IngressRules: observed.IngressRules, EgressRules: observed.EgressRules, Associations: observed.Associations,
		}, true, nil
	}
}

// naclProbe adapts the driver API to the generic plan probe shape.
func naclProbe(api nacl.NetworkACLAPI) PlanProbeFunc[nacl.NetworkACLSpec, nacl.NetworkACLOutputs, nacl.ObservedState] {
	return func(runCtx restate.RunContext, input PlanProbeInput[nacl.NetworkACLSpec, nacl.NetworkACLOutputs]) (nacl.ObservedState, bool, error) {
		networkACLID := input.Identity
		obs, err := api.DescribeNetworkACL(runCtx, networkACLID)
		if err != nil {
			if nacl.IsNotFound(err) {
				return nacl.ObservedState{}, false, nil
			}
			return nacl.ObservedState{}, false, err
		}
		return obs, true, nil
	}
}

// NewNetworkACLAdapterWithAuth builds the production adapter; plan-time
// credentials are resolved through the Auth Service.
func NewNetworkACLAdapterWithAuth(auth authservice.AuthClient) *NetworkACLAdapter {
	return NewGenericAdapter(naclDescriptor(), auth)
}

// NewNetworkACLAdapterWithAPI builds an adapter with a fixed planning API.
// Used by tests.
func NewNetworkACLAdapterWithAPI(api nacl.NetworkACLAPI) *NetworkACLAdapter {
	return NewGenericAdapterWithProbes(naclDescriptor(), naclProbe(api), naclLookupProbe(api))
}
