// resource_event_bridge.go implements the bridge between driver-level resource
// events and the orchestrator's deployment-scoped event pipeline.
//
// Drivers operate with account-scoped resource keys (for example,
// "123456789012~us-east-1~my-bucket") but
// have no knowledge of deployments. When a driver detects drift, it reports the
// event through ResourceEventBridge with the resource key. The bridge looks up
// the ResourceEventOwner mapping (maintained by DeploymentStateObj.InitDeployment)
// to find the deployment key, workspace, and resource name, then re-emits the
// event as a deployment-scoped CloudEvent through the standard EventBus pipeline.
package orchestrator

import (
	"fmt"
	"strings"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/pkg/types"
)

// resourceEventOwnerStateKey is the Restate state key used by
// ResourceEventOwnerObj to store the ownership mapping.
const resourceEventOwnerStateKey = "owner"

// ResourceEventOwnerObj is a Restate Virtual Object keyed by a collision-free
// resource identity (kind + account-scoped driver key). Besides drift routing,
// it is the authoritative exclusive ownership claim for managed resources.
type ResourceEventOwnerObj struct {
	providers *provider.Registry
}

// NewResourceEventOwnerObj constructs the ownership object with the provider
// adapters needed for ownership-serialized standalone deletion.
func NewResourceEventOwnerObj(providers *provider.Registry) *ResourceEventOwnerObj {
	return &ResourceEventOwnerObj{providers: providers}
}

// ServiceName returns the Restate service name for the resource event owner object.
func (ResourceEventOwnerObj) ServiceName() string {
	return eventing.ResourceEventOwnerServiceName
}

// Claim atomically acquires an unowned identity, refreshes an idempotent claim,
// or promotes a standalone import (generation 0) into its first deployment.
// A different deployment/resource receives a terminal conflict.
func (ResourceEventOwnerObj) Claim(ctx restate.ObjectContext, owner eventing.ResourceEventOwner) (eventing.ResourceOwnerClaimResult, error) {
	if err := normalizeAndValidateOwner(restate.Key(ctx), &owner); err != nil {
		return eventing.ResourceOwnerClaimResult{}, restate.TerminalError(err, 400)
	}
	current, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return eventing.ResourceOwnerClaimResult{}, err
	}
	if current == nil {
		restate.Set(ctx, resourceEventOwnerStateKey, owner)
		return eventing.ResourceOwnerClaimResult{Changed: true}, nil
	}
	if sameLogicalOwner(*current, owner) {
		previous := *current
		if previous == owner {
			return eventing.ResourceOwnerClaimResult{}, nil
		}
		restate.Set(ctx, resourceEventOwnerStateKey, owner)
		return eventing.ResourceOwnerClaimResult{Changed: true, Previous: &previous}, nil
	}
	// A standalone import deliberately has generation 0. Its first managed
	// deployment may promote that claim while preserving the existing driver
	// state. Serialization on this object ensures only one deployment wins.
	if current.Generation == 0 && owner.Generation > 0 {
		previous := *current
		restate.Set(ctx, resourceEventOwnerStateKey, owner)
		return eventing.ResourceOwnerClaimResult{Changed: true, Previous: &previous}, nil
	}
	return eventing.ResourceOwnerClaimResult{}, restate.TerminalError(fmt.Errorf(
		"resource %s/%s is already owned by deployment %q resource %q",
		owner.ResourceKind, owner.ResourceKey, current.StreamKey, current.ResourceName,
	), 409)
}

