// deployment_state.go implements the DeploymentState Restate Virtual Object.
//
// Virtual Objects in Restate are durable, key-addressed entities with
// exclusive-writer semantics. Each deployment gets its own DeploymentStateObj
// instance keyed by the deployment key. The object stores the full lifecycle
// record (status, resource states, outputs, cancel flag) and survives across
// workflow generations.
//
// Handlers are partitioned by access pattern:
//   - Mutating handlers (ObjectContext): InitDeployment, SetStatus, UpdateResource,
//     Finalize, RequestCancel, MoveResource, RemoveResource, AddResource.
//   - Read-only handlers (ObjectSharedContext): GetState, GetDetail, IsCancelled.
//     These can run concurrently without blocking writers.
package orchestrator

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/dag"
	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/pkg/types"
)

// DeploymentStateObj is the durable, per-deployment source of truth.
//
// The object survives across workflow runs. That is the key architectural split
// between lifecycle state and workflow execution: workflows are run-once per key,
// while deployments need a persistent record that supports re-apply, delete, and
// direct reads by the CLI or future automation.
type DeploymentStateObj struct{}

// ServiceName overrides the default reflected service name so the object can be
// addressed through the stable contract surface.
func (DeploymentStateObj) ServiceName() string {
	return DeploymentStateServiceName
}

// InitDeployment creates or re-initializes the durable deployment record.
//
// Re-apply semantics:
//
//   - The first apply starts at generation 1.
//   - A later apply against the same deployment key increments the generation.
//   - Resource statuses are reset to Pending, previous outputs are cleared, and
//     the cancel flag is dropped.
//
// historyRetentionLimit bounds how many generation snapshots are kept per
// deployment. Older snapshots are pruned on each new apply; pruned
// generations can no longer be rollback targets.
const historyRetentionLimit = 10

// planSnapshotKey is the per-generation K/V key holding that generation's
// full DeploymentPlan. Keeping snapshots out of the "state" key mirrors the
// event store's keyed-chunk pattern and keeps state reads small.
func planSnapshotKey(generation int64) string {
	return fmt.Sprintf("plan-gen-%d", generation)
}

func planResourceOwner(
	deploymentKey string,
	workspace string,
	generation int64,
	resource PlanResource,
) eventing.ResourceEventOwner {
	return eventing.ResourceEventOwner{
		ResourceKey:  resource.Key,
		StreamKey:    deploymentKey,
		Workspace:    workspace,
		Generation:   generation,
		ResourceName: resource.Name,
		ResourceKind: resource.Kind,
	}
}

func stateResourceOwner(state *DeploymentState, resource *ResourceState) eventing.ResourceEventOwner {
	if state == nil || resource == nil {
		return eventing.ResourceEventOwner{}
	}
	return eventing.ResourceEventOwner{
		ResourceKey:  resource.Key,
		StreamKey:    state.Key,
		Workspace:    state.Workspace,
		Generation:   state.Generation,
		ResourceName: resource.Name,
		ResourceKind: resource.Kind,
	}
}

// pendingRemovalsForPlan derives the omitted resources from the state held by
// this exclusive object. It deliberately carries already-pending removals over
// a failed re-apply so a retry cannot discard the only record of a provider
// resource and its ownership claim.
func pendingRemovalsForPlan(existing *DeploymentState, desired []PlanResource, removeMissing bool) []PendingRemoval {
	if existing == nil {
		return nil
	}

	active := make(map[string]bool, len(desired))
	for i := range desired {
		identity, err := eventing.ResourceIdentityKey(desired[i].Kind, desired[i].Key)
		if err == nil {
			active[identity] = true
		}
	}

	byIdentity := make(map[string]PendingRemoval, len(existing.PendingRemovals)+len(existing.Resources))
	for i := range existing.PendingRemovals {
		pending := existing.PendingRemovals[i]
		identity, err := eventing.ResourceIdentityKey(pending.Resource.Kind, pending.Resource.Key)
		if err != nil || active[identity] {
			// A reintroduced identity is adopted by the incoming generation's
			// claim, so it must no longer be removed.
			continue
		}
		byIdentity[identity] = pending
	}
	if removeMissing {
		desiredByName := make(map[string]PlanResource, len(desired))
		for i := range desired {
			desiredByName[desired[i].Name] = desired[i]
		}
		for _, name := range sortedResourceNames(existing.Resources) {
			resource := existing.Resources[name]
			if resource == nil {
				continue
			}
			if replacement, ok := desiredByName[name]; ok && replacement.Kind == resource.Kind && replacement.Key == resource.Key {
				continue
			}
			identity, err := eventing.ResourceIdentityKey(resource.Kind, resource.Key)
			if err != nil || active[identity] {
				continue
			}
			byIdentity[identity] = PendingRemoval{
				Resource: cloneResourceState(*resource),
				Owner:    stateResourceOwner(existing, resource),
				Orphan:   shouldOrphanRemovedResource(resource),
			}
		}
	}
	return orderPendingRemovals(byIdentity)
}

func shouldOrphanRemovedResource(resource *ResourceState) bool {
	if resource == nil {
		return false
	}
	if resource.Lifecycle != nil && resource.Lifecycle.DeletionPolicy == types.DeletionPolicyOrphan {
		return true
	}
	switch resource.Status {
	case types.DeploymentResourcePending, types.DeploymentResourceDeleted, types.DeploymentResourceOrphaned:
		return true
	default:
		return false
	}
}

