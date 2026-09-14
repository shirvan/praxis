package orchestrator

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/drivers/kernel"
	"github.com/shirvan/praxis/internal/restatetest"
	"github.com/shirvan/praxis/pkg/types"
)

type workflowDriftSpec struct {
	Name       string `json:"name"`
	Value      int    `json:"value"`
	Dependency int    `json:"dependency,omitempty"`
}

type workflowDriftOutput struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

type workflowDriftOps struct {
	values           sync.Map
	converges        atomic.Int32
	deletes          atomic.Int32
	ordinary409      atomic.Bool
	ready            atomic.Bool
	delays           sync.Map
	deleteDelays     sync.Map
	aCreated         chan struct{}
	yCreated         chan struct{}
	aCreateOnce      sync.Once
	yCreateOnce      sync.Once
	retryCreate      atomic.Bool
	retrySucceeded   chan struct{}
	retrySuccessOnce sync.Once
}

func (o *workflowDriftOps) Observe(ctx restate.ObjectContext, desired workflowDriftSpec, _ workflowDriftOutput) (kernel.Observation[workflowDriftSpec], error) {
	return restate.Run(ctx, func(restate.RunContext) (kernel.Observation[workflowDriftSpec], error) {
		value, exists := o.values.Load(desired.Name)
		if !exists {
			return kernel.Observation[workflowDriftSpec]{}, nil
		}
		return kernel.Observation[workflowDriftSpec]{Exists: true, Value: workflowDriftSpec{Name: desired.Name, Value: value.(int)}}, nil
	})
}

func (o *workflowDriftOps) Create(ctx restate.ObjectContext, desired workflowDriftSpec) (kernel.CreateResult[workflowDriftOutput], error) {
	if value, ok := o.delays.Load(desired.Name); ok {
		if err := restate.Sleep(ctx, value.(time.Duration)); err != nil {
			return kernel.CreateResult[workflowDriftOutput]{}, err
		}
	}
	return restate.Run(ctx, func(restate.RunContext) (kernel.CreateResult[workflowDriftOutput], error) {
		if desired.Name == "retry" && o.retryCreate.CompareAndSwap(true, false) {
			return kernel.CreateResult[workflowDriftOutput]{}, types.NewRetryableErrorWithDelay(fmt.Errorf("temporary create failure"), 10*time.Millisecond)
		}
		o.values.Store(desired.Name, desired.Value)
		if desired.Name == "a" && o.aCreated != nil {
			o.aCreateOnce.Do(func() { close(o.aCreated) })
		}
		if desired.Name == "y" && o.yCreated != nil {
			o.yCreateOnce.Do(func() { close(o.yCreated) })
		}
		if desired.Name == "retry" && o.retrySucceeded != nil {
			o.retrySuccessOnce.Do(func() { close(o.retrySucceeded) })
		}
		return kernel.CreateResult[workflowDriftOutput]{SeedOutputs: workflowDriftOutput{Name: desired.Name, Value: desired.Value}, Created: true}, nil
	})
}

func (o *workflowDriftOps) Converge(ctx restate.ObjectContext, desired, _ workflowDriftSpec, outputs workflowDriftOutput) (workflowDriftOutput, error) {
	return restate.Run(ctx, func(restate.RunContext) (workflowDriftOutput, error) {
		if o.ordinary409.Load() {
			return workflowDriftOutput{}, restate.TerminalError(fmt.Errorf("ordinary provider conflict"), 409)
		}
		o.converges.Add(1)
		o.values.Store(desired.Name, desired.Value)
		return outputs, nil
	})
}

func (o *workflowDriftOps) Delete(ctx restate.ObjectContext, desired workflowDriftSpec, _ workflowDriftOutput) error {
	if value, ok := o.deleteDelays.Load(desired.Name); ok {
		if err := restate.Sleep(ctx, value.(time.Duration)); err != nil {
			return err
		}
	}
	_, err := restate.Run(ctx, func(restate.RunContext) (restate.Void, error) {
		o.deletes.Add(1)
		o.values.Delete(desired.Name)
		return restate.Void{}, nil
	})
	return err
}

