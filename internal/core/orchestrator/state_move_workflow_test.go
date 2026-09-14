package orchestrator

import (
	"encoding/json"
	"testing"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	restatetest "github.com/shirvan/praxis/internal/restatetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/pkg/types"
)

func stateMoveTestPlan(deploymentKey, resourceName, providerName string) DeploymentPlan {
	return DeploymentPlan{
		Key: deploymentKey, Account: "prod", AccountID: "123456789012",
		Workspace: "workspace-" + deploymentKey, CreatedAt: time.Now().UTC(),
		Resources: []PlanResource{{
			Name: resourceName, Kind: "S3Bucket", DriverService: "S3Bucket",
			Account: "prod", AccountID: "123456789012",
			Key: "123456789012~us-east-1~" + providerName,
			Spec: json.RawMessage(`{
				"apiVersion":"praxis.io/alpha",
				"kind":"S3Bucket",
				"metadata":{"name":"` + providerName + `"},
				"spec":{"account":"prod","region":"us-east-1","bucketName":"` + providerName + `"}
			}`),
		}},
	}
}

func initializeStateMoveDeployment(t *testing.T, client *ingress.Client, plan DeploymentPlan) {
	t.Helper()
	_, err := ingress.Object[DeploymentPlan, int64](
		client, DeploymentStateServiceName, plan.Key, "InitDeployment",
	).Request(t.Context(), plan)
	require.NoError(t, err)
	_, err = ingress.Object[StatusUpdate, restate.Void](
		client, DeploymentStateServiceName, plan.Key, "SetStatus",
	).Request(t.Context(), StatusUpdate{Status: types.DeploymentComplete, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)
}

func TestStateMoveWorkflow_TransfersStateOutputsOwnershipAndIsIdempotent(t *testing.T) {
	env := restatetest.Start(t,
		restate.Reflect(StateMoveWorkflow{}),
		restate.Reflect(StateMoveCoordinator{}),
		restate.Reflect(DeploymentStateObj{}),
		restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceIndex{}),
	)
	client := env.Ingress()
	sourcePlan := stateMoveTestPlan("move-source", "bucket", "source-bucket")
	destPlan := stateMoveTestPlan("move-destination", "existing", "destination-bucket")
	initializeStateMoveDeployment(t, client, sourcePlan)
	initializeStateMoveDeployment(t, client, destPlan)
	_, err := ingress.Object[ResourceUpdate, restate.Void](
		client, DeploymentStateServiceName, sourcePlan.Key, "UpdateResource",
	).Request(t.Context(), ResourceUpdate{
		Name: "bucket", Status: types.DeploymentResourceReady,
		Outputs: map[string]any{"bucketArn": "arn:aws:s3:::source-bucket"},
	})
	require.NoError(t, err)

	req := types.StateMvRequest{
		SourceDeployment: sourcePlan.Key,
		ResourceName:     "bucket",
		DestDeployment:   destPlan.Key,
		NewName:          "archive",
		SourceGeneration: 1,
	}
	response, moveErr := ingress.Workflow[types.StateMvRequest, types.StateMvResponse](
		client, StateMoveWorkflowServiceName, "move-source-bucket-gen-1", "Run",
	).Request(t.Context(), req)
	require.NoError(t, moveErr)
	assert.Equal(t, "archive", response.NewName)
	attached, attachErr := ingress.WorkflowHandle[types.StateMvResponse](
		client, StateMoveWorkflowServiceName, "move-source-bucket-gen-1",
	).Attach(t.Context())
	require.NoError(t, attachErr)
	assert.Equal(t, response, attached)

	source, err := ingress.Object[restate.Void, *DeploymentState](
		client, DeploymentStateServiceName, sourcePlan.Key, "GetState",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, source)
	assert.NotContains(t, source.Resources, "bucket")
	assert.NotContains(t, source.Outputs, "bucket")

	destination, err := ingress.Object[restate.Void, *DeploymentState](
		client, DeploymentStateServiceName, destPlan.Key, "GetState",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, destination)
	require.Contains(t, destination.Resources, "archive")
	assert.Equal(t, sourcePlan.Resources[0].Key, destination.Resources["archive"].Key)
	assert.Empty(t, destination.Resources["archive"].DependsOn)
	assert.Equal(t, "arn:aws:s3:::source-bucket", destination.Outputs["archive"]["bucketArn"])

	identityKey, err := eventing.ResourceIdentityKey("S3Bucket", sourcePlan.Resources[0].Key)
	require.NoError(t, err)
	owner, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, owner)
	assert.Equal(t, destPlan.Key, owner.StreamKey)
	assert.Equal(t, "archive", owner.ResourceName)
}

