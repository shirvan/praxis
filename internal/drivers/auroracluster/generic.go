package auroracluster

import (
	"fmt"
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

const managedKeyTag = "praxis:managed-key"

type genericOperations struct {
	auth       authservice.AuthClient
	apiFactory func(aws.Config) AuroraClusterAPI
}

func NewGenericAuroraClusterDriver(auth authservice.AuthClient) *kernel.Driver[AuroraClusterSpec, AuroraClusterOutputs, ObservedState] {
	return newGenericAuroraClusterDriverWithFactory(auth, nil)
}
func newGenericAuroraClusterDriverWithFactory(auth authservice.AuthClient, factory func(aws.Config) AuroraClusterAPI) *kernel.Driver[AuroraClusterSpec, AuroraClusterOutputs, ObservedState] {
	if factory == nil {
		factory = func(cfg aws.Config) AuroraClusterAPI { return NewAuroraClusterAPI(awsclient.NewRDSClient(cfg)) }
	}
	ops := &genericOperations{auth: auth, apiFactory: factory}
	return kernel.MustNew(kernel.Descriptor[AuroraClusterSpec, AuroraClusterOutputs, ObservedState]{
		ServiceName: ServiceName, Capabilities: kernel.Capabilities{Declared: true, Import: true, ObservedMode: true, Delete: true}, Operations: ops,
		Prepare: func(ctx restate.ObjectContext, spec AuroraClusterSpec) (AuroraClusterSpec, error) {
			_, region, err := ops.apiForAccount(ctx, spec.Account, spec.Region)
			if err != nil {
				return AuroraClusterSpec{}, drivers.ClassifyCredentialError(err)
			}
			spec = applyDefaults(spec)
			if spec.Region == "" {
				if spec.Region == "" {
					spec.Region = region
				}
			}
			spec.ManagedKey = restate.Key(ctx)
			spec.Tags = drivers.FilterPraxisTags(spec.Tags)
			return spec, nil
		},
		Validate: validateSpec, ValidateImport: validateImportSpec,
		DesiredFromObserved: func(ref types.ImportRef, observed ObservedState) AuroraClusterSpec {
			spec := specFromObserved(observed)
			spec.Account = ref.Account
			if ref.Region != "" {
				spec.Region = ref.Region
			}
			spec.Region = observed.Region
			return spec
		},
		OutputsFromObserved: func(observed ObservedState, _ AuroraClusterOutputs) AuroraClusterOutputs {
			return outputsFromObserved(observed)
		}, FieldDiffs: ComputeFieldDiffs,
		HasDrift: HasDrift,
	})
}

func (o *genericOperations) Observe(ctx restate.ObjectContext, desired AuroraClusterSpec, outputs AuroraClusterOutputs) (kernel.Observation[ObservedState], error) {
	api, region, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}
	id := strings.TrimSpace(outputs.ClusterIdentifier)
	byIdentity := false
	if id == "" {
		id = strings.TrimSpace(desired.ClusterIdentifier)
		byIdentity = id != ""
	}
	observation, err := observeCluster(ctx, api, id)
	if err != nil || !observation.Exists {
		return observation, err
	}
	observation.Value.Region = region
	owner := observation.Value.Tags[managedKeyTag]
	if owner != "" && owner != desired.ManagedKey {
		return kernel.Observation[ObservedState]{}, restate.TerminalError(fmt.Errorf("aurora cluster %s is owned by Praxis object %q, not %q", id, owner, desired.ManagedKey), 409)
	}
	if byIdentity && owner != desired.ManagedKey {
		return kernel.Observation[ObservedState]{}, restate.TerminalError(fmt.Errorf("refusing to adopt Aurora cluster %s without exact Praxis ownership tag %q", id, desired.ManagedKey), 409)
	}
	return observation, nil
}
func (o *genericOperations) Create(ctx restate.ObjectContext, desired AuroraClusterSpec) (kernel.CreateResult[AuroraClusterOutputs], error) {
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.CreateResult[AuroraClusterOutputs]{}, drivers.ClassifyCredentialError(err)
	}
	arn, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (string, error) {
		observed, describeErr := api.DescribeDBCluster(rc, desired.ClusterIdentifier)
		if describeErr == nil {
			if observed.Tags[managedKeyTag] != desired.ManagedKey {
				return "", restate.TerminalError(fmt.Errorf("refusing to adopt Aurora cluster %s without exact Praxis ownership tag %q", desired.ClusterIdentifier, desired.ManagedKey), 409)
			}
			return observed.ARN, nil
		}
		if !IsNotFound(describeErr) {
			return "", describeErr
		}
		return api.CreateDBCluster(rc, desired)
	}, classifyClusterMutation)
	if err != nil {
		return kernel.CreateResult[AuroraClusterOutputs]{}, err
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		return restate.Void{}, api.WaitUntilAvailable(rc, desired.ClusterIdentifier)
	}, classifyClusterMutation)
	return kernel.CreateResult[AuroraClusterOutputs]{Created: arn != "",
		SeedOutputs: AuroraClusterOutputs{ClusterIdentifier: desired.ClusterIdentifier, ARN: arn}}, err
}
func (o *genericOperations) Converge(ctx restate.ObjectContext, desired AuroraClusterSpec, observed ObservedState, currentOutputs AuroraClusterOutputs) (AuroraClusterOutputs, error) {
	if err := validateExisting(desired, observed); err != nil {
		return currentOutputs, drivers.ReplacementRequired(err)
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return currentOutputs, drivers.ClassifyCredentialError(err)
	}
	if HasDrift(desired, observed) {
		visible := desired
		visible.MasterUserPassword = ""
		if _, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.ModifyDBCluster(rc, visible, true)
		}, classifyClusterMutation); err != nil {
			return currentOutputs, fmt.Errorf("modify Aurora cluster: %w", err)
		}
		if _, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.WaitUntilAvailable(rc, desired.ClusterIdentifier)
		}, classifyClusterMutation); err != nil {
			return currentOutputs, err
		}
	}
	if !drivers.TagsMatch(desired.Tags, observed.Tags) && observed.ARN != "" {
		_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
			return restate.Void{}, api.UpdateTags(rc, observed.ARN, desired.Tags)
		}, classifyClusterMutation)
	}
	return currentOutputs, err
}
func (o *genericOperations) ConvergeProvisionChange(ctx restate.ObjectContext, previousDesired, nextDesired AuroraClusterSpec, observed ObservedState, currentOutputs AuroraClusterOutputs) (AuroraClusterOutputs, error) {
	if err := validateExisting(nextDesired, observed); err != nil {
		return currentOutputs, drivers.ReplacementRequired(err)
	}
	if nextDesired.MasterUserPassword == "" || nextDesired.MasterUserPassword == previousDesired.MasterUserPassword {
		return currentOutputs, nil
	}
	api, _, err := o.apiForAccount(ctx, nextDesired.Account, nextDesired.Region)
	if err != nil {
		return currentOutputs, drivers.ClassifyCredentialError(err)
	}
	if _, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		return restate.Void{}, api.ModifyDBCluster(rc, nextDesired, true)
	}, classifyClusterMutation); err != nil {
		return currentOutputs, fmt.Errorf("rotate Aurora cluster master password: %w", err)
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		return restate.Void{}, api.WaitUntilAvailable(rc, nextDesired.ClusterIdentifier)
	}, classifyClusterMutation)
	return currentOutputs, err
}
func (o *genericOperations) Delete(ctx restate.ObjectContext, desired AuroraClusterSpec, outputs AuroraClusterOutputs) error {
	id := outputs.ClusterIdentifier
	if id == "" {
		id = desired.ClusterIdentifier
	}
	if id == "" {
		return nil
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return drivers.ClassifyCredentialError(err)
	}
	observation, err := observeCluster(ctx, api, id)
	if err != nil || !observation.Exists {
		return err
	}
	if owner := observation.Value.Tags[managedKeyTag]; owner != "" && owner != desired.ManagedKey {
		return restate.TerminalError(fmt.Errorf("refusing to delete Aurora cluster owned by Praxis object %q", owner), 409)
	}
	if observation.Value.DeletionProtection {
		return deletionProtectionError(id)
	}
	if _, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		e := api.DeleteDBCluster(rc, id, true)
		if IsNotFound(e) {
			e = nil
		}
		return restate.Void{}, e
	}, classifyClusterMutation); err != nil {
		return err
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		e := api.WaitUntilDeleted(rc, id)
		if IsNotFound(e) {
			e = nil
		}
		return restate.Void{}, e
	}, classifyClusterMutation)
	return err
}
func (o *genericOperations) Import(ctx restate.ObjectContext, ref types.ImportRef) (kernel.Observation[ObservedState], error) {
	api, region, err := o.apiForAccount(ctx, ref.Account, ref.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}
	observation, err := observeCluster(ctx, api, strings.TrimSpace(ref.ResourceID))
	observation.Value.Region = region
	return observation, err
}
func observeCluster(ctx restate.ObjectContext, api AuroraClusterAPI, id string) (kernel.Observation[ObservedState], error) {
	if id == "" {
		return kernel.Observation[ObservedState]{}, nil
	}
	return drivers.RunAWS(ctx, func(rc restate.RunContext) (kernel.Observation[ObservedState], error) {
		observed, err := api.DescribeDBCluster(rc, id)
		if IsNotFound(err) {
			return kernel.Observation[ObservedState]{}, nil
		}
		return kernel.Observation[ObservedState]{Exists: err == nil, Value: observed}, err
	}, classifyClusterObserve)
}
func (o *genericOperations) apiForAccount(ctx restate.Context, account string, region string) (AuroraClusterAPI, string, error) {
	if o == nil || o.auth == nil || o.apiFactory == nil {
		return nil, "", fmt.Errorf("aurora cluster driver is not configured")
	}
	cfg, err := authservice.ResolveAWSConfig(ctx, o.auth, account, region)
	if err != nil {
		return nil, "", fmt.Errorf("resolve RDS account %q: %w", account, err)
	}
	return o.apiFactory(cfg), cfg.Region, nil
}
func classifyClusterObserve(err error) error {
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
func classifyClusterMutation(err error) error {
	if err == nil || restate.IsTerminalError(err) {
		return err
	}
	if awserr.IsAccessDenied(err) {
		return restate.TerminalError(err, 403)
	}
	if IsAlreadyExists(err) || IsInvalidState(err) {
		return restate.TerminalError(err, 409)
	}
	if IsInvalidParam(err) || awserr.IsValidation(err) {
		return restate.TerminalError(err, 400)
	}
	return err
}
func validateImportSpec(spec AuroraClusterSpec) error {
	spec.MasterUserPassword = "import-placeholder"
	return validateSpec(spec)
}
func validateSpec(spec AuroraClusterSpec) error {
	if strings.TrimSpace(spec.Region) == "" {
		return fmt.Errorf("region is required")
	}
	if strings.TrimSpace(spec.ClusterIdentifier) == "" {
		return fmt.Errorf("clusterIdentifier is required")
	}
	if strings.TrimSpace(spec.Engine) == "" {
		return fmt.Errorf("engine is required")
	}
	if strings.TrimSpace(spec.EngineVersion) == "" {
		return fmt.Errorf("engineVersion is required")
	}
	if strings.TrimSpace(spec.MasterUsername) == "" {
		return fmt.Errorf("masterUsername is required")
	}
	if strings.TrimSpace(spec.MasterUserPassword) == "" {
		return fmt.Errorf("masterUserPassword is required")
	}
	return nil
}
func validateExisting(spec AuroraClusterSpec, observed ObservedState) error {
	if observed.ClusterIdentifier != "" && spec.ClusterIdentifier != observed.ClusterIdentifier {
		return fmt.Errorf("clusterIdentifier is immutable: desired %q, observed %q", spec.ClusterIdentifier, observed.ClusterIdentifier)
	}
	if observed.Engine != "" && spec.Engine != observed.Engine {
		return fmt.Errorf("engine is immutable: desired %q, observed %q", spec.Engine, observed.Engine)
	}
	if observed.MasterUsername != "" && spec.MasterUsername != observed.MasterUsername {
		return fmt.Errorf("masterUsername is immutable: desired %q, observed %q", spec.MasterUsername, observed.MasterUsername)
	}
	if observed.DatabaseName != "" && spec.DatabaseName != "" && spec.DatabaseName != observed.DatabaseName {
		return fmt.Errorf("databaseName is immutable: desired %q, observed %q", spec.DatabaseName, observed.DatabaseName)
	}
	if spec.StorageEncrypted != observed.StorageEncrypted {
		return fmt.Errorf("storageEncrypted is immutable: desired %t, observed %t", spec.StorageEncrypted, observed.StorageEncrypted)
	}
	if spec.KMSKeyId != "" && spec.KMSKeyId != observed.KMSKeyId {
		return fmt.Errorf("kmsKeyId is immutable: desired %q, observed %q", spec.KMSKeyId, observed.KMSKeyId)
	}
	return nil
}
func specFromObserved(observed ObservedState) AuroraClusterSpec {
	return applyDefaults(AuroraClusterSpec{ClusterIdentifier: observed.ClusterIdentifier, Engine: observed.Engine, EngineVersion: observed.EngineVersion, MasterUsername: observed.MasterUsername, DatabaseName: observed.DatabaseName, Port: observed.Port, DBSubnetGroupName: observed.DBSubnetGroupName, DBClusterParameterGroupName: observed.DBClusterParameterGroupName, VpcSecurityGroupIds: observed.VpcSecurityGroupIds, StorageEncrypted: observed.StorageEncrypted, KMSKeyId: observed.KMSKeyId, BackupRetentionPeriod: observed.BackupRetentionPeriod, PreferredBackupWindow: observed.PreferredBackupWindow, PreferredMaintenanceWindow: observed.PreferredMaintenanceWindow, DeletionProtection: observed.DeletionProtection, EnabledCloudwatchLogsExports: observed.EnabledCloudwatchLogsExports, Tags: drivers.FilterPraxisTags(observed.Tags)})
}
func outputsFromObserved(observed ObservedState) AuroraClusterOutputs {
	return AuroraClusterOutputs{ClusterIdentifier: observed.ClusterIdentifier, ClusterResourceId: observed.ClusterResourceId, ARN: observed.ARN, Endpoint: observed.Endpoint, ReaderEndpoint: observed.ReaderEndpoint, Port: observed.Port, Engine: observed.Engine, EngineVersion: observed.EngineVersion, Status: observed.Status}
}
func deletionProtectionError(identifier string) error {
	return restate.TerminalError(fmt.Errorf("deletion protection is enabled on %s; set deletionProtection: false in the spec, apply, then retry the delete", identifier), 409)
}