func cloneResourceState(resource ResourceState) ResourceState {
	resource.DependsOn = append([]string(nil), resource.DependsOn...)
	resource.Conditions = append([]types.Condition(nil), resource.Conditions...)
	resource.Lifecycle = cloneLifecyclePolicy(resource.Lifecycle)
	return resource
}

func cloneLifecyclePolicy(input *types.LifecyclePolicy) *types.LifecyclePolicy {
	if input == nil {
		return nil
	}
	cloned := *input
	cloned.IgnoreChanges = append([]string(nil), input.IgnoreChanges...)
	if input.Retry != nil {
		retry := *input.Retry
		if input.Retry.MaxRetries != nil {
			value := *input.Retry.MaxRetries
			retry.MaxRetries = &value
		}
		cloned.Retry = &retry
	}
	if input.Timeouts != nil {
		timeouts := *input.Timeouts
		cloned.Timeouts = &timeouts
	}
	if input.Wait != nil {
		wait := *input.Wait
		if input.Wait.Enabled != nil {
			value := *input.Wait.Enabled
			wait.Enabled = &value
		}
		cloned.Wait = &wait
	}
	if input.Recovery != nil {
		recovery := *input.Recovery
		cloned.Recovery = &recovery
	}
	return &cloned
}

// orderPendingRemovals deletes dependents before their dependencies. The
// fallback is deterministic for malformed historical dependency data; plan
// validation prevents that path for newly accepted plans.
func orderPendingRemovals(byIdentity map[string]PendingRemoval) []PendingRemoval {
	if len(byIdentity) == 0 {
		return nil
	}
	byNodeID := make(map[string]PendingRemoval, len(byIdentity))
	byGenerationAndName := make(map[string]string, len(byIdentity))
	for identity := range byIdentity {
		pending := byIdentity[identity]
		nodeID := pendingRemovalNodeID(identity, pending)
		byNodeID[nodeID] = pending
		byGenerationAndName[pendingRemovalDependencyID(pending, pending.Resource.Name)] = nodeID
	}
	nodes := make([]*types.ResourceNode, 0, len(byNodeID))
	for nodeID := range byNodeID {
		pending := byNodeID[nodeID]
		dependencies := make([]string, 0, len(pending.Resource.DependsOn))
		for _, dependency := range pending.Resource.DependsOn {
			if dependencyNodeID, ok := byGenerationAndName[pendingRemovalDependencyID(pending, dependency)]; ok {
				dependencies = append(dependencies, dependencyNodeID)
			}
		}
		nodes = append(nodes, &types.ResourceNode{Name: nodeID, Kind: pending.Resource.Kind, Key: pending.Resource.Key, Dependencies: dependencies})
	}
	graph, err := dag.NewGraph(nodes)
	if err == nil {
		ordered := make([]PendingRemoval, 0, len(byNodeID))
		for _, nodeID := range graph.ReverseTopo() {
			ordered = append(ordered, byNodeID[nodeID])
		}
		return ordered
	}
	nodeIDs := make([]string, 0, len(byNodeID))
	for nodeID := range byNodeID {
		nodeIDs = append(nodeIDs, nodeID)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(nodeIDs)))
	ordered := make([]PendingRemoval, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		ordered = append(ordered, byNodeID[nodeID])
	}
	return ordered
}

func pendingRemovalNodeID(identity string, pending PendingRemoval) string {
	return fmt.Sprintf("%s\x00%s", pendingRemovalDependencyID(pending, pending.Resource.Name), identity)
}

func pendingRemovalDependencyID(pending PendingRemoval, name string) string {
	return fmt.Sprintf("%s\x00%d\x00%s", pending.Owner.StreamKey, pending.Owner.Generation, name)
}