// Restore conditionally reverses a successful Claim. It is used when claiming
// a multi-resource plan fails part-way through. The expected claimant must
// still own the identity, so rollback cannot erase a later transfer.
func (ResourceEventOwnerObj) Restore(ctx restate.ObjectContext, req eventing.ResourceOwnerRestoreRequest) error {
	if err := normalizeAndValidateOwner(restate.Key(ctx), &req.Expected); err != nil {
		return restate.TerminalError(err, 400)
	}
	if req.Previous != nil {
		if err := normalizeAndValidateOwner(restate.Key(ctx), req.Previous); err != nil {
			return restate.TerminalError(fmt.Errorf("invalid previous owner: %w", err), 400)
		}
	}
	current, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return err
	}
	if ownersEqual(current, req.Previous) {
		return nil
	}
	if current == nil || *current != req.Expected {
		return restate.TerminalError(fmt.Errorf("resource ownership changed before claim rollback"), 409)
	}
	if req.Previous == nil {
		restate.Clear(ctx, resourceEventOwnerStateKey)
		return nil
	}
	restate.Set(ctx, resourceEventOwnerStateKey, *req.Previous)
	return nil
}

// Transfer atomically changes the deployment/resource name owning one identity.
func (ResourceEventOwnerObj) Transfer(ctx restate.ObjectContext, req eventing.ResourceOwnerTransferRequest) error {
	if err := normalizeAndValidateOwner(restate.Key(ctx), &req.From); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid source owner: %w", err), 400)
	}
	if err := normalizeAndValidateOwner(restate.Key(ctx), &req.To); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid destination owner: %w", err), 400)
	}
	current, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return err
	}
	if current != nil && *current == req.To {
		return nil
	}
	if current == nil || *current != req.From {
		return restate.TerminalError(fmt.Errorf("resource is no longer owned by the expected source"), 409)
	}
	restate.Set(ctx, resourceEventOwnerStateKey, req.To)
	return nil
}

// Release conditionally removes an ownership claim. A stale deployment cannot
// clear a claim that has already moved to another owner.
func (ResourceEventOwnerObj) Release(ctx restate.ObjectContext, expected eventing.ResourceEventOwner) error {
	if err := normalizeAndValidateOwner(restate.Key(ctx), &expected); err != nil {
		return restate.TerminalError(err, 400)
	}
	current, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	if *current != expected {
		return restate.TerminalError(fmt.Errorf(
			"refusing to release resource owned by deployment %q resource %q",
			current.StreamKey, current.ResourceName,
		), 409)
	}
	restate.Clear(ctx, resourceEventOwnerStateKey)
	return nil
}

// ImportStandalone claims and imports a generation-zero resource while holding
// the exclusive ownership-object lock. If the driver import fails, the prior
// claim is restored before another ownership operation can run.
func (o ResourceEventOwnerObj) ImportStandalone(ctx restate.ObjectContext, req StandaloneImportRequest) (types.ImportResponse, error) {
	owner := req.Owner
	if err := normalizeAndValidateOwner(restate.Key(ctx), &owner); err != nil {
		return types.ImportResponse{}, restate.TerminalError(err, 400)
	}
	if owner.Generation != 0 || owner.StreamKey != owner.ResourceKey {
		return types.ImportResponse{}, restate.TerminalError(fmt.Errorf("standalone imports require a generation-zero self-owned identity"), 400)
	}
	if strings.TrimSpace(req.Account) == "" {
		return types.ImportResponse{}, restate.TerminalError(fmt.Errorf("account is required"), 400)
	}
	if o.providers == nil {
		return types.ImportResponse{}, fmt.Errorf("resource owner service has no provider registry")
	}

	current, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return types.ImportResponse{}, err
	}
	var previous *eventing.ResourceEventOwner
	switch {
	case current == nil:
		restate.Set(ctx, resourceEventOwnerStateKey, owner)
	case sameLogicalOwner(*current, owner) && current.Generation == 0:
		copy := *current
		previous = &copy
		if *current != owner {
			restate.Set(ctx, resourceEventOwnerStateKey, owner)
		}
	default:
		return types.ImportResponse{}, restate.TerminalError(fmt.Errorf(
			"resource %s/%s is already owned by deployment %q resource %q",
			owner.ResourceKind, owner.ResourceKey, current.StreamKey, current.ResourceName,
		), 409)
	}

	adapter, err := o.providers.Get(owner.ResourceKind)
	if err != nil {
		restoreStandaloneOwner(ctx, previous)
		return types.ImportResponse{}, restate.TerminalError(err, 400)
	}
	status, outputs, err := adapter.Import(ctx, owner.ResourceKey, strings.TrimSpace(req.Account), req.Ref)
	if err != nil {
		restoreStandaloneOwner(ctx, previous)
		return types.ImportResponse{}, err
	}
	return types.ImportResponse{Key: owner.ResourceKey, Status: status, Outputs: outputs}, nil
}

