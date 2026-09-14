//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdasdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/shirvan/praxis/internal/core/authservice"

	"github.com/shirvan/praxis/internal/drivers/lambdalayer"
	"github.com/shirvan/praxis/internal/infra/awsclient"
	"github.com/shirvan/praxis/pkg/types"
)

func uniqueLayerName(t *testing.T) string {
	t.Helper()
	name := strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	name = strings.ReplaceAll(name, "_", "-")
	if len(name) > 50 {
		name = name[:50]
	}
	return fmt.Sprintf("%s-%d", name, time.Now().UnixNano()%100000)
}

func setupLambdaLayerDriver(t *testing.T) (*ingress.Client, *lambdasdk.Client) {
	t.Helper()
	configureLocalAccount(t)

	awsCfg := motoAWSConfig(t)
	lambdaClient := awsclient.NewLambdaClient(awsCfg)
	driver := lambdalayer.NewGenericLambdaLayerDriver(authservice.NewAuthClient())

	ingressClient := setupDriverEventingEnv(t, driver)
	return ingressClient, lambdaClient
}

func defaultLayerSpec(name string) lambdalayer.LambdaLayerSpec {
	return lambdalayer.LambdaLayerSpec{
		Account:            integrationAccountName,
		Region:             "us-east-1",
		LayerName:          name,
		Description:        "test layer",
		CompatibleRuntimes: []string{"python3.12"},
		Code:               lambdalayer.CodeSpec{ZipFile: minimalLambdaZip()},
	}
}

func TestLambdaLayerProvision_PublishesVersion(t *testing.T) {
	client, lambdaClient := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)
	key := fmt.Sprintf("us-east-1~%s", name)

	outputs, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, defaultLayerSpec(name)))
	require.NoError(t, err)
	assert.Equal(t, name, outputs.LayerName)
	assert.NotEmpty(t, outputs.LayerArn)
	assert.NotEmpty(t, outputs.LayerVersionArn)
	assert.Equal(t, int64(1), outputs.Version)

	// Verify layer exists in Moto
	desc, err := lambdaClient.GetLayerVersion(context.Background(), &lambdasdk.GetLayerVersionInput{
		LayerName:     aws.String(name),
		VersionNumber: aws.Int64(1),
	})
	require.NoError(t, err)
	assert.Contains(t, aws.ToString(desc.LayerArn), name)
}

func TestLambdaLayerProvision_Idempotent(t *testing.T) {
	client, _ := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)
	key := fmt.Sprintf("us-east-1~%s", name)
	spec := defaultLayerSpec(name)

	out1, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.NoError(t, err)

	// Re-provision with same spec should not publish a new version.
	out2, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.NoError(t, err)
	assert.Equal(t, out1.Version, out2.Version)
	assert.Equal(t, out1.LayerVersionArn, out2.LayerVersionArn)
}

func TestLambdaLayerImport_ExistingLayer(t *testing.T) {
	client, lambdaClient := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)

	// Create layer directly in Moto
	_, err := lambdaClient.PublishLayerVersion(context.Background(), &lambdasdk.PublishLayerVersionInput{
		LayerName:          aws.String(name),
		Description:        aws.String("external layer"),
		CompatibleRuntimes: []lambdatypes.Runtime{lambdatypes.RuntimePython312},
		Content:            &lambdatypes.LayerVersionContentInput{ZipFile: minimalLambdaZipBytes()},
	})
	require.NoError(t, err)

	key := fmt.Sprintf("us-east-1~%s", name)
	outputs, err := ingress.Object[types.ImportRef, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Import",
	).Request(t.Context(), types.ImportRef{
		ResourceID: name,
		Account:    integrationAccountName,
		Mode:       types.ModeManaged,
	})
	require.NoError(t, err)
	assert.Equal(t, name, outputs.LayerName)
	assert.NotEmpty(t, outputs.LayerArn)

	status, err := ingress.Object[restate.Void, types.StatusResponse](
		client, lambdalayer.ServiceName, key, "GetStatus",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.StatusReady, status.Status)
}

func TestLambdaLayerDelete_RemovesLayer(t *testing.T) {
	client, lambdaClient := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)
	key := fmt.Sprintf("us-east-1~%s", name)

	outputs, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, defaultLayerSpec(name)))
	require.NoError(t, err)

	_, err = ingress.Object[restate.Void, restate.Void](
		client, lambdalayer.ServiceName, key, "Delete",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)

	// Verify layer version is gone
	_, err = lambdaClient.GetLayerVersion(context.Background(), &lambdasdk.GetLayerVersionInput{
		LayerName:     aws.String(name),
		VersionNumber: aws.Int64(outputs.Version),
	})
	require.Error(t, err, "layer version should be deleted from Moto")
}

func TestLambdaLayerReconcile_DetectsExternalPublish(t *testing.T) {
	client, lambdaClient := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)
	key := fmt.Sprintf("us-east-1~%s", name)

	outputs, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, defaultLayerSpec(name)))
	require.NoError(t, err)
	require.Equal(t, int64(1), outputs.Version)

	// Externally publish a new layer version to introduce drift.
	pubOut, err := lambdaClient.PublishLayerVersion(context.Background(), &lambdasdk.PublishLayerVersionInput{
		LayerName:          aws.String(name),
		Description:        aws.String("externally published version"),
		CompatibleRuntimes: []lambdatypes.Runtime{lambdatypes.RuntimePython312},
		Content:            &lambdatypes.LayerVersionContentInput{ZipFile: minimalLambdaZipBytes()},
	})
	require.NoError(t, err)
	require.Greater(t, pubOut.Version, int64(1), "external publish should create a newer version")

	// Layer versions are immutable, so correction publishes a new version from
	// the persisted desired artifact and makes that version the managed output.
	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](
		client, lambdalayer.ServiceName, key, "Reconcile",
	).Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, result.Drift, "external publish should be detected as drift")
	assert.True(t, result.Correcting, "layer driver should supersede the external version")
	assert.Empty(t, result.Error)

	corrected, err := ingress.Object[restate.Void, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "GetOutputs",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.Greater(t, corrected.Version, pubOut.Version)
	desc, err := lambdaClient.GetLayerVersion(context.Background(), &lambdasdk.GetLayerVersionInput{
		LayerName:     aws.String(name),
		VersionNumber: aws.Int64(corrected.Version),
	})
	require.NoError(t, err)
	assert.Equal(t, defaultLayerSpec(name).Description, aws.ToString(desc.Description))
}

func TestLambdaLayerGetStatus_ReturnsReady(t *testing.T) {
	client, _ := setupLambdaLayerDriver(t)
	name := uniqueLayerName(t)
	key := fmt.Sprintf("us-east-1~%s", name)

	_, err := ingress.Object[types.ProvisionRequest, lambdalayer.LambdaLayerOutputs](
		client, lambdalayer.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, defaultLayerSpec(name)))
	require.NoError(t, err)

	status, err := ingress.Object[restate.Void, types.StatusResponse](
		client, lambdalayer.ServiceName, key, "GetStatus",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.StatusReady, status.Status)
	assert.Equal(t, types.ModeManaged, status.Mode)
}
