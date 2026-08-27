package orchestrator

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/shirvan/praxis/internal/core/dag"
	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/eventing"
	"github.com/shirvan/praxis/pkg/types"
)

// ValidateDeploymentPlan enforces the workflow-ready alpha contract at the
// durable-state boundary. The command layer validates earlier for better
// errors, but DeploymentState must not trust a public caller to have used that
// path before it persists state or acquires ownership claims.
func ValidateDeploymentPlan(expectedKey string, plan DeploymentPlan) error {
	expectedKey = strings.TrimSpace(expectedKey)
	if expectedKey == "" || strings.TrimSpace(plan.Key) != expectedKey {
		return fmt.Errorf("deployment plan key %q does not match object key %q", plan.Key, expectedKey)
	}
	if strings.TrimSpace(plan.Account) == "" || strings.TrimSpace(plan.Account) != plan.Account {
		return fmt.Errorf("deployment account alias is required")
	}
	if strings.TrimSpace(plan.AccountID) != plan.AccountID {
		return fmt.Errorf("deployment account ID must not contain surrounding whitespace")
	}
	if _, err := provider.ScopeKey(plan.AccountID, "validation"); err != nil {
		return fmt.Errorf("deployment account ID: %w", err)
	}
	if plan.CreatedAt.IsZero() {
		return fmt.Errorf("deployment creation time is required")
	}
	if len(plan.Resources) == 0 {
		return fmt.Errorf("deployment plan contains no resources")
	}
	if plan.MaxParallelism < 0 {
		return fmt.Errorf("maxParallelism must be non-negative")
	}
	if plan.RetryConfig != nil {
		if plan.RetryConfig.MaxRetries < 0 {
			return fmt.Errorf("retryConfig.maxRetries must be non-negative")
		}
		if plan.RetryConfig.BaseDelay <= 0 || plan.RetryConfig.MaxDelay <= 0 {
			return fmt.Errorf("retryConfig delays must be positive")
		}
		if plan.RetryConfig.BaseDelay > plan.RetryConfig.MaxDelay {
			return fmt.Errorf("retryConfig.baseDelay must not exceed maxDelay")
		}
	}

	identities := make(map[string]string, len(plan.Resources))
	names := make(map[string]bool, len(plan.Resources))
	for i := range plan.Resources {
		resource := &plan.Resources[i]
		if err := validatePlanResource(resource, plan.Account); err != nil {
			return fmt.Errorf("resource[%d]: %w", i, err)
		}
		if names[resource.Name] {
			return fmt.Errorf("duplicate resource name %q", resource.Name)
		}
		names[resource.Name] = true
		identity, err := eventing.ResourceIdentityKey(resource.Kind, resource.Key)
		if err != nil {
			return fmt.Errorf("resource %q: %w", resource.Name, err)
		}
		if other, exists := identities[identity]; exists {
			return fmt.Errorf("resources %q and %q resolve to the same managed identity", other, resource.Name)
		}
		identities[identity] = resource.Name
	}
	if _, err := graphFromPlanResources(plan.Resources); err != nil {
		return fmt.Errorf("invalid dependency graph: %w", err)
	}
	for _, name := range plan.ForceReplace {
		if !names[name] {
			return fmt.Errorf("forceReplace resource %q does not exist in the plan", name)
		}
	}
	return nil
}

func validatePlanResource(resource *PlanResource, defaultAccount string) error {
	if resource == nil {
		return fmt.Errorf("resource is required")
	}
	resource.Name = strings.TrimSpace(resource.Name)
	resource.Kind = strings.TrimSpace(resource.Kind)
	resource.Account = strings.TrimSpace(resource.Account)
	resource.AccountID = strings.TrimSpace(resource.AccountID)
	resource.DriverService = strings.TrimSpace(resource.DriverService)
	resource.Key = strings.TrimSpace(resource.Key)
	if resource.Name == "" || resource.Kind == "" || resource.Account == "" || resource.AccountID == "" || resource.Key == "" {
		return fmt.Errorf("name, kind, account, accountId, and key are required")
	}
	if resource.DriverService != resource.Kind {
		return fmt.Errorf("resource %q driverService must equal kind %q", resource.Name, resource.Kind)
	}
	accountID, _, err := provider.SplitScopedKey(resource.Key)
	if err != nil {
		return fmt.Errorf("resource %q: %w", resource.Name, err)
	}
	if accountID != resource.AccountID {
		return fmt.Errorf("resource %q key account %s does not match accountId %s", resource.Name, accountID, resource.AccountID)
	}

	var doc struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec struct {
			Account string `json:"account"`
		} `json:"spec"`
		Lifecycle *types.LifecyclePolicy `json:"lifecycle"`
	}
	if len(resource.Spec) == 0 || !json.Valid(resource.Spec) {
		return fmt.Errorf("resource %q spec must be valid JSON", resource.Name)
	}
	if err := json.Unmarshal(resource.Spec, &doc); err != nil {
		return fmt.Errorf("resource %q spec: %w", resource.Name, err)
	}
	if doc.APIVersion != "praxis.io/alpha" {
		return fmt.Errorf("resource %q apiVersion must be %q", resource.Name, "praxis.io/alpha")
	}
	if strings.TrimSpace(doc.Kind) != resource.Kind {
		return fmt.Errorf("resource %q spec kind %q does not match plan kind %q", resource.Name, doc.Kind, resource.Kind)
	}
	if strings.TrimSpace(doc.Metadata.Name) == "" {
		return fmt.Errorf("resource %q metadata.name is required", resource.Name)
	}
	selectedAccount := strings.TrimSpace(doc.Spec.Account)
	if selectedAccount == "" {
		selectedAccount = defaultAccount
	}
	if selectedAccount != resource.Account {
		return fmt.Errorf("resource %q selected account %q does not match plan resource account %q", resource.Name, selectedAccount, resource.Account)
	}
	if doc.Lifecycle == nil {
		if resource.Lifecycle != nil {
			return fmt.Errorf("resource %q lifecycle metadata does not match its spec", resource.Name)
		}
	} else {
		normalized := types.NormalizeLifecyclePolicy(doc.Lifecycle)
		if err := types.ValidateLifecyclePolicy(normalized); err != nil {
			return fmt.Errorf("resource %q: %w", resource.Name, err)
		}
		if resource.Lifecycle == nil || !reflect.DeepEqual(normalized, *resource.Lifecycle) {
			return fmt.Errorf("resource %q lifecycle metadata does not match its spec", resource.Name)
		}
	}

	dependencies, expressions, err := dag.ParseDependencies(resource.Name, resource.Spec)
	if err != nil {
		return err
	}
	if !slices.Equal(dependencies, resource.Dependencies) {
		return fmt.Errorf("resource %q dependency metadata does not match its spec", resource.Name)
	}
	if !maps.Equal(expressions, resource.Expressions) {
		return fmt.Errorf("resource %q expression metadata does not match its spec", resource.Name)
	}
	return nil
}
