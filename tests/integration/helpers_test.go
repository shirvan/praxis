//go:build integration

// Package integration contains end-to-end tests for Praxis drivers.
// These tests require Docker (Testcontainers starts Restate automatically)
// and a running Moto instance with S3 support.
//
// Run with: go test ./tests/integration/... -v -tags=integration -timeout=60m
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/restatedev/sdk-go/ingress"
	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/core/orchestrator"

	"github.com/shirvan/praxis/internal/drivers/s3"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

// motoEndpoint is the URL for the Moto (mock AWS) instance.
// In CI, this is the same host; in Docker-based tests, it's the container network.
const motoEndpoint = "http://localhost:4566"

const integrationAccountName = "local"
const integrationAccountID = "123456789012"

func configureLocalAccount(t *testing.T) {
	t.Helper()
	t.Setenv("PRAXIS_ACCOUNT_NAME", integrationAccountName)
	t.Setenv("PRAXIS_ACCOUNT_REGION", "us-east-1")
	t.Setenv("PRAXIS_ACCOUNT_CREDENTIAL_SOURCE", "static")
	t.Setenv("PRAXIS_ACCOUNT_ACCESS_KEY_ID", "test")
	t.Setenv("PRAXIS_ACCOUNT_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_ENDPOINT_URL", motoEndpoint)
}

func accountVariables() map[string]any {
	return map[string]any{"account": integrationAccountName}
}

// validIntegrationDeploymentPlan returns the smallest structurally valid plan
// for tests that need durable deployment state but do not execute its resource.
func validIntegrationDeploymentPlan(deploymentKey, workspaceName string) orchestrator.DeploymentPlan {
	resourceName := "state-" + deploymentKey
	spec := json.RawMessage(fmt.Sprintf(`{
		"apiVersion":"praxis.io/alpha",
		"kind":"S3Bucket",
		"metadata":{"name":%q},
		"spec":{"account":%q,"region":"us-east-1","bucketName":%q}
	}`, resourceName, integrationAccountName, resourceName))
	return orchestrator.DeploymentPlan{
		Key: deploymentKey, Account: integrationAccountName, AccountID: integrationAccountID,
		Workspace: workspaceName, CreatedAt: time.Now().UTC(),
		Resources: []orchestrator.PlanResource{{
			Name: resourceName, Kind: "S3Bucket", DriverService: "S3Bucket",
			Account: integrationAccountName, AccountID: integrationAccountID,
			Key: integrationAccountID + "~us-east-1~" + resourceName, Spec: spec,
		}},
	}
}

func provisionRequest(t testing.TB, spec any) types.ProvisionRequest {
	t.Helper()
	encoded, err := json.Marshal(spec)
	require.NoError(t, err)
	return types.ProvisionRequest{
		Spec:      encoded,
		Lifecycle: types.NormalizeLifecyclePolicy(nil),
	}
}

// setupS3Driver starts a Restate test environment with the S3 driver registered.
// It returns an ingress client for invoking handlers and a raw S3 client for
// directly inspecting state in Moto.
func setupS3Driver(t *testing.T) (*ingress.Client, *s3sdk.Client) {
	t.Helper()
	configureLocalAccount(t)

	awsCfg := motoAWSConfig(t)
	s3Client := awsclient.NewS3Client(awsCfg)
	driver := s3.NewGenericS3BucketDriver(authservice.NewAuthClient())

	ingressClient := setupDriverEventingEnv(t, driver)
	return ingressClient, s3Client
}

// motoAWSConfig returns an AWS config pointing at Moto
// with dummy credentials (Moto accepts any credentials).
func motoAWSConfig(t *testing.T) aws.Config {
	t.Helper()

	cfg, err := awsconfig.LoadDefaultConfig(context.Background(),
		awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(aws.CredentialsProviderFunc(
			func(ctx context.Context) (aws.Credentials, error) {
				return aws.Credentials{
					AccessKeyID:     "test",
					SecretAccessKey: "test",
				}, nil
			},
		)),
	)
	if err != nil {
		t.Fatal(err)
	}

	cfg.BaseEndpoint = aws.String(motoEndpoint)
	return cfg
}

// resetMoto resets all Moto state via the /moto-api/reset endpoint.
// This clears stale idempotency tokens (e.g. ACM RequestCertificate) that
// survive certificate deletion and cause 500 errors on re-deploy.
func resetMoto(t *testing.T) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		fmt.Sprintf("%s/moto-api/reset", motoEndpoint), nil)
	require.NoError(t, err, "building moto reset request")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "resetting moto state")
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, "moto reset should return 200")
	t.Log("Moto state reset")
}
