// Package orchestrator implements the Praxis deployment orchestration engine.
//
// The orchestrator coordinates multi-resource deployments using Restate's durable
// execution framework. It provides three core workflows:
//
//   - DeploymentWorkflow (apply): dispatches resources in DAG dependency order,
//     hydrating cross-resource expressions at dispatch time and tracking each
//     resource through its provisioning lifecycle.
//   - DeploymentDeleteWorkflow: tears down resources in reverse topological
//     order, respecting lifecycle.preventDestroy policies.
//   - DeploymentRollbackWorkflow: selectively deletes only resources that were
//     successfully provisioned (determined from the event store), leaving
//     previously-stable resources untouched.
//
// Durable state is split between Restate Workflows (run-once, keyed by
// invocation) and Virtual Objects (persistent, keyed by deployment). The
// DeploymentState virtual object is the authoritative lifecycle record;
// workflows are transient execution vehicles that read and write it.
//
// All state transitions emit structured CloudEvents through an EventBus →
// EventStore pipeline. Notification sinks (webhooks, Restate RPC) subscribe to
// these events with per-sink filtering and a built-in circuit breaker.
//
// Key subsystems:
//
//   - DAG Scheduler: the dispatch loop consults dag.Schedule to find resources
//     whose dependencies are satisfied, dispatches them in parallel via provider
//     adapters, and awaits completions using Restate's WaitFirst.
//   - Expression Hydrator: resolves "resources.<name>.outputs.<field>" references
//     just before dispatch, writing typed values back into the resource spec.
//   - Event Pipeline: CloudEvents flow through EventBus (validation + sequencing),
//     EventStore (chunked per-deployment persistence), and SinkRouter (fan-out
//     delivery with retries and circuit breaker).
//   - Retention: workspace-scoped GC prunes old events from stores on a
//     configurable schedule (maxAge and maxEvents caps).
package orchestrator

import (
	"encoding/json"
	"time"

	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/pkg/types"
)

const (
	// DeploymentWorkflowServiceName is the public Restate workflow name used for
	// apply and re-apply orchestration runs.
	DeploymentWorkflowServiceName = "DeploymentWorkflow"

	// DeploymentDeleteWorkflowServiceName is the dedicated workflow used for
	// asynchronous delete flows.
	DeploymentDeleteWorkflowServiceName = "DeploymentDeleteWorkflow"

	// DeploymentRollbackWorkflowServiceName is the dedicated workflow used for
	// rollback flows that delete only resources proven ready by the event store.
	DeploymentRollbackWorkflowServiceName = "DeploymentRollbackWorkflow"

	// StateMoveWorkflowServiceName durably coordinates cross-deployment moves.
	StateMoveWorkflowServiceName = "StateMoveWorkflow"

	// StateMoveCoordinatorServiceName serializes opposite-direction state moves
	// before either deployment object lock is acquired.
	StateMoveCoordinatorServiceName = "StateMoveCoordinator"

	// DeploymentStateServiceName is the Restate Virtual Object that stores the
	// durable per-deployment lifecycle record.
	DeploymentStateServiceName = "DeploymentStateObj"

	// DeploymentIndexServiceName is the fixed-key listing object.
	DeploymentIndexServiceName = "DeploymentIndex"

	// EventBusServiceName is the CloudEvents entrypoint used by producers.
	EventBusServiceName = "EventBus"

	// DeploymentEventStoreServiceName stores CloudEvents in chunked per-deployment streams.
	DeploymentEventStoreServiceName = "DeploymentEventStore"

	// SinkRouterServiceName fan-outs stored events to configured sinks.
	SinkRouterServiceName = "SinkRouter"

	// SinkDeliveryOutboxServiceName durably serializes delivery for one sink and deployment.
	SinkDeliveryOutboxServiceName = "SinkDeliveryOutbox"

	// NotificationSinkConfigServiceName stores registered notification sinks.
	NotificationSinkConfigServiceName = "NotificationSinkConfig"

	// DeploymentIndexGlobalKey is the well-known key used by DeploymentIndex.
	DeploymentIndexGlobalKey = "global"

	// EventBusGlobalKey is the fixed key used by the event bus object.
	EventBusGlobalKey = "global"

	// StateMoveCoordinatorGlobalKey is the one lock used for cross-deployment
	// moves. Moves are rare and must not acquire deployment locks in opposite
	// directions.
	StateMoveCoordinatorGlobalKey = "global"

	// NotificationSinkConfigGlobalKey is the fixed key used by sink configuration.
	NotificationSinkConfigGlobalKey = "global"

	// SystemEventRetentionScope is the synthetic workspace used to schedule
	// retention for global system streams that are absent from DeploymentIndex.
	SystemEventRetentionScope = "__system__"

	// ResourceIndexServiceName is the Restate Virtual Object for cross-deployment resource queries.
	ResourceIndexServiceName = "ResourceIndex"

	// ResourceIndexGlobalKey is the well-known key used by ResourceIndex.
	ResourceIndexGlobalKey = "global"
)

