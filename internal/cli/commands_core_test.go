package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirvan/praxis/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// plan
// ---------------------------------------------------------------------------

func TestPlanCmd_Success(t *testing.T) {
	tmp := t.TempDir()
	tpl := filepath.Join(tmp, "stack.cue")
	require.NoError(t, os.WriteFile(tpl, []byte(`{}`), 0644))

	var gotReq types.PlanRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		resp := types.PlanResponse{
			Plan: &types.PlanResult{
				Summary: types.PlanSummary{ToCreate: 1},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"plan", tpl}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "{}", gotReq.Template)
	assert.False(t, gotReq.ExportExecutionPlan)
}

func TestPlanCmd_OutExplicitlyRequestsAndProtectsExecutionPlan(t *testing.T) {
	t.Setenv("PRAXIS_PLAN_SIGNING_KEY", "0123456789abcdef0123456789abcdef")
	tmp := t.TempDir()
	tpl := filepath.Join(tmp, "stack.cue")
	out := filepath.Join(tmp, "saved-plan.json")
	require.NoError(t, os.WriteFile(tpl, []byte(`{}`), 0644))

	var gotReq types.PlanRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		_ = json.NewEncoder(w).Encode(types.PlanResponse{
			Plan: &types.PlanResult{},
			ExecutionPlan: &types.ExecutionPlan{
				DeploymentKey: "saved-plan-test",
				Resources:     []types.ExecutionPlanResource{},
			},
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"plan", tpl, "--out", out}, srv.URL)
	require.NoError(t, err)
	assert.True(t, gotReq.ExportExecutionPlan)
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())
}

func TestPlanCmd_TemplateName_Success(t *testing.T) {
	var gotReq types.PlanDeployRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/PraxisCommandService/PlanDeploy", r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		resp := types.PlanDeployResponse{
			Plan: &types.PlanResult{Summary: types.PlanSummary{ToCreate: 1}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"plan", "stack1"}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "stack1", gotReq.Template)
}

func TestPlanCmd_MissingFile(t *testing.T) {
	_, _, err := executeCmd(t, []string{"plan", "/nonexistent/file.cue"}, "http://unused")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read template")
}

func TestPlanCmd_NoArgs(t *testing.T) {
	_, _, err := executeCmd(t, []string{"plan"}, "http://unused")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "accepts 1 arg")
}

func TestPlanCmd_WithVariables(t *testing.T) {
	tmp := t.TempDir()
	tpl := filepath.Join(tmp, "stack.cue")
	require.NoError(t, os.WriteFile(tpl, []byte(`{}`), 0644))

	var gotReq types.PlanRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.PlanResponse{Plan: &types.PlanResult{}})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"plan", tpl, "--var", "env=prod", "--var", "region=us-east-1"}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "prod", gotReq.Variables["env"])
	assert.Equal(t, "us-east-1", gotReq.Variables["region"])
}

// ---------------------------------------------------------------------------
// get
// ---------------------------------------------------------------------------

func TestGetCmd_Deployment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/DeploymentStateObj/my-app/GetDetail", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.DeploymentDetail{
			Key:    "my-app",
			Status: types.DeploymentComplete,
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"get", "Deployment/my-app"}, srv.URL)
	require.NoError(t, err)
}

func TestGetCmd_InvalidArg(t *testing.T) {
	_, _, err := executeCmd(t, []string{"get", "noformat"}, "http://unused")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected Kind/Key")
}

func TestGetCmd_NoArgs(t *testing.T) {
	_, _, err := executeCmd(t, []string{"get"}, "http://unused")
	require.Error(t, err)
}

func TestGetCmd_Resource(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(withResourceKeyResolution(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "Ready"})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"get", "S3Bucket/my-bucket"}, srv.URL)
	require.NoError(t, err)
	// Should have called GetResourceStatus and GetResourceOutputs
	require.GreaterOrEqual(t, len(paths), 1)
}

func TestGetCmd_ResourceIncludesReconcilePolicyAndConditions(t *testing.T) {
	now := time.Now().UTC()
	status := &types.StatusResponse{
		Status:        types.StatusReady,
		Mode:          types.ModeManaged,
		Reconcile:     types.ReconcileModeObserve,
		IgnoreChanges: []string{"spec.tags.owner"},
		Generation:    2,
		Conditions: []types.Condition{{
			Type: types.ConditionDriftFree, Status: types.ConditionFalse,
			Reason: types.ReasonDriftDetected, Message: "provider state differs from desired state",
			LastTransitionTime: now,
		}},
	}
	got := resourceResult("S3Bucket", "my-bucket", status, nil, nil)
	assert.Equal(t, types.StatusReady, got["status"])
	assert.Equal(t, types.ModeManaged, got["mode"])
	assert.Equal(t, types.ReconcileModeObserve, got["reconcile"])
	assert.Equal(t, []string{"spec.tags.owner"}, got["ignoreChanges"])
	conditions, ok := got["conditions"].([]types.Condition)
	require.True(t, ok)
	require.Len(t, conditions, 1)
	assert.Equal(t, types.ConditionDriftFree, conditions[0].Type)
	assert.Equal(t, types.ConditionFalse, conditions[0].Status)
}