func (DeploymentStateObj) InitDeployment(ctx restate.ObjectContext, plan DeploymentPlan) (int64, error) {
	if err := ValidateDeploymentPlan(restate.Key(ctx), plan); err != nil {
		return 0, restate.TerminalError(err, 400)
	}
	existing, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return 0, err
	}

	// Authoritative submit guard. The command service performs the same check
	// before submitting, but that read-then-init sequence is racy across
	// concurrent applies; this handler is exclusive per deployment key, so
	// re-checking here makes the guard atomic with initialization.
	if existing != nil {
		switch existing.Status {
		case types.DeploymentDeleting:
			return 0, restate.TerminalError(
				fmt.Errorf("deployment %q is currently deleting; wait for deletion to complete", restate.Key(ctx)), 409)
		case types.DeploymentRunning, types.DeploymentPending:
			return 0, restate.TerminalError(
				fmt.Errorf("deployment %q is currently %s; wait for completion, cancel, or delete before re-applying", restate.Key(ctx), existing.Status), 409)
		case types.DeploymentAwaitingApproval:
			return 0, restate.TerminalError(
				fmt.Errorf("deployment %q is awaiting approval; approve or reject it before re-applying", restate.Key(ctx)), 409)
		}
	}

	// generation tracks how many times this deployment key has been applied.
	// Generation 1 = first apply; each re-apply increments it. This enables
	// events to be correlated with the specific apply run that produced them.
	generation := int64(1)
	if existing != nil {
		generation = existing.Generation + 1
	}

	resources := make(map[string]*ResourceState, len(plan.Resources))
	for i := range plan.Resources {
		resource := &plan.Resources[i]
		dependsOn := append([]string(nil), resource.Dependencies...)
		sort.Strings(dependsOn)

		// Mark resources that existed in the prior generation as PriorReady
		// so the workflow can distinguish "Provisioning" (create) from
		// "Updating" (re-apply of an existing resource).
		priorReady := false
		if existing != nil {
			if prev, ok := existing.Resources[resource.Name]; ok {
				priorReady = prev.Status == types.DeploymentResourceReady || prev.Status == types.DeploymentResourceError
			}
		}

		resources[resource.Name] = &ResourceState{
			Name:          resource.Name,
			Kind:          resource.Kind,
			Account:       resource.Account,
			AccountID:     resource.AccountID,
			DriverService: resource.DriverService,
			Key:           resource.Key,
			DependsOn:     dependsOn,
			Status:        types.DeploymentResourcePending,
			Lifecycle:     resource.Lifecycle,
			PriorReady:    priorReady,
		}
	}

	// Acquire every resource claim before committing deployment state. Sorting
	// by ownership-object key ensures two overlapping plans contend on the same
	// first identity rather than each acquiring a disjoint subset. If any claim
	// conflicts, restore all claims changed by this initialization.
	claimOrder := append([]PlanResource(nil), plan.Resources...)
	sort.Slice(claimOrder, func(i, j int) bool {
		left, _ := eventing.ResourceIdentityKey(claimOrder[i].Kind, claimOrder[i].Key)
		right, _ := eventing.ResourceIdentityKey(claimOrder[j].Kind, claimOrder[j].Key)
		return left < right
	})
	type changedClaim struct {
		owner    eventing.ResourceEventOwner
		previous *eventing.ResourceEventOwner
	}
	changed := make([]changedClaim, 0, len(claimOrder))
	for i := range claimOrder {
		owner := planResourceOwner(restate.Key(ctx), plan.Workspace, generation, claimOrder[i])
		result, claimErr := claimResourceOwner(ctx, owner)
		if claimErr != nil {
			for j := range slices.Backward(changed) {
				if restoreErr := restoreResourceOwner(ctx, changed[j].owner, changed[j].previous); restoreErr != nil {
					return 0, fmt.Errorf("claim resource ownership: %w; restore prior claim: %w", claimErr, restoreErr)
				}
			}
			return 0, claimErr
		}
		if result.Changed {
			changed = append(changed, changedClaim{owner: owner, previous: result.Previous})
		}
	}

	pendingRemovals := pendingRemovalsForPlan(existing, plan.Resources, plan.RemoveMissing)
	if plan.OrphanRemoved {
		for i := range pendingRemovals {
			pendingRemovals[i].Orphan = true
		}
	}

	state := &DeploymentState{
		Key:             restate.Key(ctx),
		Account:         plan.Account,
		AccountID:       plan.AccountID,
		Workspace:       plan.Workspace,
		Status:          types.DeploymentPending,
		TemplatePath:    plan.TemplatePath,
		Resources:       resources,
		PendingRemovals: pendingRemovals,
		Outputs:         make(map[string]map[string]any, len(plan.Resources)),
		Generation:      generation,
		CreatedAt:       plan.CreatedAt,
		UpdatedAt:       plan.CreatedAt,
	}
	restate.Set(ctx, "state", state)

	// Record this generation in the deployment history: the full plan as a
	// per-generation snapshot (the replay source for point-in-time rollback)
	// plus a bounded index entry. FinalStatus is stamped later by Finalize.
	restate.Set(ctx, planSnapshotKey(generation), plan)
	history, err := restate.Get[[]GenerationRecord](ctx, "history")
	if err != nil {
		return 0, err
	}
	history = append(history, GenerationRecord{
		Generation:   generation,
		CreatedAt:    plan.CreatedAt,
		Resources:    len(plan.Resources),
		TemplatePath: plan.TemplatePath,
	})
	for len(history) > historyRetentionLimit {
		restate.Clear(ctx, planSnapshotKey(history[0].Generation))
		history = history[1:]
	}
	restate.Set(ctx, "history", history)

	return generation, nil
}

// SetStatus moves the deployment as a whole into a non-terminal lifecycle stage.
//
// Apply workflows use this to record Running, and delete workflows use it to
// record Deleting. Final terminal states go through Finalize.
func (DeploymentStateObj) SetStatus(ctx restate.ObjectContext, update StatusUpdate) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	state.Status = update.Status
	state.Error = update.Error
	state.UpdatedAt = update.UpdatedAt
	if update.Status != types.DeploymentAwaitingApproval {
		// Any onward transition retires the approval gate.
		state.Approval = nil
	}
	restate.Set(ctx, "state", state)
	return nil
}

// AwaitApproval parks the deployment behind an approval gate: status moves to
// AwaitingApproval and the workflow's awakeable ID is recorded so the
// command service's Approve/Reject handlers can resolve it.
func (DeploymentStateObj) AwaitApproval(ctx restate.ObjectContext, gate ApprovalGate) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	state.Status = types.DeploymentAwaitingApproval
	state.Approval = &gate
	state.UpdatedAt = gate.RequestedAt
	restate.Set(ctx, "state", state)
	return nil
}

// UpdateResource applies one resource-level status update.
func (DeploymentStateObj) UpdateResource(ctx restate.ObjectContext, update ResourceUpdate) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	resource, ok := state.Resources[update.Name]
	if !ok {
		return restate.TerminalError(fmt.Errorf("resource %q not found in deployment %q", update.Name, restate.Key(ctx)), 404)
	}

	now, err := currentTime(ctx)
	if err != nil {
		return err
	}

	resource.Status = update.Status
	resource.Error = update.Error
	if update.Conditions != nil {
		resource.Conditions = append([]types.Condition(nil), update.Conditions...)
	}
	if update.Outputs != nil {
		state.Outputs[update.Name] = update.Outputs
	}
	if update.Status == types.DeploymentResourceReady {
		resource.RecoveryStartedAt = nil
		resource.RecoveryDeadline = nil
		resource.RecoveryAttempts = 0
	}
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	return nil
}