func (o *workflowDriftOps) Import(ctx restate.ObjectContext, ref types.ImportRef) (kernel.Observation[workflowDriftSpec], error) {
	return o.Observe(ctx, workflowDriftSpec{Name: ref.ResourceID}, workflowDriftOutput{})
}

func workflowDriftDriver(ops *workflowDriftOps) *kernel.Driver[workflowDriftSpec, workflowDriftOutput, workflowDriftSpec] {
	return kernel.MustNew(kernel.Descriptor[workflowDriftSpec, workflowDriftOutput, workflowDriftSpec]{
		ServiceName:  "WorkflowDriftDriver",
		Capabilities: kernel.Capabilities{Declared: true, Delete: true, Readiness: true},
		Operations:   ops,
		Prepare:      func(_ restate.ObjectContext, spec workflowDriftSpec) (workflowDriftSpec, error) { return spec, nil },
		Validate: func(spec workflowDriftSpec) error {
			if spec.Name == "" {
				return fmt.Errorf("name is required")
			}
			return nil
		},
		DesiredFromObserved: func(_ types.ImportRef, observed workflowDriftSpec) workflowDriftSpec { return observed },
		OutputsFromObserved: func(observed workflowDriftSpec, _ workflowDriftOutput) workflowDriftOutput {
			return workflowDriftOutput{Name: observed.Name, Value: observed.Value}
		},
		HasDrift: func(desired, observed workflowDriftSpec) bool { return desired.Value != observed.Value },
		FieldDiffs: func(desired, observed workflowDriftSpec) []types.FieldDiff {
			if desired.Value == observed.Value {
				return nil
			}
			return []types.FieldDiff{{Path: "value", OldValue: observed.Value, NewValue: desired.Value}}
		},
		CheckReadiness: func(observed workflowDriftSpec) kernel.ReadinessResult {
			if observed.Name == "a" && !ops.ready.Load() {
				return kernel.ReadinessResult{Phase: kernel.ReadinessPending, Message: "a is still starting"}
			}
			return kernel.ReadinessResult{Phase: kernel.ReadinessReady}
		},
	})
}

func workflowDriftAdapter() *provider.GenericAdapter[workflowDriftSpec, workflowDriftOutput, workflowDriftSpec] {
	return provider.NewGenericAdapter(provider.GenericDescriptor[workflowDriftSpec, workflowDriftOutput, workflowDriftSpec]{
		Kind:  "WorkflowDriftDriver",
		Scope: provider.KeyScopeGlobal,
		DecodeSpec: func(raw json.RawMessage, name string) (workflowDriftSpec, error) {
			var spec workflowDriftSpec
			if err := json.Unmarshal(raw, &spec); err != nil {
				return workflowDriftSpec{}, err
			}
			spec.Name = name
			return spec, nil
		},
		KeyFromSpec: func(spec workflowDriftSpec, _ string) (string, error) { return spec.Name, nil },
		ImportKey:   func(_, id string) (string, error) { return id, nil },
		PrepareSpec: func(spec workflowDriftSpec, _ string, _ string) workflowDriftSpec { return spec },
		NormalizeOutputs: func(output workflowDriftOutput) map[string]any {
			return map[string]any{"name": output.Name, "value": output.Value}
		},
		PlanIdentity: func(workflowDriftSpec, workflowDriftOutput) (string, bool) { return "", false },
		DiffFields:   func(workflowDriftSpec, workflowDriftSpec, workflowDriftOutput) []types.FieldDiff { return nil },
	}, nil)
}

type workflowReadinessBlocker struct {
	started chan struct{}
	once    sync.Once
}

