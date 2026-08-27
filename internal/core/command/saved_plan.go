package command

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/shirvan/praxis/pkg/types"
)

const SavedPlanVersion = "alpha"

func executionPlanFromCompiled(
	compiled *compiledTemplate,
	deploymentKey string,
	account string,
	workspace string,
	variables map[string]any,
	targets []string,
) *types.ExecutionPlan {
	if compiled == nil {
		return nil
	}
	plan := &types.ExecutionPlan{
		DeploymentKey: deploymentKey,
		Account:       account,
		AccountID:     compiled.AccountID,
		Workspace:     workspace,
		Variables:     cloneAnyMap(variables),
		TemplatePath:  compiled.TemplatePath,
		Targets:       append([]string(nil), targets...),
		Resources:     make([]types.ExecutionPlanResource, 0, len(compiled.PlanResources)),
	}
	for i := range compiled.PlanResources {
		resource := compiled.PlanResources[i]
		plan.Resources = append(plan.Resources, types.ExecutionPlanResource{
			Name:          resource.Name,
			Kind:          resource.Kind,
			Account:       resource.Account,
			AccountID:     resource.AccountID,
			DriverService: resource.DriverService,
			Key:           resource.Key,
			Spec:          append(json.RawMessage(nil), resource.Spec...),
			Dependencies:  append([]string(nil), resource.Dependencies...),
			Expressions:   cloneStringMap(resource.Expressions),
			Lifecycle:     cloneLifecycle(resource.Lifecycle),
		})
	}
	return plan
}

func ComputeSavedPlanHash(plan types.ExecutionPlan) (string, error) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		return "", fmt.Errorf("marshal execution plan: %w", err)
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]), nil
}

type savedPlanSignaturePayload struct {
	Version      string              `json:"version"`
	Plan         types.ExecutionPlan `json:"plan"`
	Diff         *types.PlanResult   `json:"diff,omitempty"`
	ContentHash  string              `json:"contentHash"`
	CreatedAt    time.Time           `json:"createdAt"`
	TemplateHash string              `json:"templateHash,omitempty"`
}

// SignSavedPlan authenticates every envelope field that can affect execution,
// freshness checks, source-parity checks, or the diff shown for confirmation.
func SignSavedPlan(saved types.SavedPlan, signingKey []byte) (string, error) {
	payload := savedPlanSignaturePayload{
		Version:      saved.Version,
		Plan:         saved.Plan,
		Diff:         saved.Diff,
		ContentHash:  saved.ContentHash,
		CreatedAt:    saved.CreatedAt,
		TemplateHash: saved.TemplateHash,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal saved plan signature payload: %w", err)
	}
	mac := hmac.New(sha256.New, signingKey)
	_, _ = mac.Write(encoded)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func VerifySavedPlan(saved types.SavedPlan, signingKey []byte) error {
	if saved.Version != SavedPlanVersion {
		return fmt.Errorf("unsupported saved plan version %q; expected %q", saved.Version, SavedPlanVersion)
	}
	hash, err := ComputeSavedPlanHash(saved.Plan)
	if err != nil {
		return err
	}
	if hash != saved.ContentHash {
		return fmt.Errorf("saved plan content hash mismatch")
	}
	if saved.Signature == "" {
		// When a signing key is configured, an unsigned plan must be rejected:
		// otherwise stripping the signature field (and recomputing the
		// unauthenticated content hash) bypasses verification entirely.
		if len(signingKey) > 0 {
			return fmt.Errorf("saved plan is unsigned but a signing key is configured; re-create the plan with signing enabled")
		}
		return nil
	}
	if len(signingKey) == 0 {
		return fmt.Errorf("saved plan is signed but no signing key was provided")
	}
	decodedSignature, err := hex.DecodeString(saved.Signature)
	if err != nil || len(decodedSignature) != sha256.Size {
		return fmt.Errorf("saved plan signature is malformed")
	}
	expected, err := SignSavedPlan(saved, signingKey)
	if err != nil {
		return err
	}
	if !hmac.Equal([]byte(expected), []byte(saved.Signature)) {
		return fmt.Errorf("saved plan signature verification failed")
	}
	return nil
}

func TemplateSourceHash(source string) string {
	hash := sha256.Sum256([]byte(source))
	return hex.EncodeToString(hash[:])
}

func WriteSavedPlanFile(path string, saved types.SavedPlan) error {
	encoded, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal saved plan: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // user-selected output path
	if err != nil {
		return fmt.Errorf("write saved plan %q: %w", path, err)
	}
	// OpenFile's mode does not narrow an existing file. Apply the invariant
	// before writing any sensitive execution material.
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure saved plan %q: %w", path, err)
	}
	if _, err := file.Write(encoded); err != nil {
		_ = file.Close()
		return fmt.Errorf("write saved plan %q: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close saved plan %q: %w", path, err)
	}
	return nil
}

func ReadSavedPlanFile(path string) (types.SavedPlan, error) {
	encoded, err := os.ReadFile(path) //nolint:gosec // user-supplied plan path is the command's contract
	if err != nil {
		return types.SavedPlan{}, fmt.Errorf("read saved plan %q: %w", path, err)
	}
	var saved types.SavedPlan
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return types.SavedPlan{}, fmt.Errorf("decode saved plan %q: %w", path, err)
	}
	if saved.Version != SavedPlanVersion {
		return types.SavedPlan{}, fmt.Errorf("unsupported saved plan version %q; expected %q", saved.Version, SavedPlanVersion)
	}
	return saved, nil
}

func cloneAnyMap(input map[string]any) map[string]any {
	if len(input) == 0 {
		return nil
	}
	cloned := make(map[string]any, len(input))
	maps.Copy(cloned, input)
	return cloned
}

func cloneLifecycle(input *types.LifecyclePolicy) *types.LifecyclePolicy {
	if input == nil {
		return nil
	}
	cloned := *input
	if input.IgnoreChanges != nil {
		cloned.IgnoreChanges = append([]string(nil), input.IgnoreChanges...)
	}
	if input.Retry != nil {
		retry := *input.Retry
		if input.Retry.MaxRetries != nil {
			value := *input.Retry.MaxRetries
			retry.MaxRetries = &value
		}
		cloned.Retry = &retry
	}
	if input.Timeouts != nil {
		timeouts := *input.Timeouts
		cloned.Timeouts = &timeouts
	}
	if input.Wait != nil {
		wait := *input.Wait
		if input.Wait.Enabled != nil {
			value := *input.Wait.Enabled
			wait.Enabled = &value
		}
		cloned.Wait = &wait
	}
	if input.Recovery != nil {
		recovery := *input.Recovery
		cloned.Recovery = &recovery
	}
	return &cloned
}