// Finalize records a terminal deployment status such as Complete, Failed,
// Deleted, or Cancelled.
func (DeploymentStateObj) Finalize(ctx restate.ObjectContext, final FinalizeRequest) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	if final.Status == types.DeploymentDeleted {
		// Release every claim before publishing Deleted. If a conditional
		// release fails, callers must continue to see the prior lifecycle state
		// rather than a terminal state that still owns resources.
		for _, name := range sortedResourceNames(state.Resources) {
			resource := state.Resources[name]
			if resource == nil || resource.Key == "" {
				continue
			}
			if err := releaseResourceOwner(ctx, stateResourceOwner(state, resource)); err != nil {
				return err
			}
		}
	}

	state.Status = final.Status
	state.Error = final.Error
	state.UpdatedAt = final.UpdatedAt
	restate.Set(ctx, "state", state)

	// Stamp the terminal status onto this generation's history record so the
	// rollback machinery can tell known-good generations from failed ones.
	history, err := restate.Get[[]GenerationRecord](ctx, "history")
	if err != nil {
		return err
	}
	for i := range history {
		if history[i].Generation == state.Generation {
			history[i].FinalStatus = final.Status
			restate.Set(ctx, "history", history)
			break
		}
	}

	return nil
}

// ListGenerations returns the bounded per-deployment apply history, newest
// last. Shared handler: reads never block in-flight applies.
func (DeploymentStateObj) ListGenerations(ctx restate.ObjectSharedContext) ([]GenerationRecord, error) {
	history, err := restate.Get[[]GenerationRecord](ctx, "history")
	if err != nil {
		return nil, err
	}
	return history, nil
}

// GetPlanSnapshot returns the stored DeploymentPlan for one generation, or a
// terminal 404 when the generation never existed or was pruned by retention.
func (DeploymentStateObj) GetPlanSnapshot(ctx restate.ObjectSharedContext, generation int64) (*DeploymentPlan, error) {
	plan, err := restate.Get[*DeploymentPlan](ctx, planSnapshotKey(generation))
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, restate.TerminalError(fmt.Errorf(
			"deployment %q has no stored plan for generation %d (only the most recent %d generations are retained)",
			restate.Key(ctx), generation, historyRetentionLimit), 404)
	}
	return plan, nil
}

// RequestCancel sets the durable cancel flag. The apply workflow polls this
// flag between dispatch cycles and stops scheduling new work when it becomes
// true.
func (DeploymentStateObj) RequestCancel(ctx restate.ObjectContext, _ restate.Void) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	now, err := currentTime(ctx)
	if err != nil {
		return err
	}

	state.Cancelled = true
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	return nil
}

// BeginDelete starts a distinct delete operation. It consumes an apply
// cancellation only while atomically moving to Deleting, so the delete workflow
// does not mistake a completed apply cancellation for a request to cancel the
// delete itself. A later RequestCancel while Deleting remains a real delete
// cancellation and is observed by the workflow.
func (DeploymentStateObj) BeginDelete(ctx restate.ObjectContext, request BeginDeleteRequest) (*DeploymentState, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	if request.Generation <= 0 || request.Generation != state.Generation {
		return nil, restate.TerminalError(fmt.Errorf("deployment %q changed from generation %d before delete could begin", restate.Key(ctx), request.Generation), 409)
	}
	switch state.Status {
	case types.DeploymentComplete, types.DeploymentFailed, types.DeploymentCancelled, types.DeploymentDeleted:
	default:
		return nil, restate.TerminalError(fmt.Errorf("deployment %q is %s; delete cannot begin until the current operation is terminal", restate.Key(ctx), state.Status), 409)
	}
	state.Status = types.DeploymentDeleting
	state.Error = ""
	state.Cancelled = false
	state.Approval = nil
	state.UpdatedAt = request.UpdatedAt
	restate.Set(ctx, "state", state)
	return state, nil
}

// CompletePendingRemoval releases the prior generation's claim only after the
// workflow has completed its provider delete or orphan state clear. Keeping
// this mutation inside DeploymentStateObj makes retries safe and prevents a
// failed removal from becoming an unowned, unrecoverable resource.
func (DeploymentStateObj) CompletePendingRemoval(ctx restate.ObjectContext, completed PendingRemoval) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	index := -1
	for i := range state.PendingRemovals {
		if state.PendingRemovals[i].Owner == completed.Owner {
			index = i
			break
		}
	}
	if index < 0 {
		return nil
	}
	if err := releaseResourceOwner(ctx, completed.Owner); err != nil {
		return err
	}
	state.PendingRemovals = append(state.PendingRemovals[:index], state.PendingRemovals[index+1:]...)
	now, err := currentTime(ctx)
	if err != nil {
		return err
	}
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	if current := state.Resources[completed.Resource.Name]; current != nil {
		return nil
	}
	return removeResourceIndex(ctx, state.Key, completed.Resource.Name)
}

// GetState returns the full durable deployment record.
func (DeploymentStateObj) GetState(ctx restate.ObjectSharedContext, _ restate.Void) (*DeploymentState, error) {
	return restate.Get[*DeploymentState](ctx, "state")
}