// DeploymentPlan is the input accepted by DeploymentWorkflow.Run.
//
// The command service builds this after template evaluation, SSM resolution,
// DAG validation, and canonical key construction. By the time the workflow sees
// it, the plan is already a deployment-specific execution contract.
type DeploymentPlan struct {
	// Key is the stable deployment identifier. The DeploymentState virtual object
	// uses this as its key.
	Key string `json:"key"`

	// Account is the resolved AWS account name for all provider operations in
	// this deployment.
	Account string `json:"account,omitempty"`

	// AccountID is the stable identity behind Account. Individual resources
	// may override both fields through spec.account.
	AccountID string `json:"accountId,omitempty"`

	// Resources contains the fully rendered resource documents and their
	// dependency metadata.
	Resources []PlanResource `json:"resources"`

	// Variables is the template-level variable map. The dispatch-time expression
	// hydrator receives it alongside collected dependency outputs.
	Variables map[string]any `json:"variables,omitempty"`

	// CreatedAt records when the apply request entered orchestration.
	CreatedAt time.Time `json:"createdAt"`

	// TemplatePath is preserved for operator visibility.
	TemplatePath string `json:"templatePath,omitempty"`

	// Workspace is the workspace name associated with this deployment.
	Workspace string `json:"workspace,omitempty"`

	// ForceReplace lists template-local resource names that should be deleted
	// and re-provisioned regardless of plan diff results.
	ForceReplace []string `json:"forceReplace,omitempty"`

	// AllowReplace, when true, instructs the workflow to automatically
	// replace any resource whose driver returns an explicit 412
	// replacement-required error. The resource is deleted and then re-provisioned.
	// Resources with lifecycle.preventDestroy are still protected.
	AllowReplace bool `json:"allowReplace,omitempty"`

	// RequiresApproval suspends the workflow in AwaitingApproval before any
	// resource is dispatched; an operator must approve or reject. Stamped at
	// submit time from the target workspace's Protected flag.
	RequiresApproval bool `json:"requiresApproval,omitempty"`

	// RemoveMissing records that this apply owns removal of resources omitted
	// from the previous accepted generation. The actual removal set is computed
	// under DeploymentStateObj's exclusive lock and stored in PendingRemovals.
	RemoveMissing bool `json:"removeMissing,omitempty"`

	// OrphanRemoved makes omitted resources relinquish Praxis management while
	// retaining the provider resource. Their driver state is still cleared so a
	// delayed reconcile cannot recreate the old desired state.
	OrphanRemoved bool `json:"orphanRemoved,omitempty"`

	// MaxParallelism limits the number of concurrent resource operations.
	// Zero means unlimited.
	MaxParallelism int `json:"maxParallelism,omitempty"`

	// RetryConfig is the deployment-wide default retry policy.
	RetryConfig *RetryConfig `json:"retryConfig,omitempty"`
}

// RetryConfig is the deployment-wide default resource retry policy.
type RetryConfig struct {
	MaxRetries int           `json:"maxRetries"`
	BaseDelay  time.Duration `json:"baseDelay"`
	MaxDelay   time.Duration `json:"maxDelay"`
}