func (*workflowReadinessBlocker) ServiceName() string { return "WorkflowReadinessBlocker" }

func (b *workflowReadinessBlocker) CheckStatus(ctx restate.Context, key string) (provider.WaitReadyResult, error) {
	if strings.HasSuffix(key, "~a") {
		b.once.Do(func() { close(b.started) })
		if err := restate.Sleep(ctx, 250*time.Millisecond); err != nil {
			return provider.WaitReadyResult{}, err
		}
	}
	return provider.WaitReadyResult{Ready: true, Outputs: map[string]any{"value": 1}}, nil
}

type workflowBlockingReadinessAdapter struct {
	*provider.GenericAdapter[workflowDriftSpec, workflowDriftOutput, workflowDriftSpec]
}

type workflowBlockingReadinessProbe struct {
	future restate.ResponseFuture[provider.WaitReadyResult]
}

func (p *workflowBlockingReadinessProbe) Future() restate.Future { return p.future }

func (p *workflowBlockingReadinessProbe) Result() (provider.WaitReadyResult, bool, error) {
	result, err := p.future.Response()
	return result, true, err
}

func (a *workflowBlockingReadinessAdapter) BeginReadiness(ctx restate.Context, key string) provider.ReadinessProbe {
	future := restate.WithRequestType[string, provider.WaitReadyResult](
		restate.Service[provider.WaitReadyResult](ctx, "WorkflowReadinessBlocker", "CheckStatus"),
	).RequestFuture(key)
	return &workflowBlockingReadinessProbe{future: future}
}

type workflowDriftEventBus struct{}

func (workflowDriftEventBus) ServiceName() string                                 { return EventBusServiceName }
func (workflowDriftEventBus) Emit(restate.ObjectContext, cloudevents.Event) error { return nil }

func workflowDriftResource(name string) PlanResource {
	return workflowDriftResourceWithLifecycle(name, nil, nil)
}

func workflowDriftResourceWithLifecycle(name string, lifecycle *types.LifecyclePolicy, dependencies []string) PlanResource {
	if lifecycle != nil {
		normalized := types.NormalizeLifecyclePolicy(lifecycle)
		lifecycle = &normalized
	}
	key, err := provider.ScopeKey("123456789012", name)
	if err != nil {
		panic(err)
	}
	value := map[string]any{"value": 1}
	expressions := map[string]string(nil)
	if len(dependencies) > 0 {
		value["dependency"] = fmt.Sprintf("${resources.%s.outputs.value}", dependencies[0])
		expressions = map[string]string{"spec.dependency": fmt.Sprintf("resources.%s.outputs.value", dependencies[0])}
	}
	doc := map[string]any{
		"apiVersion": "praxis.io/alpha",
		"kind":       "WorkflowDriftDriver",
		"metadata":   map[string]any{"name": name},
		"spec":       value,
	}
	if lifecycle != nil {
		doc["lifecycle"] = lifecycle
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return PlanResource{
		Name: name, Kind: "WorkflowDriftDriver", DriverService: "WorkflowDriftDriver", Account: "test", AccountID: "123456789012", Key: key, Lifecycle: lifecycle, Dependencies: dependencies, Expressions: expressions,
		Spec: raw,
	}
}

func TestWorkflowRepairsLiveDriftDespiteReadyStoredInputs(t *testing.T) {
	ops := &workflowDriftOps{}
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentWorkflow(registry)),
	)
	client := env.Ingress()

	seedAndApply := func(t *testing.T, key, resourceName string, allowReplace bool) DeploymentResult {
		resource := workflowDriftResource(resourceName)
		plan := DeploymentPlan{Key: key, Account: "test", AccountID: "123456789012", Resources: []PlanResource{resource}, CreatedAt: time.Now().UTC(), AllowReplace: allowReplace}
		_, err := ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, key, "InitDeployment").Request(t.Context(), plan)
		require.NoError(t, err)
		raw, _ := json.Marshal(workflowDriftSpec{Name: resourceName, Value: 1})
		_, err = ingress.Object[types.ProvisionRequest, workflowDriftOutput](client, "WorkflowDriftDriver", resource.Key, "Provision").Request(t.Context(), types.ProvisionRequest{Spec: raw, Lifecycle: types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto}})
		require.NoError(t, err)
		_, err = ingress.Object[ResourceUpdate, restate.Void](client, DeploymentStateServiceName, key, "UpdateResource").Request(t.Context(), ResourceUpdate{Name: resourceName, Status: types.DeploymentResourceReady})
		require.NoError(t, err)
		_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentComplete, UpdatedAt: time.Now().UTC()})
		require.NoError(t, err)
		ops.values.Store(resourceName, 2) // live provider drift; stored desired input remains value=1.
		result, err := ingress.Workflow[DeploymentPlan, DeploymentResult](client, DeploymentWorkflowServiceName, key+"-apply", "Run").Request(t.Context(), plan)
		require.NoError(t, err)
		return result
	}

	result := seedAndApply(t, "drift-repair", "drift", false)
	assert.Equal(t, types.DeploymentComplete, result.Status)
	value, _ := ops.values.Load("drift")
	assert.Equal(t, 1, value, "Provision must observe and converge live drift")
	assert.Positive(t, ops.converges.Load())

	ops.ordinary409.Store(true)
	result = seedAndApply(t, "ordinary-conflict", "conflict", true)
	assert.Equal(t, types.DeploymentFailed, result.Status)
	assert.Zero(t, ops.deletes.Load(), "allowReplace must not delete for an ordinary 409")
}

