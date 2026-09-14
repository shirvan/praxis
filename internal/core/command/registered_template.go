package command

import (
	"strings"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/registry"
	"github.com/shirvan/praxis/internal/core/template"
	"github.com/shirvan/praxis/pkg/types"
)

// prepareRegisteredTemplateRequest resolves workspace defaults before checking
// the registered template's variable schema. Deploy and PlanDeploy must share
// this ordering so workspace-provided required variables are accepted and
// explicit request variables consistently win over workspace defaults.
func (s *PraxisCommandService) prepareRegisteredTemplateRequest(
	ctx restate.Context,
	templateName string,
	requestAccount string,
	requestWorkspace string,
	variables map[string]any,
) (string, map[string]any, error) {
	account, mergedVars, err := s.resolveWorkspaceDefaults(ctx, requestAccount, requestWorkspace, variables)
	if err != nil {
		return "", nil, restate.TerminalError(err, 400)
	}

	schema, err := restate.Object[types.VariableSchema](
		ctx, registry.TemplateRegistryServiceName, strings.TrimSpace(templateName), "GetVariableSchema",
	).Request(restate.Void{})
	if err != nil {
		return "", nil, err
	}
	if err := template.ValidateVariables(schema, mergedVars); err != nil {
		return "", nil, restate.TerminalError(err, 400)
	}
	return account, mergedVars, nil
}
