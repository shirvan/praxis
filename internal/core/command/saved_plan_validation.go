package command

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/orchestrator"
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
	if err := validateSavedTargets(saved.Plan.Targets, plan.Resources); err != nil {
		return restate.TerminalError(err, 400)
	}
	if err := s.validateExecutionPlanContract(ctx, plan); err != nil {
		return err
	}
	if err := s.validateSavedPlanSource(ctx, saved); err != nil {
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
