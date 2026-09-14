package lambdalayer

import (
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers"
	"github.com/shirvan/praxis/internal/drivers/awserr"
	"github.com/shirvan/praxis/internal/drivers/kernel"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

type genericOperations struct {
	auth       authservice.AuthClient
	apiFactory func(aws.Config) LayerAPI
}

func NewGenericLambdaLayerDriver(auth authservice.AuthClient) *kernel.Driver[LambdaLayerSpec, LambdaLayerOutputs, ObservedState] {
	return newGenericLambdaLayerDriverWithFactory(auth, nil)
}
func newGenericLambdaLayerDriverWithFactory(auth authservice.AuthClient, factory func(aws.Config) LayerAPI) *kernel.Driver[LambdaLayerSpec, LambdaLayerOutputs, ObservedState] {
	if factory == nil {
		factory = func(cfg aws.Config) LayerAPI { return NewLayerAPI(awsclient.NewLambdaClient(cfg)) }
	}
	ops := &genericOperations{auth: auth, apiFactory: factory}
	return kernel.MustNew(kernel.Descriptor[LambdaLayerSpec, LambdaLayerOutputs, ObservedState]{ServiceName: ServiceName, Capabilities: kernel.Capabilities{Declared: true, Import: true, ObservedMode: true, Delete: true}, Operations: ops,
		Prepare: func(ctx restate.ObjectContext, spec LambdaLayerSpec) (LambdaLayerSpec, error) {
			_, region, err := ops.apiForAccount(ctx, spec.Account, spec.Region)
			if err != nil {
				return LambdaLayerSpec{}, drivers.ClassifyCredentialError(err)
			}
			spec = applyDefaults(spec)
			if spec.Region == "" {
				spec.Region = region
			}
			spec.ManagedKey = restate.Key(ctx)
			return spec, nil
		},
		Validate: validateProvisionSpec,
		ValidateImport: func(spec LambdaLayerSpec) error {
			if spec.Region == "" || spec.LayerName == "" {
				return fmt.Errorf("region and layerName are required")
			}
			return nil
		},
		DesiredFromObserved: func(ref types.ImportRef, observed ObservedState) LambdaLayerSpec {
			spec := specFromObserved(observed)
			spec.Account = ref.Account
			if ref.Region != "" {
				spec.Region = ref.Region
			}
			return spec
		},
		OutputsFromObserved: func(observed ObservedState, _ LambdaLayerOutputs) LambdaLayerOutputs {
			return outputsFromObserved(observed)
		},
		FieldDiffs: func(desired LambdaLayerSpec, observed ObservedState) []types.FieldDiff {
			return ComputeFieldDiffs(desired, observed, LambdaLayerOutputs{Version: observed.expectedVersion})
		},
		HasDrift: func(desired LambdaLayerSpec, observed ObservedState) bool {
			return HasDrift(desired, observed, LambdaLayerOutputs{Version: observed.expectedVersion})
		},
	})
}
func (o *genericOperations) Observe(ctx restate.ObjectContext, desired LambdaLayerSpec, outputs LambdaLayerOutputs) (kernel.Observation[ObservedState], error) {
	name := outputs.LayerName
	if name == "" {
		return kernel.Observation[ObservedState]{}, nil
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}
	result, err := observeLayer(ctx, api, name)
	if result.Exists {
		result.Value.expectedVersion = outputs.Version
	}
	return result, err
}
func (o *genericOperations) Create(ctx restate.ObjectContext, desired LambdaLayerSpec) (kernel.CreateResult[LambdaLayerOutputs], error) {
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return kernel.CreateResult[LambdaLayerOutputs]{}, drivers.ClassifyCredentialError(err)
	}
	published, err := publishLayer(ctx, api, desired)
	if err != nil {
		return kernel.CreateResult[LambdaLayerOutputs]{}, err
	}
	result := kernel.CreateResult[LambdaLayerOutputs]{Created: true, SeedOutputs: published}
	// Permission synchronization is a separate durable action. If it fails,
	// keep the confirmed publication evidence so the kernel can safely retain
	// ownership and later reconcile permissions without republishing content.
	return result, syncPublishedLayerPermissions(ctx, api, desired, published.Version)
}
func (o *genericOperations) ConvergeProvisionChange(ctx restate.ObjectContext, previous, next LambdaLayerSpec, _ ObservedState, currentOutputs LambdaLayerOutputs) (LambdaLayerOutputs, error) {
	if previous.LayerName != "" && previous.LayerName != next.LayerName {
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("layerName is immutable; delete and reprovision the layer"))
	}
	if !layerContentChanged(previous.Code, next.Code) && !layerMetadataChanged(previous, next) {
		return currentOutputs, nil
	}
	api, _, err := o.apiForAccount(ctx, next.Account, next.Region)
	if err != nil {
		return currentOutputs, drivers.ClassifyCredentialError(err)
	}
	published, err := publishConfiguredLayer(ctx, api, next)
	return publishedOrCurrent(published, currentOutputs, err)
}
func (o *genericOperations) Converge(ctx restate.ObjectContext, desired LambdaLayerSpec, observed ObservedState, currentOutputs LambdaLayerOutputs) (LambdaLayerOutputs, error) {
	if desired.LayerName != observed.LayerName {
		return currentOutputs, drivers.ReplacementRequired(fmt.Errorf("layerName is immutable; delete and reprovision the layer"))
	}
	if observed.expectedVersion != 0 && observed.Version != observed.expectedVersion {
		api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
		if err != nil {
			return currentOutputs, drivers.ClassifyCredentialError(err)
		}
		published, err := publishConfiguredLayer(ctx, api, desired)
		return publishedOrCurrent(published, currentOutputs, err)
	}
	desiredPerms := desiredPermissions(desired)
	if normalizePermissions(desiredPerms).Public == normalizePermissions(observed.Permissions).Public && sortedSlicesEqual(normalizePermissions(desiredPerms).AccountIds, normalizePermissions(observed.Permissions).AccountIds) {
		return currentOutputs, nil
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return currentOutputs, drivers.ClassifyCredentialError(err)
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (PermissionsSpec, error) {
		return api.SyncLayerVersionPermissions(rc, desired.LayerName, observed.Version, desiredPerms)
	}, classifyLayerMutation)
	if err != nil && currentOutputs.Version != 0 && currentOutputs.LayerVersionArn != "" {
		return currentOutputs, kernel.WithCommittedOutputs(currentOutputs, err)
	}
	return currentOutputs, err
}