// PlanResource is one resource entry inside a deployment plan.
type PlanResource struct {
	// Name is the template-local resource name.
	Name string `json:"name"`

	// Kind selects the typed provider adapter and underlying driver service.
	Kind string `json:"kind"`

	// Account is the credential alias selected for this resource.
	Account string `json:"account"`

	// AccountID is the stable AWS identity used in Key.
	AccountID string `json:"accountId"`

	// DriverService is a diagnostic field that records the target driver service
	// name chosen by the command layer.
	DriverService string `json:"driverService"`

	// Key is the canonical Restate object key for the concrete driver instance.
	Key string `json:"key"`

	// Spec is the fully rendered resource document. It may still contain
	// unresolved dispatch-time expressions until dependencies complete.
	Spec json.RawMessage `json:"spec"`

	// Dependencies lists template-local resources that must complete before this
	// resource can be hydrated and dispatched.
	Dependencies []string `json:"dependencies"`

	// Expressions records the exact JSON paths that need dispatch-time
	// hydration from dependency outputs.
	Expressions map[string]string `json:"expressions,omitempty"`

	// Lifecycle holds optional resource-level lifecycle rules parsed from the
	// template. Nil when the template does not declare a lifecycle block.
	Lifecycle *types.LifecyclePolicy `json:"lifecycle,omitempty"`
}

// StandaloneImportRequest is handled by ResourceEventOwnerObj so the ownership
// claim and the driver import execute under one exclusive Virtual Object lock.
// This prevents a deployment from promoting the generation-zero claim while
// the import is still reading and persisting provider state.
type StandaloneImportRequest struct {
	Owner   eventing.ResourceEventOwner `json:"owner"`
	Account string                      `json:"account"`
	Ref     types.ImportRef             `json:"ref"`
}

// DeploymentState is the durable per-deployment lifecycle record stored in the
// DeploymentState virtual object.
//
// This type is intentionally workflow-agnostic. Apply and delete workflows both
// read and write it, while the CLI and other clients can query it through
// shared handlers without coupling to workflow internals.
// GenerationRecord summarizes one apply generation for the deployment history
// index. FinalStatus is empty while the generation is still in flight and is
// stamped by Finalize; only generations that finished Complete are valid
// point-in-time rollback targets.
type GenerationRecord struct {
	Generation   int64                  `json:"generation"`
	CreatedAt    time.Time              `json:"createdAt"`
	FinalStatus  types.DeploymentStatus `json:"finalStatus,omitempty"`
	Resources    int                    `json:"resources"`
	TemplatePath string                 `json:"templatePath,omitempty"`
}

// ApprovalGate records the durable awakeable an AwaitingApproval deployment
// is suspended on. The command service's Approve/Reject handlers resolve the
// awakeable by this ID; the gate is cleared on the next status transition.
type ApprovalGate struct {
	AwakeableID string    `json:"awakeableId"`
	RequestedAt time.Time `json:"requestedAt"`
}

type DeploymentState struct {
	Key          string                    `json:"key"`
	Account      string                    `json:"account,omitempty"`
	AccountID    string                    `json:"accountId,omitempty"`
	Workspace    string                    `json:"workspace,omitempty"`
	Status       types.DeploymentStatus    `json:"status"`
	TemplatePath string                    `json:"templatePath,omitempty"`
	Resources    map[string]*ResourceState `json:"resources"`
	// PendingRemovals are resources accepted for removal by this generation but
	// not yet cleaned up. They retain the prior ownership tuple until the
	// workflow completes the provider action, making failures recoverable.
	PendingRemovals []PendingRemoval          `json:"pendingRemovals,omitempty"`
	Outputs         map[string]map[string]any `json:"outputs"`
	Error           string                    `json:"error,omitempty"`
	Cancelled       bool                      `json:"cancelled,omitempty"`
	Approval        *ApprovalGate             `json:"approval,omitempty"`
	Generation      int64                     `json:"generation"`
	CreatedAt       time.Time                 `json:"createdAt"`
	UpdatedAt       time.Time                 `json:"updatedAt"`
}

