package orchestrator

import (
	"encoding/json"
	"fmt"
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
	Name  string `json:"name"`
	Value int    `json:"value"`
}

type workflowDriftOutput struct {
	Name  string `json:"name"`
	Value int    `json:"value"`
}

type workflowDriftOps struct {
	values      sync.Map
	converges   atomic.Int32
	deletes     atomic.Int32
	ordinary409 atomic.Bool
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
	return restate.Run(ctx, func(restate.RunContext) (kernel.CreateResult[workflowDriftOutput], error) {
		o.values.Store(desired.Name, desired.Value)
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
		Capabilities: kernel.Capabilities{Declared: true, Delete: true},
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

type workflowDriftEventBus struct{}

func (workflowDriftEventBus) ServiceName() string                                 { return EventBusServiceName }
func (workflowDriftEventBus) Emit(restate.ObjectContext, cloudevents.Event) error { return nil }

func workflowDriftResource(name string) PlanResource {
	key, err := provider.ScopeKey("123456789012", name)
	if err != nil {
		panic(err)
	}
	return PlanResource{
		Name: name, Kind: "WorkflowDriftDriver", DriverService: "WorkflowDriftDriver", Account: "test", AccountID: "123456789012", Key: key,
		Spec: json.RawMessage(fmt.Sprintf(`{"apiVersion":"praxis.io/alpha","kind":"WorkflowDriftDriver","metadata":{"name":%q},"spec":{"value":1}}`, name)),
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
