package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/shirvan/praxis/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeploy_SubmitsExplicitReplacementWhenPlanIsEmpty(t *testing.T) {
	templatePath := filepath.Join(t.TempDir(), "stack.cue")
	require.NoError(t, os.WriteFile(templatePath, []byte("{}"), 0600))
	var apply types.ApplyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/PraxisCommandService/Plan":
			_ = json.NewEncoder(w).Encode(types.PlanResponse{Plan: &types.PlanResult{}})
		case "/PraxisCommandService/Apply":
			require.NoError(t, json.NewDecoder(r.Body).Decode(&apply))
			_ = json.NewEncoder(w).Encode(types.ApplyResponse{DeploymentKey: "stack", Status: types.DeploymentPending})
		default:
			t.Fatalf("unexpected request path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	flags := &rootFlags{endpoint: srv.URL, plain: true}
	err := deployFromFile(context.Background(), flags, templatePath, deployOpts{
		yes:     true,
		replace: []string{"bucket"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"bucket"}, apply.Replace)
}

func TestDeployOperationRequested_OnlyExplicitActionsBypassEmptyPlan(t *testing.T) {
	assert.False(t, deployOperationRequested(deployOpts{allowReplace: true}))
	assert.True(t, deployOperationRequested(deployOpts{replace: []string{"bucket"}}))
	assert.True(t, deployOperationRequested(deployOpts{orphanRemoved: true}))
}