func TestWorkflowSchedulesIndependentBranchWhileReadinessIsPending(t *testing.T) {
	ops := &workflowDriftOps{aCreated: make(chan struct{}), yCreated: make(chan struct{})}
	ops.delays.Store("a", 3*time.Second)
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentWorkflow(registry)),
	)
	client := env.Ingress()
	// maxWait begins once a has entered the readiness phase, not when its
	// long-running Provision was originally dispatched.
	wait := &types.ResourceWaitPolicy{PollInterval: "10ms", MaxWait: "2s"}
	lifecycle := &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: wait, Timeouts: &types.ResourceTimeouts{Create: "15s"}}
	a := workflowDriftResourceWithLifecycle("a", lifecycle, nil)
	z := workflowDriftResourceWithLifecycle("z", lifecycle, nil)
	y := workflowDriftResourceWithLifecycle("y", lifecycle, []string{"z"})
	plan := DeploymentPlan{Key: "readiness-scheduler", Account: "test", AccountID: "123456789012", Resources: []PlanResource{a, z, y}, CreatedAt: time.Now().UTC()}
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, plan.Key, "InitDeployment").Request(t.Context(), plan)
	require.NoError(t, err)

	advanced := make(chan bool, 1)
	released := make(chan error, 1)
	go func() {
		select {
		case <-ops.aCreated:
		case <-time.After(10 * time.Second):
			released <- fmt.Errorf("pending resource a was never provisioned")
			return
		}
		select {
		case <-ops.yCreated:
			advanced <- true
		case <-time.After(10 * time.Second):
			advanced <- false
		}
		ops.ready.Store(true)
		_, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, "WorkflowDriftDriver", a.Key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
		released <- err
	}()

	result, err := ingress.Workflow[DeploymentPlan, DeploymentResult](client, DeploymentWorkflowServiceName, "readiness-scheduler-apply", "Run").Request(t.Context(), plan)
	require.NoError(t, err)
	require.NoError(t, <-released)
	assert.True(t, <-advanced, "z's dependent must be dispatched while a is pending readiness")
	assert.Equal(t, types.DeploymentComplete, result.Status)
}

