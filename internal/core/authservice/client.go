package authservice

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	stssdk "github.com/aws/aws-sdk-go-v2/service/sts"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/auth"
)

// AuthClient is the interface that drivers and Core components use to
// resolve AWS credentials. It abstracts over the credential resolution
// mechanism so production code uses Restate RPC (RestateAuthClient) while
// tests use a direct in-process registry (LocalAuthClient).
type AuthClient interface {
	// GetCredentials resolves an aws.Config with valid credentials for the
	// given account alias. The alias maps to a configured account in the
	// AuthService; "default" is used when alias is empty.
	GetCredentials(ctx restate.Context, accountAlias string) (aws.Config, error)

	// GetAccountIdentity resolves the stable AWS account ID behind an
	// operator-defined alias. Resource identity must use AccountID rather than
	// the mutable alias.
	GetAccountIdentity(ctx restate.Context, accountAlias string) (AccountIdentity, error)
}

// RestateAuthClient resolves credentials via Restate RPC to the Auth Service.
// This is the production implementation. It sends an RPC to the AuthService
// Virtual Object keyed by account alias, which handles caching, refresh,
// and STS operations internally.
type RestateAuthClient struct{}

// NewAuthClient creates a new RestateAuthClient.
func NewAuthClient() *RestateAuthClient {
	return &RestateAuthClient{}
}

// GetCredentials calls the AuthService via Restate RPC and reconstructs an
// aws.Config from the returned credential data. The account alias defaults
// to "default" when empty, which maps to the bootstrap account from env vars.
func (c *RestateAuthClient) GetCredentials(ctx restate.Context, accountAlias string) (aws.Config, error) {
	_, creds, err := c.credentialResponse(ctx, accountAlias)
	if err != nil {
		return aws.Config{}, err
	}

	return buildAWSConfig(creds)
}

func (c *RestateAuthClient) GetAccountIdentity(ctx restate.Context, accountAlias string) (AccountIdentity, error) {
	alias, creds, err := c.credentialResponse(ctx, accountAlias)
	if err != nil {
		return AccountIdentity{}, err
	}
	if !validAWSAccountID(creds.AccountID) {
		return AccountIdentity{}, fmt.Errorf("auth: account %q returned invalid AWS account ID %q", alias, creds.AccountID)
	}
	return AccountIdentity{Alias: alias, AccountID: creds.AccountID}, nil
}

func (*RestateAuthClient) credentialResponse(ctx restate.Context, accountAlias string) (string, CredentialResponse, error) {
	alias := strings.TrimSpace(accountAlias)
	if alias == "" {
		alias = "default"
	}
	creds, err := restate.Object[CredentialResponse](ctx, ServiceName, alias, "GetCredentials").Request(alias)
	if err != nil {
		return alias, CredentialResponse{}, fmt.Errorf("auth: get credentials for %q: %w", alias, err)
	}
	return alias, creds, nil
}

// LocalAuthClient resolves credentials directly via auth.Registry.
// Used in tests that don't run a full Restate environment. This bypasses
// the durable caching and proactive refresh that the AuthService provides.
type LocalAuthClient struct {
	registry *auth.Registry
}

// NewLocalAuthClient wraps an existing auth.Registry as an AuthClient.
func NewLocalAuthClient(registry *auth.Registry) *LocalAuthClient {
	return &LocalAuthClient{registry: registry}
}

func (c *LocalAuthClient) GetCredentials(_ restate.Context, accountAlias string) (aws.Config, error) {
	return c.registry.Resolve(accountAlias)
}

func (c *LocalAuthClient) GetAccountIdentity(ctx restate.Context, accountAlias string) (AccountIdentity, error) {
	alias := strings.TrimSpace(accountAlias)
	if alias == "" {
		alias = "default"
	}
	cfg, err := c.registry.Resolve(alias)
	if err != nil {
		return AccountIdentity{}, err
	}
	accountID, err := restate.Run(ctx, func(runCtx restate.RunContext) (string, error) {
		result, err := stssdk.NewFromConfig(cfg).GetCallerIdentity(runCtx, &stssdk.GetCallerIdentityInput{})
		if err != nil {
			return "", fmt.Errorf("sts:GetCallerIdentity: %w", err)
		}
		return aws.ToString(result.Account), nil
	})
	if err != nil {
		return AccountIdentity{}, fmt.Errorf("auth: resolve account identity for %q: %w", alias, err)
	}
	if !validAWSAccountID(accountID) {
		return AccountIdentity{}, fmt.Errorf("auth: account %q returned invalid AWS account ID %q", alias, accountID)
	}
	return AccountIdentity{Alias: alias, AccountID: accountID}, nil
}

// buildAWSConfig reconstructs an aws.Config from a CredentialResponse.
// For resolved credential strings (static/role sources) it installs a static
// credentials provider. For default-chain credentials it lets the AWS default
// chain (env, shared config, IMDS) resolve credentials directly — the
// response carries no usable key material in that case. If EndpointURL is
// set (Moto), configures BaseEndpoint for local development.
func buildAWSConfig(creds CredentialResponse) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(creds.Region),
	}
	if creds.Source != SourceDefaultChain {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken,
			),
		))
	}

	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("build aws.Config from credentials: %w", err)
	}

	if creds.EndpointURL != "" {
		cfg.BaseEndpoint = aws.String(creds.EndpointURL)
	}

	return cfg, nil
}