// Canonical resource keys may contain slashes (e.g. hierarchical log group or
// SSM parameter names). The ingress client splices the key into the URL path
// verbatim, so the CLI must percent-encode it — otherwise the key's slashes
// are parsed as extra path segments and Restate rejects the request.
func TestGetCmd_Resource_SlashKeyIsEscaped(t *testing.T) {
	var escapedPaths []string
	srv := httptest.NewServer(withResourceKeyResolution(t, func(w http.ResponseWriter, r *http.Request) {
		escapedPaths = append(escapedPaths, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "Ready"})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"get", "LogGroup/us-east-1~/aws/lambda/app"}, srv.URL)
	require.NoError(t, err)
	require.NotEmpty(t, escapedPaths)
	assert.Equal(t, "/LogGroup/123456789012~us-east-1~%2Faws%2Flambda%2Fapp/GetStatus", escapedPaths[0])
}

// ---------------------------------------------------------------------------
// delete
// ---------------------------------------------------------------------------

func TestDeleteCmd_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetDetail"):
			_ = json.NewEncoder(w).Encode(&types.DeploymentDetail{
				Key:    "my-app",
				Status: types.DeploymentComplete,
				Resources: []types.DeploymentResource{
					{Name: "bucket", Kind: "S3Bucket", Key: "my-bucket", Status: types.DeploymentResourceReady},
					{Name: "policy", Kind: "S3BucketPolicy", Key: "my-bucket-policy", Status: types.DeploymentResourceReady, DependsOn: []string{"bucket"}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(types.DeleteDeploymentResponse{
				DeploymentKey: "my-app",
				Status:        types.DeploymentDeleting,
			})
		}
	}))
	defer srv.Close()

	// Use --yes to skip interactive prompt.
	_, _, err := executeCmd(t, []string{"delete", "Deployment/my-app", "--yes"}, srv.URL)
	require.NoError(t, err)
}

func TestDeleteCmd_Rollback(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.DeleteDeploymentResponse{
			DeploymentKey: "my-app",
			Status:        types.DeploymentDeleting,
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"delete", "Deployment/my-app", "--yes", "--rollback"}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "/PraxisCommandService/RollbackDeployment", gotPath)
}

func TestDeleteCmd_CloudResource(t *testing.T) {
	srv := httptest.NewServer(withResourceKeyResolution(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/PraxisCommandService/DeleteResource", r.URL.Path)
		var request types.DeleteResourceRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		assert.Equal(t, types.DeleteResourceRequest{Kind: "S3Bucket", Key: "123456789012~my-bucket"}, request)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(nil)
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"delete", "S3Bucket/my-bucket", "--yes"}, srv.URL)
	require.NoError(t, err)
}

func TestDeleteCmd_NoArgs(t *testing.T) {
	_, _, err := executeCmd(t, []string{"delete"}, "http://unused")
	require.Error(t, err)
}

// ---------------------------------------------------------------------------
// list
// ---------------------------------------------------------------------------

func TestListCmd_Deployments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/DeploymentIndex/global/List", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.DeploymentSummary{
			{Key: "app-1", Status: types.DeploymentComplete, Resources: 3},
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"list", "deployments"}, srv.URL)
	require.NoError(t, err)
}

func TestListCmd_CloudResourceKind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ResourceIndex/global/Query" {
			w.Header().Set("Content-Type", "application/json")
			type resourceIndexEntry struct {
				Kind          string `json:"kind"`
				Key           string `json:"key"`
				DeploymentKey string `json:"deploymentKey"`
				ResourceName  string `json:"resourceName"`
				Workspace     string `json:"workspace,omitempty"`
				Status        string `json:"status"`
			}
			_ = json.NewEncoder(w).Encode([]resourceIndexEntry{
				{Kind: "S3Bucket", Key: "my-bucket", DeploymentKey: "app-1", ResourceName: "my-bucket", Workspace: "dev", Status: "Ready"},
			})
		}
	}))
	defer srv.Close()

	// Table output — just verify no error (renderer writes to os.Stdout directly)
	_, _, err := executeCmd(t, []string{"list", "S3Bucket"}, srv.URL)
	require.NoError(t, err)

	// JSON output — captured via printJSON which writes to os.Stdout
	_, _, err = executeCmd(t, []string{"list", "S3Bucket", "-o", "json"}, srv.URL)
	require.NoError(t, err)
}