// GetDetail projects the durable state into the public deployment detail shape.
func (DeploymentStateObj) GetDetail(ctx restate.ObjectSharedContext, _ restate.Void) (*types.DeploymentDetail, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, nil
	}

	resources := stateResourcesToPublic(state)

	var errorCode types.ErrorCode
	if state.Status == types.DeploymentFailed && state.Error != "" {
		// Determine whether the failure occurred during a delete or provision flow.
		// If any resource reached Deleting or Deleted status, the deployment was in
		// a delete workflow when it failed.
		isDeleteFailure := false
		for _, rs := range state.Resources {
			if rs.Status == types.DeploymentResourceDeleting || rs.Status == types.DeploymentResourceDeleted {
				isDeleteFailure = true
				break
			}
		}
		if isDeleteFailure {
			errorCode = types.ErrCodeDeleteFailed
		} else {
			errorCode = types.ErrCodeProvisionFailed
		}
	}

	var resourceErrors map[string]string
	for _, rs := range state.Resources {
		if rs.Error != "" {
			if resourceErrors == nil {
				resourceErrors = make(map[string]string)
			}
			resourceErrors[rs.Name] = rs.Error
		}
	}

	return &types.DeploymentDetail{
		Key:            state.Key,
		Generation:     state.Generation,
		Status:         state.Status,
		Workspace:      state.Workspace,
		TemplatePath:   state.TemplatePath,
		Resources:      resources,
		Error:          state.Error,
		ErrorCode:      errorCode,
		ResourceErrors: resourceErrors,
		CreatedAt:      state.CreatedAt,
		UpdatedAt:      state.UpdatedAt,
	}, nil
}

// IsCancelled reads the durable cancel flag.
func (DeploymentStateObj) IsCancelled(ctx restate.ObjectSharedContext, _ restate.Void) (bool, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return false, err
	}
	if state == nil {
		return false, nil
	}
	return state.Cancelled, nil
}

// ReconcileAll fans out Reconcile calls to every eligible resource in the
// deployment.
func (DeploymentStateObj) ReconcileAll(ctx restate.ObjectContext, req ReconcileAllRequest) (ReconcileAllResponse, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return ReconcileAllResponse{}, err
	}
	if state == nil {
		return ReconcileAllResponse{}, restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}

	var (
		triggered int
		skipped   []string
	)
	// Sorted order keeps the journaled ObjectSend calls deterministic on replay.
	for _, name := range sortedResourceNames(state.Resources) {
		resource := state.Resources[name]
		if resource == nil {
			continue
		}
		if !req.Force {
			switch resource.Status {
			case types.DeploymentResourcePending, types.DeploymentResourceSkipped, types.DeploymentResourceDeleted, types.DeploymentResourceOrphaned:
				skipped = append(skipped, name)
				continue
			}
		}
		serviceName := resource.DriverService
		if serviceName == "" {
			serviceName = resource.Kind
		}
		restate.ObjectSend(ctx, serviceName, resource.Key, "Reconcile").Send(types.ReconcileRequest{})
		triggered++
	}
	sort.Strings(skipped)
	return ReconcileAllResponse{Triggered: triggered, Skipped: skipped}, nil
}

