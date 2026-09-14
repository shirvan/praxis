package authservice

import (
	"context"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/mocks"
	"github.com/shirvan/praxis/internal/core/auth"
	"github.com/shirvan/praxis/internal/drivers/awserr"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type refreshTestClient struct {
	refreshed int
	config    aws.Config
}

func (*refreshTestClient) GetCredentials(restate.Context, string) (aws.Config, error) {
	return aws.Config{}, nil
}

func (c *refreshTestClient) RefreshCredentials(restate.Context, string) (aws.Config, error) {
	c.refreshed++
	return c.config, nil
}

func (*refreshTestClient) GetAccountIdentity(restate.Context, string) (AccountIdentity, error) {
	return AccountIdentity{}, nil
}

func expectRunExec(t *testing.T, ctx *mocks.MockContext) {
	t.Helper()
	ctx.On("Run", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		fn := args.Get(0).(func(restate.RunContext) (any, error))
		value, err := fn(ctx)
		require.NoError(t, err)
		reflect.ValueOf(args.Get(1)).Elem().Set(reflect.ValueOf(value))
	}).Return(nil)
}

func TestRestateAuthClient_FirstScopedConfigSeesRefresh(t *testing.T) {
	initial := mocks.NewMockContext(t)
	wrapped := mocks.NewMockContext(t)
	var scope *invocationCredentialScope
	initial.On("Value", mock.Anything).Return(nil)
	initial.EXPECT().Wrap(mock.Anything).Run(func(wrappedContext context.Context) {
		scope, _ = wrappedContext.Value(invocationCredentialsKey{}).(*invocationCredentialScope)
	}).Return(wrapped)
	wrapped.On("Value", invocationCredentialsKey{}).Return(func(any) any { return scope })
	wrapped.On("Value", mock.Anything).Return(nil)
	wrapped.On("Done").Return((<-chan struct{})(nil))

	old := CredentialResponse{AccountID: "123456789012", AccessKeyID: "OLD", SecretAccessKey: "OLDSECRET", Region: "us-east-1"}
	updated := CredentialResponse{AccountID: "123456789012", AccessKeyID: "NEW", SecretAccessKey: "NEWSECRET", Region: "us-east-1"}
	wrapped.EXPECT().MockObjectClient(ServiceName, "prod", "GetCredentials").RequestAndReturn("prod", old, nil)
	expectRunExec(t, wrapped)
	var base restate.Context = restate.WithMockContext(initial)
	ctx := WithCredentialScope(base)
	client := NewAuthClient()
	config, err := client.GetCredentials(ctx, "prod")
	require.NoError(t, err)
	got, err := config.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "OLD", got.AccessKeyID)

	wrapped.EXPECT().MockObjectClient(ServiceName, "prod", "RefreshCredentials").RequestAndReturn("prod", updated, nil)
	expectRunExec(t, wrapped)
	require.NotNil(t, scope)
	require.NoError(t, scope.refreshAll(ctx))

	got, err = config.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "NEW", got.AccessKeyID, "the first returned config keeps the scope-backed provider")
}

func TestInvocationScopesDoNotShareAliases(t *testing.T) {
	first := &invocationCredentialScope{snapshots: map[string]credentialSnapshot{
		"default": {config: aws.Config{Region: "us-east-1"}, credentials: aws.Credentials{AccessKeyID: "A"}},
	}}
	second := &invocationCredentialScope{snapshots: map[string]credentialSnapshot{
		"default": {config: aws.Config{Region: "us-west-2"}, credentials: aws.Credentials{AccessKeyID: "B"}},
	}}
	firstProvider := invocationCredentialsProvider{scope: first, alias: "default"}
	secondProvider := invocationCredentialsProvider{scope: second, alias: "default"}
	firstCredentials, err := firstProvider.Retrieve(context.Background())
	require.NoError(t, err)
	secondCredentials, err := secondProvider.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "A", firstCredentials.AccessKeyID)
	require.Equal(t, "B", secondCredentials.AccessKeyID)
}

func TestLocalAuthClient_EmptyAliasUsesRegistryFallback(t *testing.T) {
	t.Setenv("PRAXIS_ACCOUNT_NAME", "fixture")
	t.Setenv("PRAXIS_ACCOUNT_REGION", "us-west-2")
	t.Setenv("PRAXIS_ACCOUNT_CREDENTIAL_SOURCE", "static")
	t.Setenv("PRAXIS_ACCOUNT_ACCESS_KEY_ID", "FIXTUREKEY")
	t.Setenv("PRAXIS_ACCOUNT_SECRET_ACCESS_KEY", "FIXTURESECRET")
	client := NewLocalAuthClient(auth.LoadFromEnv())
	mockCtx := mocks.NewMockContext(t)
	mockCtx.On("Value", mock.Anything).Return(nil)
	ctx := restate.WithMockContext(mockCtx)

	config, err := client.GetCredentials(ctx, "")
	require.NoError(t, err)
	credentials, err := config.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "FIXTUREKEY", credentials.AccessKeyID)
	require.Equal(t, "us-west-2", config.Region)

	refreshed, err := client.RefreshCredentials(ctx, "")
	require.NoError(t, err)
	credentials, err = refreshed.Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	require.Equal(t, "FIXTUREKEY", credentials.AccessKeyID)
}

func TestRunWithCredentialRefreshRetriesOnlyExpiredStep(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	client := &refreshTestClient{config: aws.Config{Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "NEW", SecretAccessKey: "NEWSECRET"}, nil
	})}}
	scope := &invocationCredentialScope{snapshots: map[string]credentialSnapshot{
		"prod": {
			config:      aws.Config{},
			credentials: aws.Credentials{AccessKeyID: "OLD", SecretAccessKey: "OLDSECRET"},
			client:      client,
		},
	}}
	mockCtx.On("Value", invocationCredentialsKey{}).Return(scope)
	ctx := restate.WithMockContext(mockCtx)

	// The first durable provider step records only the expiry marker. The
	// preceding work of an invocation is outside this helper and is not run.
	mockCtx.On("Run", mock.Anything, mock.Anything).Once().Run(func(args mock.Arguments) {
		fn := args.Get(0).(func(restate.RunContext) (any, error))
		_, err := fn(mockCtx)
		require.Equal(t, credentialExpiredRunCode, restate.ErrorCode(err))
	}).Return(restate.TerminalError(context.DeadlineExceeded, credentialExpiredRunCode))
	expectRunExec(t, mockCtx) // frozen refreshed snapshot
	expectRunExec(t, mockCtx) // retry only the expired provider step

	calls := 0
	result, err := RunWithCredentialRefresh(ctx, func(restate.RunContext) (string, error) {
		calls++
		if calls == 1 {
			return "", &smithy.GenericAPIError{Code: "ExpiredTokenException", Message: "expired"}
		}
		return "done", nil
	}, func(err error) error { return err }, awserr.IsExpiredToken)
	require.NoError(t, err)
	require.Equal(t, "done", result)
	require.Equal(t, 2, calls)
	require.Equal(t, 1, client.refreshed)
}
