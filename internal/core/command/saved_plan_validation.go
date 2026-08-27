package command

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/core/registry"
	"github.com/shirvan/praxis/pkg/types"
)

const savedPlanFutureSkew = 5 * time.Minute

func (s *PraxisCommandService) validateSavedPlan(ctx restate.Context, saved types.SavedPlan) error {
	signingKey := []byte(s.cfg.PlanSigningKey)
	if len(signingKey) < 32 {
		return restate.TerminalError(fmt.Errorf(
			"saved-plan apply is disabled: PRAXIS_PLAN_SIGNING_KEY must contain at least 32 bytes",
		), 503)
	}
	if err := VerifySavedPlan(saved, signingKey); err != nil {
		return restate.TerminalError(err, 400)
	}
	if saved.CreatedAt.IsZero() {
		return restate.TerminalError(fmt.Errorf("saved plan creation time is required"), 400)
	}
	now, err := restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now().UTC(), nil
	})
	if err != nil {
		return err
	}
	if saved.CreatedAt.After(now.Add(savedPlanFutureSkew)) {
		return restate.TerminalError(fmt.Errorf("saved plan creation time is in the future"), 400)
	}
	if now.Sub(saved.CreatedAt) > s.cfg.SavedPlanMaxAge {
		return restate.TerminalError(fmt.Errorf(
			"saved plan is too old: created %s ago (server maximum %s)",
			now.Sub(saved.CreatedAt).Round(time.Second), s.cfg.SavedPlanMaxAge,
		), 409)
	}
	if err := validateSHA256("templateHash", saved.TemplateHash); err != nil {
		return restate.TerminalError(err, 400)
	}
	if strings.TrimSpace(saved.Plan.TemplatePath) == "" {
		return restate.TerminalError(fmt.Errorf("saved plan template path is required"), 400)
	}

	plan := orchestrator.DeploymentPlan{
		Key:          saved.Plan.DeploymentKey,
		Account:      saved.Plan.Account,
		AccountID:    saved.Plan.AccountID,
		Workspace:    saved.Plan.Workspace,
		Resources:    executionPlanToPlanResources(saved.Plan.Resources),
		Variables:    saved.Plan.Variables,
		CreatedAt:    saved.CreatedAt,
		TemplatePath: saved.Plan.TemplatePath,
	}
	if err := orchestrator.ValidateDeploymentPlan(saved.Plan.DeploymentKey, plan); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid saved plan: %w", err), 400)
	}
	if err := validateSavedTargets(saved.Plan.Targets, plan.Resources); err != nil {
		return restate.TerminalError(err, 400)
	}
	if err := s.validateSavedPlanAccounts(ctx, saved.Plan); err != nil {
		return err
	}
	if err := s.validateSavedPlanProviders(saved.Plan.Resources); err != nil {
		return restate.TerminalError(err, 400)
	}
	if err := s.validateSavedPlanSource(ctx, saved); err != nil {
		return err
	}
	if err := s.validateSavedPlanPolicies(ctx, saved.Plan); err != nil {
		return err
	}
	return nil
}

func validateSHA256(field, value string) error {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != sha256.Size || strings.ToLower(value) != value {
		return fmt.Errorf("saved plan %s must be a lowercase SHA-256 digest", field)
	}
	return nil
}

func validateSavedTargets(targets []string, resources []orchestrator.PlanResource) error {
	available := make(map[string]bool, len(resources))
	for i := range resources {
		available[resources[i].Name] = true
	}
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if !available[target] {
			return fmt.Errorf("saved plan target %q does not exist in the plan", target)
		}
		if seen[target] {
			return fmt.Errorf("saved plan contains duplicate target %q", target)
		}
		seen[target] = true
	}
	return nil
}

func (s *PraxisCommandService) validateSavedPlanAccounts(ctx restate.Context, plan types.ExecutionPlan) error {
	expected := map[string]string{plan.Account: plan.AccountID}
	for i := range plan.Resources {
		resource := &plan.Resources[i]
		if current, exists := expected[resource.Account]; exists && current != resource.AccountID {
			return restate.TerminalError(fmt.Errorf(
				"saved plan assigns conflicting account IDs to alias %q", resource.Account,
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
				"saved plan account alias %q resolved to AWS account %s, expected %s; regenerate the plan",
				alias, identity.AccountID, expected[alias],
			), 409)
		}
	}
	return nil
}

func (s *PraxisCommandService) validateSavedPlanProviders(resources []types.ExecutionPlanResource) error {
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
			return fmt.Errorf("resource %q canonical key does not match its signed spec", resource.Name)
		}
	}
	return nil
}

func (s *PraxisCommandService) validateSavedPlanSource(ctx restate.Context, saved types.SavedPlan) error {
	name, registered := strings.CutPrefix(saved.Plan.TemplatePath, "registry://")
	if !registered {
		return nil
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return restate.TerminalError(fmt.Errorf("saved plan registry template name is required"), 400)
	}
	source, err := restate.Object[string](ctx, registry.TemplateRegistryServiceName, name, "GetSource").Request(restate.Void{})
	if err != nil {
		return err
	}
	if TemplateSourceHash(source) != saved.TemplateHash {
		return restate.TerminalError(fmt.Errorf(
			"registered template %q changed after this plan was created; regenerate the plan", name,
		), 409)
	}
	return nil
}

func (s *PraxisCommandService) validateSavedPlanPolicies(ctx restate.Context, plan types.ExecutionPlan) error {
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
		return restate.TerminalError(fmt.Errorf("encode saved plan for policy validation: %w", err), 400)
	}
	evaluated, err := s.engine.EvaluateBytesWithPolicies(document, policies, nil)
	if err != nil {
		return restate.TerminalError(fmt.Errorf("saved plan violates current schemas or policies: %w", err), 409)
	}
	if len(evaluated.Resources) != len(resources) {
		return restate.TerminalError(fmt.Errorf("saved plan schema evaluation changed its resource set"), 409)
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