func restoreStandaloneOwner(ctx restate.ObjectContext, previous *eventing.ResourceEventOwner) {
	if previous == nil {
		restate.Clear(ctx, resourceEventOwnerStateKey)
		return
	}
	restate.Set(ctx, resourceEventOwnerStateKey, *previous)
}

// DeleteStandalone deletes a generation-zero import while holding the
// exclusive ownership-object lock. A deployment cannot promote or move the
// identity between the ownership check and the driver result.
func (o ResourceEventOwnerObj) DeleteStandalone(ctx restate.ObjectContext, req types.DeleteResourceRequest) error {
	resourceKind := strings.TrimSpace(req.Kind)
	resourceKey := strings.TrimSpace(req.Key)
	identityKey, err := eventing.ResourceIdentityKey(resourceKind, resourceKey)
	if err != nil {
		return restate.TerminalError(err, 400)
	}
	if identityKey != strings.TrimSpace(restate.Key(ctx)) {
		return restate.TerminalError(fmt.Errorf("resource identity does not match ownership object key"), 400)
	}
	owner, err := restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
	if err != nil {
		return err
	}
	if owner == nil {
		return restate.TerminalError(fmt.Errorf("resource %s/%s is not tracked; import it before deleting through Praxis", resourceKind, resourceKey), 404)
	}
	if owner.Generation != 0 || owner.StreamKey != resourceKey {
		return restate.TerminalError(fmt.Errorf(
			"resource %s/%s is managed by deployment %q as %q; remove it through that deployment",
			resourceKind, resourceKey, owner.StreamKey, owner.ResourceName,
		), 409)
	}
	if o.providers == nil {
		return fmt.Errorf("resource owner service has no provider registry")
	}
	adapter, err := o.providers.Get(resourceKind)
	if err != nil {
		return restate.TerminalError(err, 400)
	}
	invocation, err := adapter.Delete(ctx, resourceKey)
	if err != nil {
		return fmt.Errorf("dispatch standalone delete for %s/%s: %w", resourceKind, resourceKey, err)
	}
	if err := invocation.Done(); err != nil {
		return fmt.Errorf("delete standalone resource %s/%s: %w", resourceKind, resourceKey, err)
	}
	restate.Clear(ctx, resourceEventOwnerStateKey)
	return nil
}

func normalizeAndValidateOwner(objectKey string, owner *eventing.ResourceEventOwner) error {
	if owner == nil {
		return fmt.Errorf("owner is required")
	}
	owner.ResourceKey = strings.TrimSpace(owner.ResourceKey)
	owner.StreamKey = strings.TrimSpace(owner.StreamKey)
	owner.ResourceName = strings.TrimSpace(owner.ResourceName)
	owner.ResourceKind = strings.TrimSpace(owner.ResourceKind)
	identityKey, err := eventing.ResourceIdentityKey(owner.ResourceKind, owner.ResourceKey)
	if err != nil {
		return err
	}
	if identityKey != strings.TrimSpace(objectKey) {
		return fmt.Errorf("owner identity does not match ownership object key")
	}
	if owner.StreamKey == "" {
		return fmt.Errorf("stream key is required")
	}
	if owner.ResourceName == "" {
		return fmt.Errorf("resource name is required")
	}
	return nil
}