func publishConfiguredLayer(ctx restate.ObjectContext, api LayerAPI, desired LambdaLayerSpec) (LambdaLayerOutputs, error) {
	published, err := publishLayer(ctx, api, desired)
	if err != nil {
		return LambdaLayerOutputs{}, err
	}
	if err := syncPublishedLayerPermissions(ctx, api, desired, published.Version); err != nil {
		return published, err
	}
	return published, nil
}

func publishLayer(ctx restate.ObjectContext, api LayerAPI, desired LambdaLayerSpec) (LambdaLayerOutputs, error) {
	marker := newPublicationMarker(desired.ManagedKey, ctx.Request().ID)
	publishSpec := desired
	var err error
	publishSpec.Description, err = descriptionWithPublicationMarker(desired.Description, marker)
	if err != nil {
		return LambdaLayerOutputs{}, restate.TerminalError(err, 400)
	}
	attempt, err := runLayerPublishOnce(ctx, api, desired.LayerName, marker, publishSpec)
	if err != nil {
		return LambdaLayerOutputs{}, err
	}
	if attempt.Failure == "" {
		return attempt.Outputs, nil
	}
	if !attempt.Unknown {
		return LambdaLayerOutputs{}, terminalLayerPublishFailure(attempt)
	}
	// A transport failure can happen after Lambda accepts the publish. Probe for
	// this invocation's exact marker before declaring the outcome unknown; do
	// not publish again under a new request or adopt an arbitrary latest version.
	if recovered, found, discoverErr := findPublishedLayer(ctx, api, desired.LayerName, marker); discoverErr != nil {
		return LambdaLayerOutputs{}, discoverErr
	} else if found {
		return recovered, nil
	}
	return LambdaLayerOutputs{}, restate.TerminalError(fmt.Errorf("lambda layer publish outcome is unknown: %s", attempt.Failure), 502)
}