// ResourceState is the deployment-scoped view of one resource during
// orchestration.
type ResourceState struct {
	Name              string                         `json:"name"`
	Kind              string                         `json:"kind"`
	Account           string                         `json:"account"`
	AccountID         string                         `json:"accountId"`
	DriverService     string                         `json:"driverService,omitempty"`
	Key               string                         `json:"key"`
	DependsOn         []string                       `json:"dependsOn,omitempty"`
	Status            types.DeploymentResourceStatus `json:"status"`
	Error             string                         `json:"error,omitempty"`
	Lifecycle         *types.LifecyclePolicy         `json:"lifecycle,omitempty"`
	PriorReady        bool                           `json:"priorReady,omitempty"`
	Conditions        []types.Condition              `json:"conditions,omitempty"`
	RecoveryStartedAt *time.Time                     `json:"recoveryStartedAt,omitempty"`
	RecoveryDeadline  *time.Time                     `json:"recoveryDeadline,omitempty"`
	RecoveryAttempts  int                            `json:"recoveryAttempts,omitempty"`
}

// PendingRemoval retains enough information to safely finish a removal after a
// failed or retried apply. Owner is the claim held by the prior generation and
// must only be released after the provider action (or orphan state clear).
type PendingRemoval struct {
	Resource ResourceState               `json:"resource"`
	Owner    eventing.ResourceEventOwner `json:"owner"`
	Orphan   bool                        `json:"orphan,omitempty"`
}

// DeploymentResult is the final workflow output returned from both apply and
// delete workflows.
type DeploymentResult struct {
	Key            string                     `json:"key"`
	Status         types.DeploymentStatus     `json:"status"`
	Resources      []types.DeploymentResource `json:"resources"`
	Outputs        map[string]map[string]any  `json:"outputs"`
	Error          string                     `json:"error,omitempty"`
	ResourceErrors map[string]string          `json:"resourceErrors,omitempty"`
}

// ResourceUpdate updates one resource entry inside DeploymentState.
type ResourceUpdate struct {
	Name       string                         `json:"name"`
	Status     types.DeploymentResourceStatus `json:"status"`
	Error      string                         `json:"error,omitempty"`
	Outputs    map[string]any                 `json:"outputs,omitempty"`
	Conditions []types.Condition              `json:"conditions,omitempty"`
}

