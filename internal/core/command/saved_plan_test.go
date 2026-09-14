package command

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/mocks"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/pkg/types"
)

type mismatchingRollbackAuth struct{}

func (mismatchingRollbackAuth) GetCredentials(restate.Context, string) (aws.Config, error) {
	return aws.Config{}, nil
}

func (mismatchingRollbackAuth) RefreshCredentials(restate.Context, string) (aws.Config, error) {
	return aws.Config{}, nil
}

func (mismatchingRollbackAuth) GetAccountIdentity(restate.Context, string) (authservice.AccountIdentity, error) {
	return authservice.AccountIdentity{AccountID: "999999999999"}, nil
}

func TestRollbackTo_NilSnapshotFailsBeforeSubmission(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	mockCtx.EXPECT().MockObjectClient(orchestrator.DeploymentStateServiceName, "app", "ListGenerations").
		RequestAndReturn(restate.Void{}, []orchestrator.GenerationRecord{{
			Generation: 1, FinalStatus: types.DeploymentComplete,
		}}, nil)
	mockCtx.EXPECT().MockObjectClient(orchestrator.DeploymentStateServiceName, "app", "GetPlanSnapshot").
		RequestAndReturn(int64(1), (*orchestrator.DeploymentPlan)(nil), nil)

	service := &PraxisCommandService{}
	_, err := service.RollbackTo(restate.WithMockContext(mockCtx), types.RollbackToRequest{
		DeploymentKey: "app",
		ToGeneration:  1,
	})
	require.Error(t, err)
	assert.True(t, restate.IsTerminalError(err))
	assert.Equal(t, restate.Code(409), restate.ErrorCode(err))
	assert.Contains(t, err.Error(), "has no plan snapshot")
}

func TestRollbackTo_RejectsChangedAccountBeforeSubmission(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	mockCtx.EXPECT().MockObjectClient(orchestrator.DeploymentStateServiceName, "app", "ListGenerations").
		RequestAndReturn(restate.Void{}, []orchestrator.GenerationRecord{{
			Generation: 1, FinalStatus: types.DeploymentComplete,
		}}, nil)
	mockCtx.EXPECT().MockObjectClient(orchestrator.DeploymentStateServiceName, "app", "GetPlanSnapshot").
		RequestAndReturn(int64(1), &orchestrator.DeploymentPlan{
			Key: "app", Account: "prod", AccountID: "123456789012", CreatedAt: time.Now().UTC(),
			TemplatePath: "inline://historical",
			Resources: []orchestrator.PlanResource{{
				Name: "bucket", Kind: "S3Bucket", Account: "prod", AccountID: "123456789012",
				DriverService: "S3Bucket", Key: "123456789012~bucket",
				Spec:         json.RawMessage(`{"apiVersion":"praxis.io/alpha","kind":"S3Bucket","metadata":{"name":"bucket"},"spec":{"account":"prod","region":"us-east-1"}}`),
				Dependencies: []string{}, Expressions: map[string]string{},
			}}}, nil)

	service := &PraxisCommandService{auth: mismatchingRollbackAuth{}}
	_, err := service.RollbackTo(restate.WithMockContext(mockCtx), types.RollbackToRequest{
		DeploymentKey: "app", ToGeneration: 1,
	})
	require.Error(t, err)
	assert.True(t, restate.IsTerminalError(err))
	assert.Equal(t, restate.Code(409), restate.ErrorCode(err))
	assert.Contains(t, err.Error(), `account alias "prod" resolved to AWS account 999999999999`)
}

func TestWriteAndReadSavedPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	saved := types.SavedPlan{
		Version: SavedPlanVersion,
		Plan: types.ExecutionPlan{
			DeploymentKey: "demo",
			Account:       "dev",
			Targets:       []string{"bucket"},
			Resources: []types.ExecutionPlanResource{{
				Name: "bucket",
				Kind: "S3Bucket",
				Key:  "my-bucket",
				Spec: json.RawMessage(`{"kind":"S3Bucket","spec":{"region":"us-east-1"}}`),
			}},
		},
		ContentHash: "abc123",
		CreatedAt:   time.Date(2024, time.January, 15, 10, 30, 22, 0, time.UTC),
	}

	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	require.NoError(t, WriteSavedPlanFile(path, saved))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	loaded, err := ReadSavedPlanFile(path)
	require.NoError(t, err)
	assert.Equal(t, saved.Version, loaded.Version)
	assert.Equal(t, saved.Plan.DeploymentKey, loaded.Plan.DeploymentKey)
	assert.Equal(t, saved.Plan.Targets, loaded.Plan.Targets)
	assert.JSONEq(t, string(saved.Plan.Resources[0].Spec), string(loaded.Plan.Resources[0].Spec))
}

func TestReadSavedPlanRejectsNonAlphaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":"beta"}`), 0o600))
	_, err := ReadSavedPlanFile(path)
	require.ErrorContains(t, err, `unsupported saved plan version "beta"; expected "alpha"`)
}

func TestVerifySavedPlan_WithSignature(t *testing.T) {
	createdAt := time.Date(2026, time.August, 26, 12, 0, 0, 0, time.UTC)
	plan := types.ExecutionPlan{
		DeploymentKey: "demo",
		Resources: []types.ExecutionPlanResource{{
			Name: "bucket",
			Kind: "S3Bucket",
			Key:  "my-bucket",
			Spec: json.RawMessage(`{"kind":"S3Bucket"}`),
		}},
	}
	hash, err := ComputeSavedPlanHash(plan)
	require.NoError(t, err)

	saved := types.SavedPlan{
		Version:     SavedPlanVersion,
		Plan:        plan,
		ContentHash: hash,
		CreatedAt:   createdAt,
	}
	saved.Signature, err = SignSavedPlan(saved, []byte("secret"))
	require.NoError(t, err)

	require.NoError(t, VerifySavedPlan(saved, []byte("secret")))
	require.Error(t, VerifySavedPlan(saved, []byte("other-secret")))

	tampered := saved
	tampered.CreatedAt = tampered.CreatedAt.Add(time.Hour)
	require.ErrorContains(t, VerifySavedPlan(tampered, []byte("secret")), "signature verification failed")
}

func TestMissingDeploymentResources_ReverseTopoOrder(t *testing.T) {
	state := &orchestrator.DeploymentState{
		Resources: map[string]*orchestrator.ResourceState{
			"vpc":      {Name: "vpc", Kind: "VPC", Key: "vpc", Status: types.DeploymentResourceReady},
			"subnet":   {Name: "subnet", Kind: "Subnet", Key: "subnet", DependsOn: []string{"vpc"}, Status: types.DeploymentResourceReady},
			"instance": {Name: "instance", Kind: "EC2Instance", Key: "instance", DependsOn: []string{"subnet"}, Status: types.DeploymentResourceReady},
		},
	}
	desired := []orchestrator.PlanResource{{Name: "vpc", Kind: "VPC", Key: "vpc"}}

	missing := missingDeploymentResources(state, desired)
	require.Len(t, missing, 2)
	assert.Equal(t, "instance", missing[0].Name)
	assert.Equal(t, "subnet", missing[1].Name)
}

func TestMissingDeploymentResources_SameNameChangedIdentityIsReplacement(t *testing.T) {
	state := &orchestrator.DeploymentState{
		Resources: map[string]*orchestrator.ResourceState{
			"bucket": {
				Name: "bucket", Kind: "S3Bucket",
				Key: "123456789012~old-name", Status: types.DeploymentResourceReady,
			},
		},
	}
	desired := []orchestrator.PlanResource{{
		Name: "bucket", Kind: "S3Bucket", Key: "123456789012~new-name",
	}}

	missing := missingDeploymentResources(state, desired)
	require.Len(t, missing, 1)
	assert.Equal(t, "123456789012~old-name", missing[0].Key)
}

func TestMissingDeploymentResources_SameIdentityIsRetained(t *testing.T) {
	state := &orchestrator.DeploymentState{
		Resources: map[string]*orchestrator.ResourceState{
			"bucket": {
				Name: "bucket", Kind: "S3Bucket",
				Key: "123456789012~shared", Status: types.DeploymentResourceReady,
			},
		},
	}
	desired := []orchestrator.PlanResource{{
		Name: "bucket", Kind: "S3Bucket", Key: "123456789012~shared",
	}}

	assert.Empty(t, missingDeploymentResources(state, desired))
}

func TestMissingDeletionsForPlan_SkipsDetachedStatusesAndOrphanPolicy(t *testing.T) {
	state := &orchestrator.DeploymentState{
		Resources: map[string]*orchestrator.ResourceState{
			"pending": {Name: "pending", Kind: "S3Bucket", Key: "pending", Status: types.DeploymentResourcePending},
			"orphan": {
				Name:   "orphan",
				Kind:   "S3Bucket",
				Key:    "orphan",
				Status: types.DeploymentResourceReady,
				Lifecycle: &types.LifecyclePolicy{
					DeletionPolicy: types.DeletionPolicyOrphan,
				},
			},
			"delete-me": {Name: "delete-me", Kind: "S3Bucket", Key: "delete-me", Status: types.DeploymentResourceReady},
		},
	}

	missing := missingDeletionsForPlan(state, nil)
	require.Len(t, missing, 1)
	assert.Equal(t, "delete-me", missing[0].Name)
}
