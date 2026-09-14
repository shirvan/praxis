package orchestrator

import (
	"fmt"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/pkg/types"
)

// StateMoveCoordinator serializes cross-deployment transfers through one
// durable object. TransferResource retains its source deployment lock while
// it calls the destination, so concurrent A→B and B→A transfers would
// otherwise wait on each other's object locks indefinitely.
type StateMoveCoordinator struct{}

func (StateMoveCoordinator) ServiceName() string { return StateMoveCoordinatorServiceName }

// Transfer performs one validated workflow request while this fixed-key object
// is exclusively locked. The workflow owns request validation; this private
// handler exists solely to establish a single lock order for rare state moves.
func (StateMoveCoordinator) Transfer(ctx restate.ObjectContext, req types.StateMvRequest) (types.StateMvResponse, error) {
	if req.SourceDeployment == "" || req.ResourceName == "" || req.DestDeployment == "" || req.SourceGeneration <= 0 {
		return types.StateMvResponse{}, restate.TerminalError(fmt.Errorf("invalid cross-deployment move request"), 400)
	}
	return restate.WithRequestType[CrossDeploymentMoveRequest, types.StateMvResponse](
		restate.Object[types.StateMvResponse](ctx, DeploymentStateServiceName, req.SourceDeployment, "TransferResource"),
	).Request(CrossDeploymentMoveRequest{
		ResourceName:     req.ResourceName,
		DestDeployment:   req.DestDeployment,
		NewName:          req.NewName,
		SourceGeneration: req.SourceGeneration,
	})
}
