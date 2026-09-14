package orchestrator

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/internal/restatetest"
	"github.com/shirvan/praxis/pkg/types"
)

type pendingRemovalEventBus struct{}

func (pendingRemovalEventBus) ServiceName() string { return EventBusServiceName }

func (pendingRemovalEventBus) Emit(ctx restate.ObjectContext, event cloudevents.Event) error {
	events, err := restate.Get[[]string](ctx, "events")
	if err != nil {
		return err
	}
	restate.Set(ctx, "events", append(events, event.Type()))
	return nil
}

func (pendingRemovalEventBus) Events(ctx restate.ObjectSharedContext, _ restate.Void) ([]string, error) {
	return restate.Get[[]string](ctx, "events")
}

type pendingRemovalClearBlocker struct {
	started chan struct{}
	once    sync.Once
}

func (*pendingRemovalClearBlocker) ServiceName() string { return "PendingRemovalClearBlocker" }

func (b *pendingRemovalClearBlocker) ClearState(ctx restate.ObjectContext, _ restate.Void) error {
	b.once.Do(func() { close(b.started) })
	return restate.Sleep(ctx, 100*time.Millisecond)
}

type pendingRemovalClearAdapter struct{ provider.Adapter }

func (pendingRemovalClearAdapter) ServiceName() string { return "PendingRemovalClearBlocker" }

func pendingRemovalPlan(key string, resources []PlanResource, removeMissing, orphanRemoved bool, createdAt time.Time) DeploymentPlan {
	return DeploymentPlan{
		Key: key, Account: "test", AccountID: "123456789012", Resources: resources,
		RemoveMissing: removeMissing, OrphanRemoved: orphanRemoved, CreatedAt: createdAt,
	}
}

func provisionPendingRemovalResource(t *testing.T, client *ingress.Client, resource PlanResource) {
	t.Helper()
	raw, err := json.Marshal(workflowDriftSpec{Name: resource.Name, Value: 1})
	require.NoError(t, err)
	_, err = ingress.Object[types.ProvisionRequest, workflowDriftOutput](client, resource.DriverService, resource.Key, "Provision").Request(t.Context(), types.ProvisionRequest{
		Spec: raw, Lifecycle: types.NormalizeLifecyclePolicy(resource.Lifecycle),
	})
	require.NoError(t, err)
}

func markPendingRemovalResourceReady(t *testing.T, client *ingress.Client, deploymentKey, resourceName string) {
	t.Helper()
	_, err := ingress.Object[ResourceUpdate, restate.Void](client, DeploymentStateServiceName, deploymentKey, "UpdateResource").Request(t.Context(), ResourceUpdate{
		Name: resourceName, Status: types.DeploymentResourceReady,
	})
	require.NoError(t, err)
}

func pendingRemovalEvents(t *testing.T, client *ingress.Client) []string {
	t.Helper()
	events, err := ingress.Object[restate.Void, []string](client, EventBusServiceName, EventBusGlobalKey, "Events").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	return events
}

