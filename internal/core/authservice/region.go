package authservice

import (
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"
)

// ResolveAWSConfig resolves an account credential snapshot and applies an
// explicit resource region. An empty region retains the account default.
func ResolveAWSConfig(ctx restate.Context, auth AuthClient, accountAlias, region string) (aws.Config, error) {
	cfg, err := auth.GetCredentials(ctx, accountAlias)
	if err != nil {
		return aws.Config{}, err
	}
	if region = strings.TrimSpace(region); region != "" {
		cfg.Region = region
	}
	return cfg, nil
}