// HandleExternalDelete applies the deployment's recovery policy after a
// driver reports that a provider resource disappeared. Replacement is owned by
// Core: automatic mode replays the stored deployment plan so dependencies are
// rehydrated; manual mode only records the condition and waits for apply.
func (DeploymentStateObj) HandleExternalDelete(ctx restate.ObjectContext, req ExternalDeleteRequest) (RecoveryResult, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return RecoveryResult{}, err
	}
	if state == nil {
		return RecoveryResult{}, restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	resourceName := strings.TrimSpace(req.ResourceName)
	resource, ok := state.Resources[resourceName]
	if !ok || resource == nil {
		return RecoveryResult{}, restate.TerminalError(fmt.Errorf("resource %q not found in deployment %q", resourceName, restate.Key(ctx)), 404)
	}
	switch state.Status {
	case types.DeploymentPending, types.DeploymentRunning, types.DeploymentDeleting, types.DeploymentAwaitingApproval:
		return RecoveryResult{Reason: fmt.Sprintf("deployment is already %s", state.Status)}, nil
	case types.DeploymentDeleted, types.DeploymentCancelled:
		return RecoveryResult{Manual: true, Reason: fmt.Sprintf("deployment is %s", state.Status)}, nil
	}

	now, err := currentTime(ctx)
	if err != nil {
		return RecoveryResult{}, err
	}
	message := strings.TrimSpace(req.Error)
	if message == "" {
		message = fmt.Sprintf("%s was deleted outside Praxis and requires replacement", resourceName)
	}
	resource.Status = types.DeploymentResourceError
	resource.Error = message
	resource.Conditions = types.SetCondition(resource.Conditions, types.Condition{
		Type: types.ConditionReady, Status: types.ConditionFalse,
		Reason: types.ReasonReplacementRequired, Message: message,
	}, now)
	state.UpdatedAt = now

	mode, timeout, err := resolveRecoveryPolicy(resource.Lifecycle, req.Mode)
	if err != nil {
		return RecoveryResult{}, restate.TerminalError(err, 400)
	}
	if mode == types.RecoveryModeManual {
		restate.Set(ctx, "state", state)
		return RecoveryResult{Manual: true, Reason: "recovery policy waits for an explicit apply"}, nil
	}

	if resource.RecoveryStartedAt == nil {
		started := now
		resource.RecoveryStartedAt = &started
		if timeout > 0 {
			deadline := now.Add(timeout)
			resource.RecoveryDeadline = &deadline
		}
	}
	if resource.RecoveryDeadline != nil && !now.Before(*resource.RecoveryDeadline) {
		resource.Conditions = types.SetCondition(resource.Conditions, types.Condition{
			Type: types.ConditionReady, Status: types.ConditionFalse,
			Reason: types.ReasonTimedOut, Message: "automatic recovery deadline expired; waiting for an explicit apply",
		}, now)
		restate.Set(ctx, "state", state)
		return RecoveryResult{Manual: true, Reason: "automatic recovery deadline expired"}, nil
	}

	plan, err := restate.Get[*DeploymentPlan](ctx, planSnapshotKey(state.Generation))
	if err != nil {
		return RecoveryResult{}, err
	}
	if plan == nil {
		return RecoveryResult{}, restate.TerminalError(fmt.Errorf("current deployment plan is unavailable for recovery"), 409)
	}
	recoveryPlan := *plan
	recoveryPlan.Resources = append([]PlanResource(nil), plan.Resources...)
	recoveryPlan.ForceReplace = []string{resourceName}
	recoveryPlan.RequiresApproval = false
	recoveryPlan.CreatedAt = now

	resource.RecoveryAttempts++
	attempt := resource.RecoveryAttempts
	resource.Status = types.DeploymentResourcePending
	resource.Error = fmt.Sprintf("automatic recovery attempt %d scheduled: %s", attempt, message)
	resource.Conditions = types.SetCondition(resource.Conditions, types.Condition{
		Type: types.ConditionReady, Status: types.ConditionFalse,
		Reason: types.ReasonRecoveryScheduled, Message: resource.Error,
	}, now)
	state.Status = types.DeploymentPending
	state.Error = ""
	state.Cancelled = false
	restate.Set(ctx, "state", state)

	workflowID := fmt.Sprintf("%s-gen-%d-recovery-%s-%d", state.Key, state.Generation, resourceName, attempt)
	restate.WorkflowSend(ctx, DeploymentWorkflowServiceName, workflowID, "Run").Send(
		recoveryPlan,
		restate.WithIdempotencyKey(workflowID),
	)
	return RecoveryResult{Started: true, Reason: resource.Error}, nil
}

func resolveRecoveryPolicy(lifecycle *types.LifecyclePolicy, resourceMode types.Mode) (types.RecoveryMode, time.Duration, error) {
	mode := types.RecoveryModeAutomatic
	var timeout time.Duration
	if lifecycle != nil && lifecycle.Recovery != nil {
		configured := lifecycle.Recovery
		if configured.Mode != "" {
			mode = configured.Mode
		}
		if configured.Timeout != "" {
			parsed, err := time.ParseDuration(configured.Timeout)
			if err != nil || parsed <= 0 {
				return "", 0, fmt.Errorf("invalid lifecycle.recovery.timeout %q", configured.Timeout)
			}
			timeout = parsed
		}
	}
	if mode != types.RecoveryModeAutomatic && mode != types.RecoveryModeManual {
		return "", 0, fmt.Errorf("invalid lifecycle.recovery.mode %q", mode)
	}
	if resourceMode == types.ModeObserved {
		mode = types.RecoveryModeManual
	}
	return mode, timeout, nil
}

// MoveResource renames a resource within this deployment. The deployment must
// be in a terminal state (Complete, Failed, or Cancelled).
func (DeploymentStateObj) MoveResource(ctx restate.ObjectContext, req MoveResourceRequest) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	if !isTerminal(state.Status) {
		return restate.TerminalError(fmt.Errorf("deployment %q is %s; state mv requires a terminal state (Complete, Failed, Cancelled, Deleted)", restate.Key(ctx), state.Status), 409)
	}

	rs, ok := state.Resources[req.ResourceName]
	if !ok {
		return restate.TerminalError(fmt.Errorf("resource %q not found in deployment %q", req.ResourceName, restate.Key(ctx)), 404)
	}

	newName := req.NewName
	if newName == "" {
		newName = req.ResourceName
	}

	if newName != req.ResourceName {
		if _, exists := state.Resources[newName]; exists {
			return restate.TerminalError(fmt.Errorf("resource %q already exists in deployment %q", newName, restate.Key(ctx)), 409)
		}
	}

	fromOwner := stateResourceOwner(state, rs)
	toOwner := fromOwner
	toOwner.ResourceName = newName
	now, err := currentTime(ctx)
	if err != nil {
		return err
	}
	if err := transferResourceOwner(ctx, fromOwner, toOwner); err != nil {
		return err
	}

	// Remove old entry.
	delete(state.Resources, req.ResourceName)
	outputs := state.Outputs[req.ResourceName]
	delete(state.Outputs, req.ResourceName)

	// Insert under new name.
	rs.Name = newName
	// Update DependsOn references in all remaining resources.
	for _, other := range state.Resources {
		for i, dep := range other.DependsOn {
			if dep == req.ResourceName {
				other.DependsOn[i] = newName
			}
		}
		sort.Strings(other.DependsOn)
	}
	state.Resources[newName] = rs
	if outputs != nil {
		state.Outputs[newName] = outputs
	}
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	// Update the resource index: remove the old name, upsert the new one.
	if err := removeResourceIndex(ctx, state.Key, req.ResourceName); err != nil {
		return err
	}
	if err := upsertResourceIndex(ctx, ResourceIndexEntry{
		Kind:          rs.Kind,
		Key:           rs.Key,
		Account:       rs.Account,
		AccountID:     rs.AccountID,
		DeploymentKey: state.Key,
		ResourceName:  newName,
		Workspace:     state.Workspace,
		Status:        string(rs.Status),
		CreatedAt:     state.CreatedAt,
	}); err != nil {
		return err
	}
	return nil
}

