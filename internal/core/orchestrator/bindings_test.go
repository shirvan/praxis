package orchestrator

import (
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductionBindingsKeepInternalMutationsOffIngress(t *testing.T) {
	tests := []struct {
		name       string
		definition restate.ServiceDefinition
		private    []string
		public     []string
	}{
		{
			name:       "apply workflow",
			definition: DeploymentWorkflowDefinition(NewDeploymentWorkflow(nil)),
			private:    []string{"Run"},
		},
		{
			name:       "delete workflow",
			definition: DeploymentDeleteWorkflowDefinition(NewDeploymentDeleteWorkflow(nil)),
			private:    []string{"Run"},
		},
		{
			name:       "rollback workflow",
			definition: DeploymentRollbackWorkflowDefinition(NewDeploymentRollbackWorkflow(nil)),
			private:    []string{"Run"},
		},
		{
			name:       "state move workflow",
			definition: StateMoveWorkflowDefinition(),
			private:    []string{"Run"},
		},
		{
			name:       "state move coordinator",
			definition: StateMoveCoordinatorDefinition(),
			private:    []string{"Transfer"},
		},
		{
			name:       "deployment state",
			definition: DeploymentStateDefinition(),
			private: []string{
				"InitDeployment", "SetStatus", "AwaitApproval", "UpdateResource", "Finalize", "BeginDelete", "CompletePendingRemoval",
				"RequestCancel", "HandleExternalDelete", "TransferResource", "AddTransferredResource",
				"RemoveResource", "AddResource", "GetState", "GetPlanSnapshot", "IsCancelled",
			},
			public: []string{"GetDetail", "ListGenerations", "ReconcileAll", "MoveResource"},
		},
		{
			name:       "deployment index",
			definition: DeploymentIndexDefinition(),
			private:    []string{"Upsert", "Remove"},
			public:     []string{"List"},
		},
		{
			name:       "resource index",
			definition: ResourceIndexDefinition(),
			private:    []string{"Upsert", "Remove", "RemoveByDeployment"},
			public:     []string{"Query"},
		},
		{
			name:       "event bus",
			definition: EventBusDefinition(""),
			private:    []string{"Emit", "ScheduleRetentionSweep", "RunRetentionSweep"},
		},
		{
			name:       "event store",
			definition: DeploymentEventStoreDefinition(),
			private:    []string{"Append", "Prune"},
			public:     []string{"ListSince", "ListByType", "ListByResource", "GetRange", "Count"},
		},
		{
			name:       "resource owner",
			definition: ResourceEventOwnerDefinition(nil),
			private:    []string{"Claim", "Restore", "Transfer", "Release", "ImportStandalone", "DeleteStandalone"},
			public:     []string{"Get"},
		},
		{
			name:       "resource event bridge",
			definition: ResourceEventBridgeDefinition(),
			private:    []string{"ReportDrift"},
		},
		{
			name:       "sink router",
			definition: SinkRouterDefinition(),
			private:    []string{"Deliver"},
			public:     []string{"Test"},
		},
		{
			name:       "sink outbox",
			definition: SinkDeliveryOutboxDefinition(),
			private:    []string{"Deliver"},
		},
		{
			name:       "sink config",
			definition: NotificationSinkConfigDefinition(""),
			private:    []string{"UpdateDeliveryState", "GetForDelivery", "ListForDelivery"},
			public:     []string{"Upsert", "Remove", "Get", "List", "Health"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlers := tt.definition.Handlers()
			for _, name := range tt.private {
				handler, ok := handlers[name]
				require.True(t, ok, name)
				require.NotNil(t, handler.GetOptions().IngressPrivate, name)
				assert.True(t, *handler.GetOptions().IngressPrivate, name)
			}
			for _, name := range tt.public {
				handler, ok := handlers[name]
				require.True(t, ok, name)
				if handler.GetOptions().IngressPrivate != nil {
					assert.False(t, *handler.GetOptions().IngressPrivate, name)
				}
			}
		})
	}
}