func TestDeletePendingRemovalHonorsProtectionThenAuditsForceOverride(t *testing.T) {
	ops := &workflowDriftOps{}
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(pendingRemovalEventBus{}), restate.Reflect(NewDeploymentDeleteWorkflow(registry)),
	)
	client := env.Ingress()
	createdAt := time.Now().UTC()
	protected := &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, PreventDestroy: true}
	old := workflowDriftResourceWithLifecycle("old", protected, nil)
	current := workflowDriftResource("current")
	first := pendingRemovalPlan("pending-protection", []PlanResource{old}, false, false, createdAt)
	second := pendingRemovalPlan("pending-protection", []PlanResource{current}, true, false, createdAt.Add(time.Second))

	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, first.Key, "InitDeployment").Request(t.Context(), first)
	require.NoError(t, err)
	provisionPendingRemovalResource(t, client, old)
	markPendingRemovalResourceReady(t, client, first.Key, old.Name)
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, first.Key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentComplete, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, second.Key, "InitDeployment").Request(t.Context(), second)
	require.NoError(t, err)
	provisionPendingRemovalResource(t, client, current)
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, second.Key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentFailed, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)

	result, err := ingress.Workflow[DeleteRequest, DeploymentResult](client, DeploymentDeleteWorkflowServiceName, "pending-protection-delete", "Run").Request(t.Context(), DeleteRequest{DeploymentKey: second.Key, Generation: 2})
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentFailed, result.Status)
	assert.Zero(t, ops.deletes.Load(), "protection must reject pending removal before driver Delete")
	state, err := ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, second.Key, "GetState").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.Len(t, state.PendingRemovals, 1)
	assert.Contains(t, pendingRemovalEvents(t, client), EventTypePolicyPreventedDestroy)
	assert.Contains(t, pendingRemovalEvents(t, client), EventTypeDeploymentFailed, "cleanup failure must publish a terminal deployment failure")

	result, err = ingress.Workflow[DeleteRequest, DeploymentResult](client, DeploymentDeleteWorkflowServiceName, "pending-protection-force-delete", "Run").Request(t.Context(), DeleteRequest{DeploymentKey: second.Key, Generation: 2, Force: true})
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentDeleted, result.Status)
	assert.Equal(t, int32(1), ops.deletes.Load(), "force must delete the retained protected removal")
	state, err = ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, second.Key, "GetState").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Empty(t, state.PendingRemovals)
	assert.Contains(t, pendingRemovalEvents(t, client), EventTypeForceDeleteOverride)
}

func TestDeletePendingOrphanClearTimeoutRetainsClaimAndFailsTerminally(t *testing.T) {
	ops := &workflowDriftOps{}
	blocker := &pendingRemovalClearBlocker{started: make(chan struct{})}
	adapter := pendingRemovalClearAdapter{Adapter: workflowDriftAdapter()}
	registry, err := provider.NewRegistryWithAdapters(adapter)
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(blocker), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(pendingRemovalEventBus{}), restate.Reflect(NewDeploymentDeleteWorkflow(registry)),
	)
	client := env.Ingress()
	createdAt := time.Now().UTC()
	deleteTimeout := "20ms"
	old := workflowDriftResourceWithLifecycle("old", &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Timeouts: &types.ResourceTimeouts{Delete: deleteTimeout}}, nil)
	current := workflowDriftResource("current")
	first := pendingRemovalPlan("pending-orphan-timeout", []PlanResource{old}, false, false, createdAt)
	second := pendingRemovalPlan("pending-orphan-timeout", []PlanResource{current}, true, true, createdAt.Add(time.Second))

	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, first.Key, "InitDeployment").Request(t.Context(), first)
	require.NoError(t, err)
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, first.Key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentComplete, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, second.Key, "InitDeployment").Request(t.Context(), second)
	require.NoError(t, err)
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, second.Key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentFailed, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)

	result, err := ingress.Workflow[DeleteRequest, DeploymentResult](client, DeploymentDeleteWorkflowServiceName, "pending-orphan-timeout-delete", "Run").Request(t.Context(), DeleteRequest{DeploymentKey: second.Key, Generation: 2})
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentFailed, result.Status)
	select {
	case <-blocker.started:
	default:
		t.Fatal("orphan cleanup did not dispatch ClearState")
	}
	state, err := ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, second.Key, "GetState").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.Len(t, state.PendingRemovals, 1, "timed-out orphan cleanup must remain retryable")
	identity, err := eventing.ResourceIdentityKey(old.Kind, old.Key)
	require.NoError(t, err)
	owner, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](client, eventing.ResourceEventOwnerServiceName, identity, "Get").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, owner, "timed-out cleanup must retain ownership")
	events := pendingRemovalEvents(t, client)
	assert.Contains(t, events, EventTypeResourceTimeout)
	assert.Contains(t, events, EventTypeDeploymentFailed, "cleanup timeout must publish a terminal deployment failure")
}
