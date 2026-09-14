package command

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/pkg/types"
)

// validateExecutionPlanContract checks the mutable execution dependencies
// immediately before a plan can be submitted. It intentionally excludes saved
// plan signature, age, and source-hash checks so rollback can reuse the same
// account/provider/schema/policy validation for a historical snapshot whose
// template source is allowed to have changed.
func (s *PraxisCommandService) validateExecutionPlanContract(ctx restate.Context, plan orchestrator.DeploymentPlan) error {
	if err := orchestrator.ValidateDeploymentPlan(plan.Key, plan); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid execution plan: %w", err), 400)
	}
	if err := s.validateExecutionPlanAccounts(ctx, plan); err != nil {
		return err
	}
	if err := s.validateExecutionPlanProviders(plan.Resources); err != nil {
		return restate.TerminalError(err, 400)
	}
	if err := s.validateExecutionPlanPolicies(ctx, plan); err != nil {
		return err
	}
	return nil
}

func (s *PraxisCommandService) validateExecutionPlanAccounts(ctx restate.Context, plan orchestrator.DeploymentPlan) error {
	expected := map[string]string{plan.Account: plan.AccountID}
	for i := range plan.Resources {
		resource := &plan.Resources[i]
		if current, exists := expected[resource.Account]; exists && current != resource.AccountID {
			return restate.TerminalError(fmt.Errorf(
				"execution plan assigns conflicting account IDs to alias %q", resource.Account,
			), 400)
		}
		expected[resource.Account] = resource.AccountID
	}
	aliases := make([]string, 0, len(expected))
	for alias := range expected {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		identity, err := s.auth.GetAccountIdentity(ctx, alias)
		if err != nil {
			return err
		}
		if identity.AccountID != expected[alias] {
			return restate.TerminalError(fmt.Errorf(
				"execution plan account alias %q resolved to AWS account %s, expected %s; regenerate the plan",
				alias, identity.AccountID, expected[alias],
			), 409)
		}
	}
	return nil
}

func (s *PraxisCommandService) validateExecutionPlanProviders(resources []orchestrator.PlanResource) error {
	for i := range resources {
		resource := &resources[i]
		adapter, err := s.providers.Get(resource.Kind)
		if err != nil {
			return fmt.Errorf("resource %q: %w", resource.Name, err)
		}
		if resource.DriverService != adapter.ServiceName() {
			return fmt.Errorf("resource %q driver service does not match the registered provider", resource.Name)
		}
		providerKey, err := adapter.BuildKey(resource.Spec)
		if err != nil {
			return fmt.Errorf("resource %q: build canonical key: %w", resource.Name, err)
		}
		scopedKey, err := provider.ScopeKey(resource.AccountID, providerKey)
		if err != nil {
			return fmt.Errorf("resource %q: scope canonical key: %w", resource.Name, err)
		}
		if scopedKey != resource.Key {
			return fmt.Errorf("resource %q canonical key does not match its stored execution spec", resource.Name)
		}
	}
	return nil
}

func (s *PraxisCommandService) validateExecutionPlanPolicies(ctx restate.Context, plan orchestrator.DeploymentPlan) error {
	var ref *types.TemplateRef
	if name, ok := strings.CutPrefix(plan.TemplatePath, "registry://"); ok {
		ref = &types.TemplateRef{Name: strings.TrimSpace(name)}
	}
	policies, err := s.loadAllPolicies(ctx, ref)
	if err != nil {
		return err
	}
	resources := make(map[string]json.RawMessage, len(plan.Resources))
	for i := range plan.Resources {
		resources[plan.Resources[i].Name] = plan.Resources[i].Spec
	}
	document, err := json.Marshal(struct {
		Variables map[string]any             `json:"variables,omitempty"`
		Resources map[string]json.RawMessage `json:"resources"`
	}{Variables: plan.Variables, Resources: resources})
	if err != nil {
		return restate.TerminalError(fmt.Errorf("encode execution plan for policy validation: %w", err), 400)
	}
	evaluated, err := s.engine.EvaluateBytesWithPolicies(document, policies, nil)
	if err != nil {
		return restate.TerminalError(fmt.Errorf("execution plan violates current schemas or policies: %w", err), 409)
	}
	if len(evaluated.Resources) != len(resources) {
		return restate.TerminalError(fmt.Errorf("execution plan schema evaluation changed its resource set"), 409)
	}
	for name, signed := range resources {
		current, ok := evaluated.Resources[name]
		if !ok || !equalJSON(signed, current) {
			return restate.TerminalError(fmt.Errorf(
				"resource %q no longer matches the current schema or policy result; regenerate the plan", name,
			), 409)
		}
	}
	return nil
}

func equalJSON(left, right json.RawMessage) bool {
	var leftValue any
	var rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}
