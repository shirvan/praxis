package ec2

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers"
	"github.com/shirvan/praxis/internal/drivers/awserr"
	"github.com/shirvan/praxis/internal/drivers/kernel"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

type kernelOperations struct {
	auth       authservice.AuthClient
	apiFactory func(aws.Config) EC2API
}

// NewGenericEC2InstanceDriver binds EC2 instance behavior to the shared
// lifecycle kernel. EC2-specific identity recovery, waiters, convergence, and
// error classification remain in this package.
func NewGenericEC2InstanceDriver(auth authservice.AuthClient) *kernel.Driver[EC2InstanceSpec, EC2InstanceOutputs, ObservedState] {
	return NewGenericEC2InstanceDriverWithFactory(auth, nil)
}

func NewGenericEC2InstanceDriverWithFactory(auth authservice.AuthClient, factory func(aws.Config) EC2API) *kernel.Driver[EC2InstanceSpec, EC2InstanceOutputs, ObservedState] {
	if factory == nil {
		factory = func(cfg aws.Config) EC2API { return NewEC2API(awsclient.NewEC2Client(cfg)) }
	}
	ops := &kernelOperations{auth: auth, apiFactory: factory}
	return kernel.MustNew(kernel.Descriptor[EC2InstanceSpec, EC2InstanceOutputs, ObservedState]{
		ServiceName: ServiceName,
		Capabilities: kernel.Capabilities{
			Declared: true, Import: true, ObservedMode: true, Delete: true,
			LateInitialization: true,
		},
		Operations: ops,
		Prepare: func(ctx restate.ObjectContext, spec EC2InstanceSpec) (EC2InstanceSpec, error) {
			_, region, err := ops.apiForAccount(ctx, spec.Account, spec.Region)
			if err != nil {
				return EC2InstanceSpec{}, drivers.ClassifyCredentialError(err)
			}
			spec.Region = strings.TrimSpace(spec.Region)
			if spec.Region == "" {
				if spec.Region == "" {
					spec.Region = region
				}
			}
			spec.ImageId = strings.TrimSpace(spec.ImageId)
			spec.InstanceType = strings.TrimSpace(spec.InstanceType)
			spec.SubnetId = strings.TrimSpace(spec.SubnetId)
			spec.IamInstanceProfile = strings.TrimSpace(spec.IamInstanceProfile)
			spec.ManagedKey = restate.Key(ctx)
			return spec, nil
		},
		Validate: validateSpec,
		DesiredFromObserved: func(ref types.ImportRef, observed ObservedState) EC2InstanceSpec {
			spec := specFromObserved(observed)
			spec.Account = ref.Account
			if ref.Region != "" {
				spec.Region = ref.Region
			}
			return spec
		},
		OutputsFromObserved: outputsFromObserved,
		OwnershipFromObserved: func(desired EC2InstanceSpec, observed ObservedState, _ EC2InstanceOutputs) bool {
			return desired.ManagedKey != "" && observed.Tags["praxis:managed-key"] == desired.ManagedKey
		},
		FieldDiffs:     ComputeFieldDiffs,
		HasDrift:       HasDrift,
		LateInitialize: LateInitEC2Instance,
	})
}

func (o *kernelOperations) Observe(ctx restate.ObjectContext, desired EC2InstanceSpec, outputs EC2InstanceOutputs) (kernel.Observation[ObservedState], error) {
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}

	instanceID := outputs.InstanceId
	if instanceID == "" && desired.ManagedKey != "" {
		instanceID, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (string, error) {
			return api.FindByManagedKey(rc, desired.ManagedKey)
		}, classifyFind)
		if err != nil || instanceID == "" {
			return kernel.Observation[ObservedState]{}, err
		}
	}
	if instanceID == "" {
		return kernel.Observation[ObservedState]{}, nil
	}
	return observeInstance(ctx, api, instanceID)
}

