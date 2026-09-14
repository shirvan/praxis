package command

import (
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/registry"
	"github.com/shirvan/praxis/internal/core/workspace"
	"github.com/shirvan/praxis/pkg/types"
)

func TestPrepareRegisteredTemplateRequest_MergesWorkspaceBeforeValidation(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	mockCtx.EXPECT().MockObjectClient(workspace.WorkspaceServiceName, "prod", "Get").
		RequestAndReturn(restate.Void{}, workspace.WorkspaceInfo{
			Account: "production",
			Variables: map[string]string{
				"region": "us-east-1",
				"tier":   "workspace-default",
			},
		}, nil)
	mockCtx.EXPECT().MockObjectClient(registry.TemplateRegistryServiceName, "app", "GetVariableSchema").
		RequestAndReturn(restate.Void{}, types.VariableSchema{
			"region": {Type: "string", Required: true},
			"tier":   {Type: "string", Required: true},
		}, nil)

	service := &PraxisCommandService{}
	account, variables, err := service.prepareRegisteredTemplateRequest(
		restate.WithMockContext(mockCtx), "app", "", "prod", map[string]any{"tier": "request-value"},
	)
	require.NoError(t, err)
	assert.Equal(t, "production", account)
	assert.Equal(t, map[string]any{
		"region": "us-east-1",
		"tier":   "request-value",
	}, variables)
}