// TransferResource moves one resource while this source deployment remains
// exclusively locked. The destination handler validates and commits its side,
// including the ownership transfer, before the source record is detached.
func (DeploymentStateObj) TransferResource(ctx restate.ObjectContext, req CrossDeploymentMoveRequest) (types.StateMvResponse, error) {
	sourceKey := restate.Key(ctx)
	resourceName := strings.TrimSpace(req.ResourceName)
	destinationKey := strings.TrimSpace(req.DestDeployment)
	newName := strings.TrimSpace(req.NewName)
	if resourceName == "" || destinationKey == "" {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("resource name and destination deployment are required"), 400)
	}
	if destinationKey == sourceKey {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("cross-deployment move requires a different destination"), 400)
	}
	if newName == "" {
		newName = resourceName
	}

	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return types.StateMvResponse{}, err
	}
	if state == nil {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("deployment %q not found", sourceKey), 404)
	}
	if !isTerminal(state.Status) {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("deployment %q is %s; state mv requires a terminal state (Complete, Failed, Cancelled, Deleted)", sourceKey, state.Status), 409)
	}
	if req.SourceGeneration <= 0 || req.SourceGeneration != state.Generation {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf(
			"source deployment %q generation changed: expected %d, found %d",
			sourceKey, req.SourceGeneration, state.Generation,
		), 409)
	}
	resource, ok := state.Resources[resourceName]
	if !ok {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("resource %q not found in deployment %q", resourceName, sourceKey), 404)
	}
	now, err := currentTime(ctx)
	if err != nil {
		return types.StateMvResponse{}, err
	}

	moved := *resource
	moved.Name = newName
	moved.DependsOn = nil
	payload := TransferredResource{
		SourceDeployment:   sourceKey,
		SourceWorkspace:    state.Workspace,
		SourceGeneration:   state.Generation,
		SourceResourceName: resourceName,
		Resource:           moved,
		Outputs:            state.Outputs[resourceName],
	}
	if _, err := restate.WithRequestType[TransferredResource, restate.Void](
		restate.Object[restate.Void](ctx, DeploymentStateServiceName, destinationKey, "AddTransferredResource"),
	).Request(payload); err != nil {
		return types.StateMvResponse{}, err
	}

	delete(state.Resources, resourceName)
	delete(state.Outputs, resourceName)
	for _, other := range state.Resources {
		filtered := other.DependsOn[:0]
		for _, dependency := range other.DependsOn {
			if dependency != resourceName {
				filtered = append(filtered, dependency)
			}
		}
		other.DependsOn = filtered
	}
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	if err := removeResourceIndex(ctx, sourceKey, resourceName); err != nil {
		return types.StateMvResponse{}, err
	}
	return types.StateMvResponse{
		SourceDeployment: sourceKey,
		DestDeployment:   destinationKey,
		OldName:          resourceName,
		NewName:          newName,
	}, nil
}

// AddTransferredResource is the destination half of a durable state move. It
// holds the destination lock while atomically transferring exclusive ownership
// and storing both resource state and outputs.
func (DeploymentStateObj) AddTransferredResource(ctx restate.ObjectContext, payload TransferredResource) error {
	destinationKey := restate.Key(ctx)
	if strings.TrimSpace(payload.SourceDeployment) == "" || payload.SourceDeployment == destinationKey {
		return restate.TerminalError(fmt.Errorf("valid, distinct source deployment is required"), 400)
	}
	resource := payload.Resource
	resource.Name = strings.TrimSpace(resource.Name)
	resource.Kind = strings.TrimSpace(resource.Kind)
	resource.Key = strings.TrimSpace(resource.Key)
	if resource.Name == "" || resource.Kind == "" || resource.Key == "" || payload.SourceGeneration <= 0 || strings.TrimSpace(payload.SourceResourceName) == "" {
		return restate.TerminalError(fmt.Errorf("transferred resource name, source name, kind, key, and source generation are required"), 400)
	}
	if len(resource.DependsOn) != 0 {
		return restate.TerminalError(fmt.Errorf("cross-deployment resource dependencies must be cleared"), 400)
	}

	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", destinationKey), 404)
	}
	if !isTerminal(state.Status) {
		return restate.TerminalError(fmt.Errorf("deployment %q is %s; state mv requires a terminal state (Complete, Failed, Cancelled, Deleted)", destinationKey, state.Status), 409)
	}
	if _, exists := state.Resources[resource.Name]; exists {
		return restate.TerminalError(fmt.Errorf("resource %q already exists in deployment %q", resource.Name, destinationKey), 409)
	}
	now, err := currentTime(ctx)
	if err != nil {
		return err
	}

	fromOwner := eventing.ResourceEventOwner{
		StreamKey:    payload.SourceDeployment,
		Workspace:    payload.SourceWorkspace,
		Generation:   payload.SourceGeneration,
		ResourceName: strings.TrimSpace(payload.SourceResourceName),
		ResourceKind: resource.Kind,
		ResourceKey:  resource.Key,
	}
	toOwner := eventing.ResourceEventOwner{
		StreamKey:    destinationKey,
		Workspace:    state.Workspace,
		Generation:   state.Generation,
		ResourceName: resource.Name,
		ResourceKind: resource.Kind,
		ResourceKey:  resource.Key,
	}
	if err := transferResourceOwner(ctx, fromOwner, toOwner); err != nil {
		return err
	}
	if state.Resources == nil {
		state.Resources = make(map[string]*ResourceState)
	}
	if state.Outputs == nil {
		state.Outputs = make(map[string]map[string]any)
	}
	state.Resources[resource.Name] = &resource
	if payload.Outputs != nil {
		state.Outputs[resource.Name] = payload.Outputs
	}
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	return upsertResourceIndex(ctx, ResourceIndexEntry{
		Kind:          resource.Kind,
		Key:           resource.Key,
		Account:       resource.Account,
		AccountID:     resource.AccountID,
		DeploymentKey: destinationKey,
		ResourceName:  resource.Name,
		Workspace:     state.Workspace,
		Status:        string(resource.Status),
		CreatedAt:     state.CreatedAt,
	})
}