func TestListCmd_NoArgs(t *testing.T) {
	_, _, err := executeCmd(t, []string{"list"}, "http://unused")
	require.Error(t, err)
}

func TestListCmd_DeploymentAliases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]types.DeploymentSummary{})
	}))
	defer srv.Close()

	for _, alias := range []string{"deployments", "deployment", "deploy"} {
		_, _, err := executeCmd(t, []string{"list", alias}, srv.URL)
		require.NoError(t, err, "alias %q should work", alias)
	}
}

// ---------------------------------------------------------------------------
// deploy
// ---------------------------------------------------------------------------

func TestDeployCmd_NoArgs(t *testing.T) {
	_, _, err := executeCmd(t, []string{"deploy"}, "http://unused")
	require.Error(t, err)
}

func TestDeployCmd_File_MissingFile(t *testing.T) {
	_, _, err := executeCmd(t, []string{"deploy", "/nonexistent.cue"}, "http://unused")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read template")
}

func TestDeployCmd_File_NoChanges(t *testing.T) {
	tmp := t.TempDir()
	tpl := filepath.Join(tmp, "stack.cue")
	require.NoError(t, os.WriteFile(tpl, []byte(`{}`), 0644))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Plan returns no changes so deploy exits before Apply.
		_ = json.NewEncoder(w).Encode(types.PlanResponse{
			Plan: &types.PlanResult{Summary: types.PlanSummary{}},
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"deploy", tpl, "--yes"}, srv.URL)
	require.NoError(t, err)
}

func TestDeployCmd_File_AppliesInlineTemplate(t *testing.T) {
	tmp := t.TempDir()
	tpl := filepath.Join(tmp, "stack.cue")
	require.NoError(t, os.WriteFile(tpl, []byte(`{}`), 0644))

	callCount := 0
	var gotApply types.ApplyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/json")
		if callCount == 1 {
			_ = json.NewEncoder(w).Encode(types.PlanResponse{
				Plan: &types.PlanResult{Summary: types.PlanSummary{ToCreate: 1}},
			})
			return
		}
		assert.Equal(t, "/PraxisCommandService/Apply", r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&gotApply)
		_ = json.NewEncoder(w).Encode(types.ApplyResponse{
			DeploymentKey: "app-inline",
			Status:        types.DeploymentRunning,
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"deploy", tpl, "--yes"}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "{}", gotApply.Template)
	assert.Equal(t, tpl, gotApply.TemplatePath)
}

func TestDeployCmd_Template_UsesRegisteredTemplate(t *testing.T) {
	callCount := 0
	var gotDeploy types.DeployRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "application/json")
		if callCount == 1 {
			assert.Equal(t, "/PraxisCommandService/PlanDeploy", r.URL.Path)
			_ = json.NewEncoder(w).Encode(types.PlanDeployResponse{
				Plan: &types.PlanResult{Summary: types.PlanSummary{ToCreate: 1}},
			})
			return
		}
		assert.Equal(t, "/PraxisCommandService/Deploy", r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&gotDeploy)
		_ = json.NewEncoder(w).Encode(types.DeployResponse{
			DeploymentKey: "app-template",
			Status:        types.DeploymentRunning,
		})
	}))
	defer srv.Close()

	_, _, err := executeCmd(t, []string{"deploy", "stack1", "--yes"}, srv.URL)
	require.NoError(t, err)
	assert.Equal(t, "stack1", gotDeploy.Template)
}

// ---------------------------------------------------------------------------
// parseVariables
// ---------------------------------------------------------------------------

func TestParseVariables(t *testing.T) {
	vars, err := parseVariables([]string{"key1=value1", "key2=value2"})
	require.NoError(t, err)
	assert.Equal(t, "value1", vars["key1"])
	assert.Equal(t, "value2", vars["key2"])
}

func TestParseVariables_Malformed(t *testing.T) {
	_, err := parseVariables([]string{"noequals"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expected key=value")
}

func TestParseVariables_EmptyKey(t *testing.T) {
	_, err := parseVariables([]string{"=value"})
	require.Error(t, err)
}

func TestParseVariables_NilSlice(t *testing.T) {
	vars, err := parseVariables(nil)
	require.NoError(t, err)
	assert.Nil(t, vars)
}