func sameLogicalOwner(left, right eventing.ResourceEventOwner) bool {
	return left.ResourceKey == right.ResourceKey &&
		left.ResourceKind == right.ResourceKind &&
		left.StreamKey == right.StreamKey &&
		left.ResourceName == right.ResourceName
}

func ownersEqual(left, right *eventing.ResourceEventOwner) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// Get returns the current ownership mapping for this resource key, or nil if
// the resource is not tracked by any deployment.
func (ResourceEventOwnerObj) Get(ctx restate.ObjectSharedContext, _ restate.Void) (*eventing.ResourceEventOwner, error) {
	return restate.Get[*eventing.ResourceEventOwner](ctx, resourceEventOwnerStateKey)
}

// ResourceEventBridge is a stateless Restate Service that translates
// driver-reported events (keyed by resource key) into deployment-scoped
// CloudEvents (keyed by deployment key).
type ResourceEventBridge struct{}

// ServiceName returns the Restate service name for the resource event bridge.
func (ResourceEventBridge) ServiceName() string {
	return eventing.ResourceEventBridgeServiceName
}

// ReportDrift receives a drift report from a driver, looks up the resource's
// owning deployment via ResourceEventOwnerObj, and emits the appropriate drift
// CloudEvent (detected, corrected, or external_delete) through the EventBus.
//
// If the resource has no owner mapping (e.g. it was removed from all deployments),
// the event is silently dropped with a warning log.
func (ResourceEventBridge) ReportDrift(ctx restate.Context, req eventing.DriftReportRequest) error {
	resourceKey := strings.TrimSpace(req.ResourceKey)
	if resourceKey == "" {
		return restate.TerminalError(fmt.Errorf("resource key is required"), 400)
	}
	resourceKind := strings.TrimSpace(req.ResourceKind)
	if resourceKind == "" {
		return restate.TerminalError(fmt.Errorf("resource kind is required"), 400)
	}
	identityKey, err := eventing.ResourceIdentityKey(resourceKind, resourceKey)
	if err != nil {
		return restate.TerminalError(err, 400)
	}
	owner, err := restate.Object[*eventing.ResourceEventOwner](ctx, eventing.ResourceEventOwnerServiceName, identityKey, "Get").Request(restate.Void{})
	if err != nil {
		return err
	}
	if owner == nil {
		ctx.Log().Warn("skipping drift event without ownership mapping", "resourceKey", resourceKey, "eventType", req.EventType)
		return nil
	}

	var event cloudevents.Event
	var buildErr error
	streamKey := owner.StreamKey
	workspace := owner.Workspace
	generation := owner.Generation
	resourceName := owner.ResourceName

	switch strings.TrimSpace(req.EventType) {
	case eventing.DriftEventDetected:
		event, buildErr = NewDriftDetectedEvent(streamKey, workspace, generation, resourceName, resourceKind, req.Error)
	case eventing.DriftEventCorrected:
		event, buildErr = NewDriftCorrectedEvent(streamKey, workspace, generation, resourceName, resourceKind)
	case eventing.DriftEventExternalDelete:
		event, buildErr = NewDriftExternalDeleteEvent(streamKey, workspace, generation, resourceName, resourceKind, req.Error)
	default:
		return restate.TerminalError(fmt.Errorf("unsupported drift event type %q", req.EventType), 400)
	}
	if buildErr != nil {
		return buildErr
	}
	if err := EmitCloudEvent(ctx, event); err != nil {
		return err
	}
	if strings.TrimSpace(req.EventType) != eventing.DriftEventExternalDelete {
		return nil
	}
	status, err := restate.Object[types.StatusResponse](
		ctx, resourceKind, resourceKey, "GetStatus",
	).Request(restate.Void{})
	if err != nil {
		return err
	}
	_, err = restate.Object[RecoveryResult](
		ctx, DeploymentStateServiceName, streamKey, "HandleExternalDelete",
	).Request(ExternalDeleteRequest{
		ResourceName: resourceName,
		Mode:         status.Mode,
		Error:        req.Error,
	})
	return err
}
