package orchestrator

import (
	"fmt"
	"strings"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/pkg/types"
)

// StateMoveWorkflow makes a cross-deployment state move survive CLI and Core
// process failure. Its deterministic workflow ID is derived by the caller from
// the full request, including the inspected source generation.
type StateMoveWorkflow struct{}

func (StateMoveWorkflow) ServiceName() string { return StateMoveWorkflowServiceName }

// Run validates the request then delegates it to the fixed-key coordinator.
// That coordinator serializes transfers before the source object retains its
// lock while the destination accepts ownership and the source record is removed.
func (StateMoveWorkflow) Run(ctx restate.WorkflowContext, req types.StateMvRequest) (types.StateMvResponse, error) {
	req.SourceDeployment = strings.TrimSpace(req.SourceDeployment)
	req.ResourceName = strings.TrimSpace(req.ResourceName)
	req.DestDeployment = strings.TrimSpace(req.DestDeployment)
	req.NewName = strings.TrimSpace(req.NewName)
	if req.SourceDeployment == "" || req.ResourceName == "" || req.DestDeployment == "" {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("source deployment, resource name, and destination deployment are required"), 400)
	}
	if req.SourceDeployment == req.DestDeployment {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("cross-deployment workflow requires different source and destination deployments"), 400)
	}
	if req.NewName == "" {
		req.NewName = req.ResourceName
	}
	if req.SourceGeneration <= 0 {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("source generation is required"), 400)
	}

	return restate.WithRequestType[types.StateMvRequest, types.StateMvResponse](
		restate.Object[types.StateMvResponse](ctx, StateMoveCoordinatorServiceName, StateMoveCoordinatorGlobalKey, "Transfer"),
	).Request(req)
}