func TestStateMoveWorkflow_DestinationConflictLeavesSourceOwnedAndTracked(t *testing.T) {
	env := restatetest.Start(t,
		restate.Reflect(StateMoveWorkflow{}),
		restate.Reflect(StateMoveCoordinator{}),
		restate.Reflect(DeploymentStateObj{}),
		restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceIndex{}),
	)
	client := env.Ingress()
	sourcePlan := stateMoveTestPlan("conflict-source", "bucket", "conflict-source-bucket")
	destPlan := stateMoveTestPlan("conflict-destination", "taken", "conflict-destination-bucket")
	initializeStateMoveDeployment(t, client, sourcePlan)
	initializeStateMoveDeployment(t, client, destPlan)

	_, err := ingress.Workflow[types.StateMvRequest, types.StateMvResponse](
		client, StateMoveWorkflowServiceName, "move-conflict", "Run",
	).Request(t.Context(), types.StateMvRequest{
		SourceDeployment: sourcePlan.Key,
		ResourceName:     "bucket",
		DestDeployment:   destPlan.Key,
		NewName:          "taken",
		SourceGeneration: 1,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	source, err := ingress.Object[restate.Void, *DeploymentState](
		client, DeploymentStateServiceName, sourcePlan.Key, "GetState",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, source)
	assert.Contains(t, source.Resources, "bucket")

	identityKey, err := eventing.ResourceIdentityKey("S3Bucket", sourcePlan.Resources[0].Key)
	require.NoError(t, err)
	owner, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, owner)
	assert.Equal(t, sourcePlan.Key, owner.StreamKey)
	assert.Equal(t, "bucket", owner.ResourceName)
}

func TestStateMoveWorkflow_SerializesOppositeDirectionTransfers(t *testing.T) {
	env := restatetest.Start(t,
		restate.Reflect(StateMoveWorkflow{}),
		restate.Reflect(StateMoveCoordinator{}),
		restate.Reflect(DeploymentStateObj{}),
		restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(ResourceIndex{}),
	)
	client := env.Ingress()
	left := stateMoveTestPlan("move-left", "left-resource", "left-bucket")
	right := stateMoveTestPlan("move-right", "right-resource", "right-bucket")
	initializeStateMoveDeployment(t, client, left)
	initializeStateMoveDeployment(t, client, right)

	type moveResult struct {
		response types.StateMvResponse
		err      error
	}
	results := make(chan moveResult, 2)
	go func() {
		response, err := ingress.Workflow[types.StateMvRequest, types.StateMvResponse](
			client, StateMoveWorkflowServiceName, "move-left-right", "Run",
		).Request(t.Context(), types.StateMvRequest{
			SourceDeployment: left.Key, ResourceName: "left-resource", DestDeployment: right.Key, NewName: "from-left", SourceGeneration: 1,
		})
		results <- moveResult{response: response, err: err}
	}()
	go func() {
		response, err := ingress.Workflow[types.StateMvRequest, types.StateMvResponse](
			client, StateMoveWorkflowServiceName, "move-right-left", "Run",
		).Request(t.Context(), types.StateMvRequest{
			SourceDeployment: right.Key, ResourceName: "right-resource", DestDeployment: left.Key, NewName: "from-right", SourceGeneration: 1,
		})
		results <- moveResult{response: response, err: err}
	}()

	for range 2 {
		select {
		case result := <-results:
			require.NoError(t, result.err)
			assert.Contains(t, []string{"from-left", "from-right"}, result.response.NewName)
		case <-time.After(5 * time.Second):
			t.Fatal("opposite-direction state moves did not complete")
		}
	}

	leftState, err := ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, left.Key, "GetState").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	rightState, err := ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, right.Key, "GetState").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Contains(t, leftState.Resources, "from-right")
	assert.NotContains(t, leftState.Resources, "left-resource")
	assert.Contains(t, rightState.Resources, "from-left")
	assert.NotContains(t, rightState.Resources, "right-resource")
}