func findPublishedLayer(ctx restate.ObjectContext, api LayerAPI, layerName string, marker publicationMarker) (LambdaLayerOutputs, bool, error) {
	type result struct {
		Outputs LambdaLayerOutputs `json:"outputs"`
		Found   bool               `json:"found"`
	}
	found, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (result, error) {
		outputs, found, err := api.FindPublishedLayerVersion(rc, layerName, marker)
		return result{Outputs: outputs, Found: found}, err
	}, classifyLayerObserve)
	return found.Outputs, found.Found, err
}

type layerPublishAttempt struct {
	Outputs LambdaLayerOutputs `json:"outputs"`
	Failure string             `json:"failure,omitempty"`
	Code    string             `json:"code,omitempty"`
	Unknown bool               `json:"unknown,omitempty"`
}

// runLayerPublishOnce discovers an already-published exact marker and, only if
// none exists, journals one SDK publication attempt. Lambda has no idempotency
// token, so errors are recorded as an outcome rather than returned from Run:
// publishLayer can then inspect the exact durable marker before it decides
// whether the outcome is known or terminally uncertain.
func runLayerPublishOnce(ctx restate.ObjectContext, api LayerAPI, layerName string, marker publicationMarker, desired LambdaLayerSpec) (layerPublishAttempt, error) {
	return restate.Run(ctx, func(rc restate.RunContext) (layerPublishAttempt, error) {
		published, found, err := api.FindPublishedLayerVersion(rc, layerName, marker)
		if err != nil {
			return layerPublishAttempt{}, drivers.ClassifyAWS(err, classifyLayerObserve)
		}
		if found {
			return layerPublishAttempt{Outputs: published}, nil
		}
		published, err = api.PublishLayerVersion(rc, desired)
		if err == nil {
			return layerPublishAttempt{Outputs: published}, nil
		}
		classified := drivers.ClassifyAWS(err, classifyLayerMutation)
		if restate.IsTerminalError(classified) {
			code := restate.ErrorCode(classified)
			known := code == 400 || code == 401 || code == 403 || code == 409
			if known {
				return layerPublishAttempt{Failure: err.Error(), Code: fmt.Sprintf("%d", code)}, nil
			}
			return layerPublishAttempt{Failure: err.Error(), Unknown: true}, nil
		}
		return layerPublishAttempt{Failure: err.Error(), Unknown: true}, nil
	})
}

func terminalLayerPublishFailure(attempt layerPublishAttempt) error {
	err := fmt.Errorf("lambda layer publish failed: %s", attempt.Failure)
	switch attempt.Code {
	case "400":
		return restate.TerminalError(err, 400)
	case "401":
		return restate.TerminalError(err, 401)
	case "403":
		return restate.TerminalError(err, 403)
	case "409":
		return restate.TerminalError(err, 409)
	default:
		return restate.TerminalError(err, 502)
	}
}

func syncPublishedLayerPermissions(ctx restate.ObjectContext, api LayerAPI, desired LambdaLayerSpec, version int64) error {
	permissions := normalizePermissions(desiredPermissions(desired))
	if !permissions.Public && len(permissions.AccountIds) == 0 {
		return nil
	}
	_, err := drivers.RunAWS(ctx, func(rc restate.RunContext) (PermissionsSpec, error) {
		return api.SyncLayerVersionPermissions(rc, desired.LayerName, version, permissions)
	}, classifyLayerMutation)
	return err
}

