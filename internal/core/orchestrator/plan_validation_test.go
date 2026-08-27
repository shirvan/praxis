package orchestrator

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validTestDeploymentPlan() DeploymentPlan {
	return DeploymentPlan{
		Key: "demo", Account: "prod", AccountID: "123456789012",
		CreatedAt: time.Date(2026, time.August, 26, 12, 0, 0, 0, time.UTC),
		Resources: []PlanResource{{
			Name: "bucket", Kind: "S3Bucket", DriverService: "S3Bucket",
			Account: "prod", AccountID: "123456789012", Key: "123456789012~assets",
			Spec: json.RawMessage(`{
				"apiVersion":"praxis.io/alpha",
				"kind":"S3Bucket",
				"metadata":{"name":"assets"},
				"spec":{"region":"us-east-1","bucketName":"assets"}
			}`),
		}},
	}
}

func TestValidateDeploymentPlan_AcceptsCanonicalPlan(t *testing.T) {
	require.NoError(t, ValidateDeploymentPlan("demo", validTestDeploymentPlan()))
}

func TestValidateDeploymentPlan_RejectsTamperedIdentityAndMetadata(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*DeploymentPlan)
		want   string
	}{
		{name: "object key", mutate: func(plan *DeploymentPlan) { plan.Key = "other" }, want: "does not match object key"},
		{name: "account scope", mutate: func(plan *DeploymentPlan) { plan.Resources[0].Key = "210987654321~assets" }, want: "does not match accountId"},
		{name: "driver service", mutate: func(plan *DeploymentPlan) { plan.Resources[0].DriverService = "Other" }, want: "driverService must equal kind"},
		{name: "spec kind", mutate: func(plan *DeploymentPlan) {
			plan.Resources[0].Spec = json.RawMessage(`{"apiVersion":"praxis.io/alpha","kind":"VPC","metadata":{"name":"assets"},"spec":{}}`)
		}, want: "does not match plan kind"},
		{name: "dependencies", mutate: func(plan *DeploymentPlan) { plan.Resources[0].Dependencies = []string{"missing"} }, want: "dependency metadata does not match"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := validTestDeploymentPlan()
			test.mutate(&plan)
			err := ValidateDeploymentPlan("demo", plan)
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.want)
		})
	}
}

func TestValidateDeploymentPlan_RejectsDuplicateManagedIdentity(t *testing.T) {
	plan := validTestDeploymentPlan()
	second := plan.Resources[0]
	second.Name = "other"
	plan.Resources = append(plan.Resources, second)

	err := ValidateDeploymentPlan("demo", plan)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "same managed identity")
}
