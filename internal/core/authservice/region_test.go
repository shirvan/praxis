package authservice

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type regionAuthClient struct{ cfg aws.Config }

func (c regionAuthClient) GetCredentials(restate.Context, string) (aws.Config, error) {
	return c.cfg, nil
}
func (regionAuthClient) RefreshCredentials(restate.Context, string) (aws.Config, error) {
	return aws.Config{}, nil
}
func (regionAuthClient) GetAccountIdentity(restate.Context, string) (AccountIdentity, error) {
	return AccountIdentity{}, nil
}

func TestResolveAWSConfig_UsesExplicitResourceRegion(t *testing.T) {
	ctx := restate.Context(nil)
	client := regionAuthClient{cfg: aws.Config{Region: "us-west-2"}}

	cfg, err := ResolveAWSConfig(ctx, client, "production", "eu-west-1")
	require.NoError(t, err)
	assert.Equal(t, "eu-west-1", cfg.Region)
}

func TestResolveAWSConfig_KeepsAccountDefaultForEmptyRegion(t *testing.T) {
	ctx := restate.Context(nil)
	client := regionAuthClient{cfg: aws.Config{Region: "us-west-2"}}

	cfg, err := ResolveAWSConfig(ctx, client, "production", "  ")
	require.NoError(t, err)
	assert.Equal(t, "us-west-2", cfg.Region)
}