func publishedOrCurrent(published, current LambdaLayerOutputs, err error) (LambdaLayerOutputs, error) {
	if err != nil {
		if published.Version != 0 && published.LayerVersionArn != "" {
			return published, kernel.WithCommittedOutputs(published, err)
		}
		return current, err
	}
	return published, nil
}
func (o *genericOperations) Delete(ctx restate.ObjectContext, desired LambdaLayerSpec, outputs LambdaLayerOutputs) error {
	name := outputs.LayerName
	if name == "" {
		name = desired.LayerName
	}
	if name == "" {
		return nil
	}
	api, _, err := o.apiForAccount(ctx, desired.Account, desired.Region)
	if err != nil {
		return drivers.ClassifyCredentialError(err)
	}
	_, err = drivers.RunAWS(ctx, func(rc restate.RunContext) (restate.Void, error) {
		versions, e := api.ListManagedLayerVersions(rc, name, newPublicationMarker(desired.ManagedKey, "").owner)
		if IsNotFound(e) {
			return restate.Void{}, nil
		}
		if e != nil {
			return restate.Void{}, e
		}
		for _, version := range versions {
			if e = api.DeleteLayerVersion(rc, name, version); e != nil && !IsNotFound(e) {
				return restate.Void{}, e
			}
		}
		return restate.Void{}, nil
	}, classifyLayerMutation)
	return err
}
func (o *genericOperations) Import(ctx restate.ObjectContext, ref types.ImportRef) (kernel.Observation[ObservedState], error) {
	api, _, err := o.apiForAccount(ctx, ref.Account, ref.Region)
	if err != nil {
		return kernel.Observation[ObservedState]{}, drivers.ClassifyCredentialError(err)
	}
	return observeLayer(ctx, api, ref.ResourceID)
}
func observeLayer(ctx restate.ObjectContext, api LayerAPI, name string) (kernel.Observation[ObservedState], error) {
	return drivers.RunAWS(ctx, func(rc restate.RunContext) (kernel.Observation[ObservedState], error) {
		observed, err := api.GetLatestLayerVersion(rc, name)
		if IsNotFound(err) {
			return kernel.Observation[ObservedState]{}, nil
		}
		if err != nil {
			return kernel.Observation[ObservedState]{}, err
		}
		return kernel.Observation[ObservedState]{Exists: true, Value: observed}, nil
	}, classifyLayerObserve)
}
func (o *genericOperations) apiForAccount(ctx restate.Context, account string, region string) (LayerAPI, string, error) {
	if o == nil || o.auth == nil || o.apiFactory == nil {
		return nil, "", fmt.Errorf("lambda layer driver is not configured")
	}
	cfg, err := authservice.ResolveAWSConfig(ctx, o.auth, account, region)
	if err != nil {
		return nil, "", fmt.Errorf("resolve Lambda layer account %q: %w", account, err)
	}
	return o.apiFactory(cfg), cfg.Region, nil
}
func classifyLayerObserve(err error) error {
	if err == nil || IsNotFound(err) {
		return err
	}
	if awserr.IsAccessDenied(err) {
		return restate.TerminalError(err, 403)
	}
	if IsInvalidParameter(err) || awserr.IsValidation(err) {
		return restate.TerminalError(err, 400)
	}
	return err
}
func classifyLayerMutation(err error) error {
	if err == nil || restate.IsTerminalError(err) {
		return err
	}
	if awserr.IsAccessDenied(err) {
		return restate.TerminalError(err, 403)
	}
	if IsConflict(err) {
		return restate.TerminalError(err, 409)
	}
	if IsInvalidParameter(err) || awserr.IsValidation(err) {
		return restate.TerminalError(err, 400)
	}
	return err
}