func TestWorkflowWakesRetryWhileIndependentProvisionIsInFlight(t *testing.T) {
	ops := &workflowDriftOps{}
	ops.delays.Store("slow", 3*time.Second)
	ops.retrySucceeded = make(chan struct{})
	ops.retryCreate.Store(true)
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentWorkflow(registry)),
	)
	client := env.Ingress()
	waitDisabled := false
	lifecycle := &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: &types.ResourceWaitPolicy{Enabled: &waitDisabled}}
	plan := DeploymentPlan{
		Key: "retry-wakeup", Account: "test", AccountID: "123456789012",
		Resources: []PlanResource{
			workflowDriftResourceWithLifecycle("retry", lifecycle, nil),
			workflowDriftResourceWithLifecycle("slow", lifecycle, nil),
		},
		RetryConfig: &RetryConfig{MaxRetries: 1, BaseDelay: 10 * time.Millisecond, MaxDelay: 10 * time.Millisecond},
		CreatedAt:   time.Now().UTC(),
	}
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, plan.Key, "InitDeployment").Request(t.Context(), plan)
	require.NoError(t, err)

	type workflowResult struct {
		result DeploymentResult
		err    error
	}
	resultCh := make(chan workflowResult, 1)
	go func() {
		result, runErr := ingress.Workflow[DeploymentPlan, DeploymentResult](client, DeploymentWorkflowServiceName, "retry-wakeup-apply", "Run").Request(t.Context(), plan)
		resultCh <- workflowResult{result: result, err: runErr}
	}()
	select {
	case <-ops.retrySucceeded:
	case <-time.After(2 * time.Second):
		t.Fatal("retry was blocked by the independent slow provision")
	}
	_, slowCompleted := ops.values.Load("slow")
	assert.False(t, slowCompleted, "independent slow provision completed before retry wakeup")
	result := <-resultCh
	require.NoError(t, result.err)
	assert.Equal(t, types.DeploymentComplete, result.result.Status)
}

func TestWorkflowSchedulesAroundBlockedReadinessStatus(t *testing.T) {
	ops := &workflowDriftOps{yCreated: make(chan struct{})}
	blocker := &workflowReadinessBlocker{started: make(chan struct{})}
	registry, err := provider.NewRegistryWithAdapters(&workflowBlockingReadinessAdapter{GenericAdapter: workflowDriftAdapter()})
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(blocker), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentWorkflow(registry)),
	)
	client := env.Ingress()
	a := workflowDriftResource("a")
	z := workflowDriftResource("z")
	y := workflowDriftResourceWithLifecycle("y", nil, []string{"z"})
	plan := DeploymentPlan{Key: "blocked-readiness", Account: "test", AccountID: "123456789012", Resources: []PlanResource{a, z, y}, CreatedAt: time.Now().UTC()}
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, plan.Key, "InitDeployment").Request(t.Context(), plan)
	require.NoError(t, err)

	advanced := make(chan bool, 1)
	go func() {
		select {
		case <-blocker.started:
		case <-time.After(time.Second):
			advanced <- false
			return
		}
		select {
		case <-ops.yCreated:
			advanced <- true
		case <-time.After(150 * time.Millisecond):
			advanced <- false
		}
	}()

	result, err := ingress.Workflow[DeploymentPlan, DeploymentResult](client, DeploymentWorkflowServiceName, "blocked-readiness-apply", "Run").Request(t.Context(), plan)
	require.NoError(t, err)
	assert.True(t, <-advanced, "a blocked readiness status read must not prevent z from releasing y")
	assert.Equal(t, types.DeploymentComplete, result.Status)
}