func (o *kernelOperations) Create(ctx restate.ObjectContext, desired EC2InstanceSpec) (kernel.CreateResult[EC2InstanceOutputs], error) {
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.CreateResult[EC2InstanceOutputs]{}, drivers.ClassifyCredentialError(err)
	}
	clientToken := runInstancesClientToken(desired.ManagedKey, ctx.Request().ID)
	instanceID, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (string, error) {
		return api.RunInstance(rc, desired, clientToken)
	}, classifyMutation)
	if err != nil {
		return kernel.CreateResult[EC2InstanceOutputs]{}, err
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		return restate.Void{}, api.WaitUntilRunning(rc, instanceID)
	}, classifyWait)
	return kernel.CreateResult[EC2InstanceOutputs]{
		Created:     instanceID != "",
		SeedOutputs: EC2InstanceOutputs{InstanceId: instanceID},
	}, err
}

func (o *kernelOperations) ConvergeProvisionChange(_ restate.ObjectContext, previous, next EC2InstanceSpec, _ ObservedState, currentOutputs EC2InstanceOutputs) (EC2InstanceOutputs, error) {
	switch {
	case previous.Account != next.Account:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("account is immutable; delete and reprovision to change it"))
	case previous.Region != next.Region:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("region is immutable; delete and reprovision to change it"))
	case previous.ImageId != next.ImageId:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("imageId is immutable; delete and reprovision to change it"))
	case previous.SubnetId != next.SubnetId:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("subnetId is immutable; delete and reprovision to change it"))
	case previous.KeyName != next.KeyName:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("keyName is immutable; delete and reprovision to change it"))
	case previous.UserData != next.UserData:
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("userData is immutable; delete and reprovision to change it"))
	case !reflect.DeepEqual(previous.RootVolume, next.RootVolume):
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("rootVolume is immutable; delete and reprovision to change it"))
	default:
		return currentOutputs, nil
	}
}

func (o *kernelOperations) Converge(ctx restate.ObjectContext, desired EC2InstanceSpec, observed ObservedState, currentOutputs EC2InstanceOutputs) (EC2InstanceOutputs, error) {
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return currentOutputs, drivers.ClassifyCredentialError(err)
	}
	instanceID := observed.InstanceId
	if instanceID == "" {
		return currentOutputs, restate.TerminalError(fmt.Errorf("cannot converge EC2 instance without an instanceId"), 500)
	}

	if desired.InstanceType != observed.InstanceType {
		if _, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.ModifyInstanceType(rc, instanceID, desired.InstanceType)
		}, classifyMutation); err != nil {
			return currentOutputs, fmt.Errorf("modify instance type: %w", err)
		}
	}
	if len(desired.SecurityGroupIds) > 0 && !securityGroupsMatch(desired.SecurityGroupIds, observed.SecurityGroupIds) {
		if _, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.ModifySecurityGroups(rc, instanceID, desired.SecurityGroupIds)
		}, classifyMutation); err != nil {
			return currentOutputs, fmt.Errorf("modify security groups: %w", err)
		}
	}
	if !instanceProfilesMatch(desired.IamInstanceProfile, observed.IamInstanceProfile) {
		if _, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.UpdateIAMInstanceProfile(rc, instanceID, desired.IamInstanceProfile)
		}, classifyMutation); err != nil {
			return currentOutputs, fmt.Errorf("update IAM instance profile: %w", err)
		}
	}
	if desired.Monitoring != observed.Monitoring {
		if _, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.UpdateMonitoring(rc, instanceID, desired.Monitoring)
		}, classifyMutation); err != nil {
			return currentOutputs, fmt.Errorf("update monitoring: %w", err)
		}
	}
	if !drivers.TagsMatch(desired.Tags, observed.Tags) {
		if _, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.UpdateTags(rc, instanceID, desired.Tags)
		}, classifyMutation); err != nil {
			return currentOutputs, fmt.Errorf("update tags: %w", err)
		}
	}
	return currentOutputs, nil
}

func (o *kernelOperations) Delete(ctx restate.ObjectContext, desired EC2InstanceSpec, outputs EC2InstanceOutputs) error {
	if outputs.InstanceId == "" {
		return nil
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return drivers.ClassifyCredentialError(err)
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		runErr := api.TerminateInstance(rc, outputs.InstanceId)
		if IsNotFound(runErr) {
			runErr = nil
		}
		return restate.Void{}, runErr
	}, classifyMutation)
	return err
}