// RemoveResource detaches a resource from this deployment and returns it.
// Used for the source side of a cross-deployment move. The deployment must be
// in a terminal state.
func (DeploymentStateObj) RemoveResource(ctx restate.ObjectContext, name string) (*ResourceState, error) {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	if !isTerminal(state.Status) {
		return nil, restate.TerminalError(fmt.Errorf("deployment %q is %s; state mv requires a terminal state (Complete, Failed, Cancelled, Deleted)", restate.Key(ctx), state.Status), 409)
	}

	rs, ok := state.Resources[name]
	if !ok {
		return nil, restate.TerminalError(fmt.Errorf("resource %q not found in deployment %q", name, restate.Key(ctx)), 404)
	}

	now, err := currentTime(ctx)
	if err != nil {
		return nil, err
	}
	if err := releaseResourceOwner(ctx, stateResourceOwner(state, rs)); err != nil {
		return nil, err
	}

	delete(state.Resources, name)
	delete(state.Outputs, name)

	// Clean up DependsOn references pointing to the removed resource.
	for _, other := range state.Resources {
		filtered := other.DependsOn[:0]
		for _, dep := range other.DependsOn {
			if dep != name {
				filtered = append(filtered, dep)
			}
		}
		other.DependsOn = filtered
	}

	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	if err := removeResourceIndex(ctx, state.Key, name); err != nil {
		return nil, err
	}
	return rs, nil
}

// AddResource inserts a resource into this deployment. Used for the destination
// side of a cross-deployment move. The deployment must be in a terminal state.
func (DeploymentStateObj) AddResource(ctx restate.ObjectContext, rs ResourceState) error {
	state, err := restate.Get[*DeploymentState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		return restate.TerminalError(fmt.Errorf("deployment %q not found", restate.Key(ctx)), 404)
	}
	if !isTerminal(state.Status) {
		return restate.TerminalError(fmt.Errorf("deployment %q is %s; state mv requires a terminal state (Complete, Failed, Cancelled, Deleted)", restate.Key(ctx), state.Status), 409)
	}
	if _, exists := state.Resources[rs.Name]; exists {
		return restate.TerminalError(fmt.Errorf("resource %q already exists in deployment %q", rs.Name, restate.Key(ctx)), 409)
	}

	now, err := currentTime(ctx)
	if err != nil {
		return err
	}

	owner := stateResourceOwner(state, &rs)
	_, err = claimResourceOwner(ctx, owner)
	if err != nil {
		return err
	}
	state.Resources[rs.Name] = &rs
	state.UpdatedAt = now
	restate.Set(ctx, "state", state)
	if err := upsertResourceIndex(ctx, ResourceIndexEntry{
		Kind:          rs.Kind,
		Key:           rs.Key,
		Account:       rs.Account,
		AccountID:     rs.AccountID,
		DeploymentKey: state.Key,
		ResourceName:  rs.Name,
		Workspace:     state.Workspace,
		Status:        string(rs.Status),
		CreatedAt:     state.CreatedAt,
	}); err != nil {
		return err
	}
	return nil
}

// isTerminal returns true for deployment statuses that allow state mutations.
func isTerminal(status types.DeploymentStatus) bool {
	switch status {
	case types.DeploymentComplete, types.DeploymentFailed, types.DeploymentCancelled, types.DeploymentDeleted:
		return true
	default:
		return false
	}
}

// sortedResourceNames returns the map keys in sorted order so loops that
// issue journaled Restate calls per resource are deterministic on replay.
func sortedResourceNames(resources map[string]*ResourceState) []string {
	names := make([]string, 0, len(resources))
	for name := range resources {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func stateResourcesToPublic(state *DeploymentState) []types.DeploymentResource {
	if state == nil || len(state.Resources) == 0 {
		return nil
	}

	names := sortedResourceNames(state.Resources)

	resources := make([]types.DeploymentResource, 0, len(names))
	for _, name := range names {
		resource := state.Resources[name]
		resources = append(resources, types.DeploymentResource{
			Name:       resource.Name,
			Kind:       resource.Kind,
			Account:    resource.Account,
			AccountID:  resource.AccountID,
			Key:        resource.Key,
			Status:     resource.Status,
			Outputs:    state.Outputs[name],
			Error:      resource.Error,
			DependsOn:  append([]string(nil), resource.DependsOn...),
			Conditions: append([]types.Condition(nil), resource.Conditions...),
		})
	}
	return resources
}