// StatusUpdate moves the deployment as a whole into a new lifecycle phase such
// as Running or Deleting.
type StatusUpdate struct {
	Status    types.DeploymentStatus `json:"status"`
	Error     string                 `json:"error,omitempty"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

// BeginDeleteRequest binds a delete operation to the generation inspected by
// the command handler before it was dispatched asynchronously.
type BeginDeleteRequest struct {
	Generation int64     `json:"generation"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// FinalizeRequest records a terminal deployment state.
type FinalizeRequest struct {
	Status    types.DeploymentStatus `json:"status"`
	Error     string                 `json:"error,omitempty"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

// MoveResourceRequest renames a resource within a deployment or moves it to
// another deployment. Only allowed when the deployment is in a terminal state
// (Complete, Failed, Cancelled).
type MoveResourceRequest struct {
	// ResourceName is the current template-local resource name.
	ResourceName string `json:"resourceName"`
	// NewName is the new template-local resource name. If empty, the existing
	// name is preserved (useful for cross-deployment moves combined with a
	// destination deployment key on the caller).
	NewName string `json:"newName,omitempty"`
}

// CrossDeploymentMoveRequest is executed while the source deployment object
// is exclusively locked. SourceGeneration makes an operation specific to the
// deployment revision the caller inspected.
type CrossDeploymentMoveRequest struct {
	ResourceName     string `json:"resourceName"`
	DestDeployment   string `json:"destDeployment"`
	NewName          string `json:"newName,omitempty"`
	SourceGeneration int64  `json:"sourceGeneration"`
}

// TransferredResource is the source payload accepted atomically by the
// destination deployment. Outputs move with state; dependencies do not cross
// deployment boundaries.
type TransferredResource struct {
	SourceDeployment   string         `json:"sourceDeployment"`
	SourceWorkspace    string         `json:"sourceWorkspace,omitempty"`
	SourceGeneration   int64          `json:"sourceGeneration"`
	SourceResourceName string         `json:"sourceResourceName"`
	Resource           ResourceState  `json:"resource"`
	Outputs            map[string]any `json:"outputs,omitempty"`
}

// DeleteRequest is the input payload accepted by DeploymentDeleteWorkflow.Run.
type DeleteRequest struct {
	DeploymentKey string `json:"deploymentKey"`

	// Generation is the deployment generation inspected by the command handler.
	// It prevents a delayed delete workflow from changing a newer apply.
	Generation int64 `json:"generation"`

	// Force overrides lifecycle.preventDestroy protection on resources.
	Force bool `json:"force,omitempty"`

	// Orphan leaves resources running in the provider and only removes Praxis
	// management state when supported by lifecycle deletion policies.
	Orphan bool `json:"orphan,omitempty"`

	// Parallelism limits concurrent delete operations. Zero means unlimited.
	Parallelism int `json:"parallelism,omitempty"`
}

// ReconcileAllRequest triggers reconciliation for every resource in a
// deployment.
type ReconcileAllRequest struct {
	Force bool `json:"force,omitempty"`
}

// ReconcileAllResponse reports how many resource reconcile requests were sent.
type ReconcileAllResponse struct {
	Triggered int      `json:"triggered"`
	Skipped   []string `json:"skipped,omitempty"`
}

// ExternalDeleteRequest asks Core to handle replacement after a driver reports
// that its provider resource no longer exists.
type ExternalDeleteRequest struct {
	ResourceName string     `json:"resourceName"`
	Mode         types.Mode `json:"mode,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// RecoveryResult reports whether Core started a DAG replay or deliberately
// left the resource waiting for an explicit apply.
type RecoveryResult struct {
	Started bool   `json:"started"`
	Manual  bool   `json:"manual"`
	Reason  string `json:"reason,omitempty"`
}

// RollbackResource identifies a single resource that was successfully provisioned
// (according to the event store) and should be torn down during rollback.
// The Sequence field records the event store sequence number of the last
// resource.ready event, used to sort resources by most-recently-provisioned-first.
type RollbackResource struct {
	Sequence int64  `json:"sequence"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RollbackPlan lists the resources eligible for rollback deletion, ordered by
// reverse provisioning sequence. The event store builds this by scanning
// resource.ready events and selecting the latest per resource name.
type RollbackPlan struct {
	DeploymentKey string             `json:"deploymentKey"`
	Resources     []RollbackResource `json:"resources,omitempty"`
}

// EventStorePruneRequest controls per-deployment event pruning during retention
// sweeps. Events older than Before or exceeding MaxEvents are pruned.
type EventStorePruneRequest struct {
	Before    time.Time `json:"before,omitzero"`
	MaxEvents int       `json:"maxEvents,omitempty"`
}

// EventStorePruneResult reports the outcome of a single deployment's event
// store prune operation, including how many events and chunks were removed.
type EventStorePruneResult struct {
	DeploymentKey   string `json:"deploymentKey"`
	PrunedEvents    int    `json:"prunedEvents"`
	PrunedChunks    int    `json:"prunedChunks"`
	RemainingEvents int64  `json:"remainingEvents"`
}

// RetentionSweepRequest triggers a workspace-scoped retention sweep. The sweep
// iterates all deployments in the workspace and prunes their event stores
// according to the workspace's retention policy.
type RetentionSweepRequest struct {
	Workspace string `json:"workspace"`
}

// RetentionSweepResult summarises one complete retention sweep across a workspace.
type RetentionSweepResult struct {
	Workspace          string   `json:"workspace"`
	DeploymentsScanned int      `json:"deploymentsScanned"`
	DeploymentsPruned  int      `json:"deploymentsPruned"`
	PrunedEvents       int      `json:"prunedEvents"`
	PrunedChunks       int      `json:"prunedChunks"`
	FailedDeployments  []string `json:"failedDeployments,omitempty"`
}