func (o *kernelOperations) Import(ctx restate.ObjectContext, ref types.ImportRef) (kernel.Observation[ObservedState], error) {
	api, _, err := o.apiForAccount(ctx, ref.Account, ref.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}
	result, err := observeInstance(ctx, api, strings.TrimSpace(ref.ResourceID))
	if err != nil {
		return result, err
	}
	if isTerminating(result.Value.State) {
		return kernel.Observation[ObservedState]{}, restate.TerminalError(
			fmt.Errorf("import failed: instance %s is %s", ref.ResourceID, result.Value.State), 400)
	}
	if !result.Exists {
		return result, nil
	}
	return result, nil
}

func observeInstance(ctx restate.ObjectContext, api EC2API, instanceID string) (kernel.Observation[ObservedState], error) {
	return drivers.RunAWS(ctx, func(rc restate.RunContext) (kernel.Observation[ObservedState], error) {
		observed, err := api.DescribeInstance(rc, instanceID)
		if IsNotFound(err) {
			return kernel.Observation[ObservedState]{}, nil
		}
		if err != nil {
			return kernel.Observation[ObservedState]{}, err
		}
		if isTerminating(observed.State) {
			return kernel.Observation[ObservedState]{Value: observed}, nil
		}
		return kernel.Observation[ObservedState]{Exists: true, Value: observed}, nil
	}, classifyObserve)
}

func (o *kernelOperations) apiForAccount(ctx restate.ObjectContext, account string, region string) (EC2API, string, error) {
	if o == nil || o.auth == nil || o.apiFactory == nil {
		return nil, "", fmt.Errorf("EC2Instance driver is not configured with an auth registry")
	}
	cfg, err := authservice.ResolveAWSConfig(ctx, o.auth, account, region)
	if err != nil {
		return nil, "", fmt.Errorf("resolve EC2 account %q: %w", account, err)
	}
	return o.apiFactory(cfg), cfg.Region, nil
}

func validateSpec(spec EC2InstanceSpec) error {
	if spec.Region == "" {
		return fmt.Errorf("region is required")
	}
	if spec.ImageId == "" {
		return fmt.Errorf("imageId is required")
	}
	if spec.InstanceType == "" {
		return fmt.Errorf("instanceType is required")
	}
	if spec.SubnetId == "" {
		return fmt.Errorf("subnetId is required")
	}
	return nil
}

func outputsFromObserved(observed ObservedState, seed EC2InstanceOutputs) EC2InstanceOutputs {
	instanceID := observed.InstanceId
	if instanceID == "" {
		instanceID = seed.InstanceId
	}
	return EC2InstanceOutputs{
		InstanceId: instanceID, PrivateIpAddress: observed.PrivateIpAddress,
		PublicIpAddress: observed.PublicIpAddress, PrivateDnsName: observed.PrivateDnsName,
		State: observed.State, SubnetId: observed.SubnetId, VpcId: observed.VpcId,
	}
}

func specFromObserved(obs ObservedState) EC2InstanceSpec {
	return EC2InstanceSpec{
		ImageId: obs.ImageId, InstanceType: obs.InstanceType, KeyName: obs.KeyName,
		SubnetId: obs.SubnetId, SecurityGroupIds: obs.SecurityGroupIds,
		IamInstanceProfile: obs.IamInstanceProfile, Monitoring: obs.Monitoring,
		Tags: drivers.FilterPraxisTags(obs.Tags),
	}
}

func isTerminating(state string) bool {
	return state == "terminated" || state == "shutting-down"
}

func classifyObserve(err error) error {
	if err == nil || IsNotFound(err) {
		return err
	}
	if awserr.IsAccessDenied(err) {
		return restate.TerminalError(err, 403)
	}
	if IsInvalidParam(err) || awserr.IsValidation(err) {
		return restate.TerminalError(err, 400)
	}
	return err
}

func classifyFind(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "ownership corruption") {
		return restate.TerminalError(err, 500)
	}
	return classifyObserve(err)
}

func classifyMutation(err error) error {
	if err == nil {
		return nil
	}
	if IsNotFound(err) {
		return restate.TerminalError(err, 404)
	}
	if IsInvalidParam(err) || awserr.IsValidation(err) {
		return restate.TerminalError(err, 400)
	}
	if awserr.IsAccessDenied(err) {
		return restate.TerminalError(err, 403)
	}
	if IsInsufficientCapacity(err) {
		return restate.TerminalError(err, 503)
	}
	return err
}

func classifyWait(err error) error {
	return classifyMutation(err)
}