func TestWorkflowProvisionDeadlineStartsAtDispatch(t *testing.T) {
	ops := &workflowDriftOps{}
	ops.delays.Store("a", 150*time.Millisecond)
	ops.delays.Store("z", 100*time.Millisecond)
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentWorkflow(registry)),
	)
	client := env.Ingress()
	waitDisabled := false
	a := workflowDriftResourceWithLifecycle("a", &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: &types.ResourceWaitPolicy{Enabled: &waitDisabled}, Timeouts: &types.ResourceTimeouts{Create: "500ms"}}, nil)
	z := workflowDriftResourceWithLifecycle("z", &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: &types.ResourceWaitPolicy{Enabled: &waitDisabled}, Timeouts: &types.ResourceTimeouts{Create: "50ms"}}, nil)
	plan := DeploymentPlan{Key: "dispatch-deadline", Account: "test", AccountID: "123456789012", Resources: []PlanResource{a, z}, CreatedAt: time.Now().UTC()}
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, plan.Key, "InitDeployment").Request(t.Context(), plan)
	require.NoError(t, err)

	result, err := ingress.Workflow[DeploymentPlan, DeploymentResult](client, DeploymentWorkflowServiceName, "dispatch-deadline-apply", "Run").Request(t.Context(), plan)
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentFailed, result.Status)
	assert.Contains(t, result.Error, "resource provision timed out after 50ms")
}

func TestDeleteWorkflowDeadlineStartsAtDispatch(t *testing.T) {
	ops := &workflowDriftOps{}
	ops.deleteDelays.Store("a", 150*time.Millisecond)
	ops.deleteDelays.Store("z", 100*time.Millisecond)
	registry, err := provider.NewRegistryWithAdapters(workflowDriftAdapter())
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(workflowDriftDriver(ops)), restate.Reflect(DeploymentStateObj{}), restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceEventBridge{}), restate.Reflect(DeploymentIndex{}), restate.Reflect(ResourceIndex{}),
		restate.Reflect(workflowDriftEventBus{}), restate.Reflect(NewDeploymentDeleteWorkflow(registry)),
	)
	client := env.Ingress()
	waitDisabled := false
	a := workflowDriftResourceWithLifecycle("a", &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: &types.ResourceWaitPolicy{Enabled: &waitDisabled}, Timeouts: &types.ResourceTimeouts{Delete: "500ms"}}, nil)
	z := workflowDriftResourceWithLifecycle("z", &types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto, Wait: &types.ResourceWaitPolicy{Enabled: &waitDisabled}, Timeouts: &types.ResourceTimeouts{Delete: "50ms"}}, nil)
	plan := DeploymentPlan{Key: "delete-dispatch-deadline", Account: "test", AccountID: "123456789012", Resources: []PlanResource{a, z}, CreatedAt: time.Now().UTC()}
	_, err = ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, plan.Key, "InitDeployment").Request(t.Context(), plan)
	require.NoError(t, err)
	for _, resource := range plan.Resources {
		raw, marshalErr := json.Marshal(workflowDriftSpec{Name: resource.Name, Value: 1})
		require.NoError(t, marshalErr)
		_, err = ingress.Object[types.ProvisionRequest, workflowDriftOutput](client, "WorkflowDriftDriver", resource.Key, "Provision").Request(t.Context(), types.ProvisionRequest{Spec: raw, Lifecycle: types.LifecyclePolicy{Reconcile: types.ReconcileModeAuto}})
		require.NoError(t, err)
		_, err = ingress.Object[ResourceUpdate, restate.Void](client, DeploymentStateServiceName, plan.Key, "UpdateResource").Request(t.Context(), ResourceUpdate{Name: resource.Name, Status: types.DeploymentResourceReady})
		require.NoError(t, err)
	}
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, plan.Key, "Finalize").Request(t.Context(), FinalizeRequest{Status: types.DeploymentComplete, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)

	result, err := ingress.Workflow[DeleteRequest, DeploymentResult](client, DeploymentDeleteWorkflowServiceName, "delete-dispatch-deadline-run", "Run").Request(t.Context(), DeleteRequest{DeploymentKey: plan.Key, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentFailed, result.Status)
	assert.Contains(t, result.Error, "resource delete timed out after 50ms")
}
