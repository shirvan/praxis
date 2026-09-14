package orchestrator

import (
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/provider"
)

// DeploymentWorkflowDefinition keeps raw execution plans behind the command
// service validation boundary. Workflow attachment remains available through
// Restate, but callers cannot start an apply workflow directly through ingress.
func DeploymentWorkflowDefinition(workflow *DeploymentWorkflow, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(workflow, opts...)
	definition.ConfigureHandler("Run", restate.WithIngressPrivate(true))
	return definition
}

// DeploymentDeleteWorkflowDefinition requires deployment deletion to pass
// through the command service's ownership and lifecycle checks.
func DeploymentDeleteWorkflowDefinition(workflow *DeploymentDeleteWorkflow, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(workflow, opts...)
	definition.ConfigureHandler("Run", restate.WithIngressPrivate(true))
	return definition
}

// DeploymentRollbackWorkflowDefinition prevents direct rollback workflow
// submission from bypassing command-layer status and ownership validation.
func DeploymentRollbackWorkflowDefinition(workflow *DeploymentRollbackWorkflow, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(workflow, opts...)
	definition.ConfigureHandler("Run", restate.WithIngressPrivate(true))
	return definition
}

// StateMoveWorkflowDefinition keeps cross-deployment moves behind the command
// service validation boundary.
func StateMoveWorkflowDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(StateMoveWorkflow{}, opts...)
	definition.ConfigureHandler("Run", restate.WithIngressPrivate(true))
	return definition
}

// StateMoveCoordinatorDefinition prevents callers from bypassing workflow
// validation while retaining the global serialization lock for state moves.
func StateMoveCoordinatorDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(StateMoveCoordinator{}, opts...)
	definition.ConfigureHandler("Transfer", restate.WithIngressPrivate(true))
	return definition
}

// DeploymentStateDefinition builds the production binding. Lifecycle state
// mutations are service-internal: public callers must use the command service
// or StateMoveWorkflow so validation, policy, ownership, and audit boundaries
// cannot be bypassed. Read handlers plus the documented direct reconcile and
// same-deployment rename operations remain available through ingress.
func DeploymentStateDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(DeploymentStateObj{}, opts...)
	for _, handler := range []string{
		"InitDeployment",
		"SetStatus",
		"AwaitApproval",
		"UpdateResource",
		"Finalize",
		"BeginDelete",
		"CompletePendingRemoval",
		"RequestCancel",
		"HandleExternalDelete",
		"TransferResource",
		"AddTransferredResource",
		"RemoveResource",
		"AddResource",
		"GetState",
		"GetPlanSnapshot",
		"IsCancelled",
	} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// DeploymentIndexDefinition exposes listing while keeping its denormalized
// summaries writable only by validated command and workflow paths.
func DeploymentIndexDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(DeploymentIndex{}, opts...)
	for _, handler := range []string{"Upsert", "Remove"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// ResourceIndexDefinition exposes resource queries while preventing callers
// from forging or deleting denormalized ownership/status entries.
func ResourceIndexDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(ResourceIndex{}, opts...)
	for _, handler := range []string{"Upsert", "Remove", "RemoveByDeployment"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// EventBusDefinition keeps audit-event production and retention scheduling
// internal to trusted Praxis producers. Read access remains on the event store.
func EventBusDefinition(schemaDir string, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(NewEventBus(schemaDir), opts...)
	for _, handler := range []string{"Emit", "ScheduleRetentionSweep", "RunRetentionSweep"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// DeploymentEventStoreDefinition exposes event reads but prevents direct
// append/prune calls from forging audit history or rollback evidence.
func DeploymentEventStoreDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(DeploymentEventStore{}, opts...)
	for _, handler := range []string{"Append", "Prune"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// ResourceEventOwnerDefinition builds the production ownership binding. Every
// mutation is internal to validated command or orchestration paths; Get stays
// public for diagnostics and read-only drift routing inspection.
func ResourceEventOwnerDefinition(providers *provider.Registry, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(NewResourceEventOwnerObj(providers), opts...)
	for _, handler := range []string{
		"Claim",
		"Restore",
		"Transfer",
		"Release",
		"ImportStandalone",
		"DeleteStandalone",
	} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}

// ResourceEventBridgeDefinition accepts drift reports only from registered
// drivers so public callers cannot forge drift or external-delete transitions.
func ResourceEventBridgeDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(ResourceEventBridge{}, opts...)
	definition.ConfigureHandler("ReportDrift", restate.WithIngressPrivate(true))
	return definition
}

// SinkRouterDefinition keeps event fan-out behind EventBus validation while
// leaving the operator-facing Test handler public.
func SinkRouterDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(SinkRouter{}, opts...)
	definition.ConfigureHandler("Deliver", restate.WithIngressPrivate(true))
	return definition
}

// SinkDeliveryOutboxDefinition prevents callers from injecting unvalidated
// delivery envelopes directly into a sink stream.
func SinkDeliveryOutboxDefinition(opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(SinkDeliveryOutbox{}, opts...)
	definition.ConfigureHandler("Deliver", restate.WithIngressPrivate(true))
	return definition
}

// NotificationSinkConfigDefinition keeps health-state updates internal while
// preserving the public CRUD and read endpoints.
func NotificationSinkConfigDefinition(schemaDir string, opts ...restate.ServiceDefinitionOption) restate.ServiceDefinition {
	definition := restate.Reflect(NewNotificationSinkConfig(schemaDir), opts...)
	for _, handler := range []string{"UpdateDeliveryState", "GetForDelivery", "ListForDelivery"} {
		definition.ConfigureHandler(handler, restate.WithIngressPrivate(true))
	}
	return definition
}
