// Package authservice implements the centralized AWS credential lifecycle
// manager for Praxis. It runs as a Restate Virtual Object keyed by account
// alias (e.g., "default", "prod-us", "staging"), providing:
//
//   - Credential resolution: static keys, STS AssumeRole, or default chain
//   - Credential caching: avoids redundant STS calls across drivers
//   - Proactive refresh: schedules a durable timer to refresh role credentials
//     before they expire, so drivers never see expired tokens
//   - Runtime configuration: accounts can be registered/updated via the
//     Configure handler without restarting the service
//
// Drivers and Core components access credentials through the AuthClient
// interface (see client.go) which calls this service via Restate RPC.
package authservice

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsarn "github.com/aws/aws-sdk-go-v2/aws/arn"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	restate "github.com/restatedev/sdk-go"
)

// ServiceName is the Restate Virtual Object name for the Auth Service.
const ServiceName = "AuthService"

// AuthService is a Restate Virtual Object that manages AWS credential lifecycle.
// Each instance is keyed by an account-alias (e.g., "prod-us", "staging", "default").
//
// The stsFactory is injected to enable testing with mock STS implementations.
// In production, it creates a real STS client; in tests, it returns a mock
// that avoids actual AWS API calls.
type AuthService struct {
	bootstrap  *AccountsConfig         // env-var seed for first-boot; nil in production
	stsFactory func(aws.Config) STSAPI // creates STS API wrapper; mockable for tests
	baseConfig func(AccountConfig) (aws.Config, error)
}

// NewAuthService creates an AuthService with the default STS factory.
// bootstrap is the env-var seed for first-boot; pass nil in production.
func NewAuthService(bootstrap *AccountsConfig) *AuthService {
	return &AuthService{
		bootstrap:  bootstrap,
		stsFactory: NewSTSAPI,
		baseConfig: resolveBaseConfig,
	}
}

// NewAuthServiceWithFactory creates an AuthService with a custom STS factory (for tests).
func NewAuthServiceWithFactory(bootstrap *AccountsConfig, factory func(aws.Config) STSAPI) *AuthService {
	return &AuthService{
		bootstrap:  bootstrap,
		stsFactory: factory,
		baseConfig: resolveBaseConfig,
	}
}

// ServiceName returns the Restate Virtual Object name.
func (a *AuthService) ServiceName() string {
	return ServiceName
}

// GetCredentials returns cached or fresh AWS credentials for the account-alias key.
// This is the primary entry point called by drivers and Core components.
//
// Flow:
//  1. Resolve account config (Restate state → bootstrap env fallback)
//  2. Check credential cache validity (not expired, >5min remaining)
//  3. If cache hit: return immediately (fast path)
//  4. If cache miss: resolve fresh credentials via the configured source
//  5. Cache the result and return
//
// The unused string parameter exists because Restate handler signatures require
// an input type; the actual account alias comes from restate.Key(ctx).
func (a *AuthService) GetCredentials(ctx restate.ObjectContext, _ string) (CredentialResponse, error) {
	alias := restate.Key(ctx)

	cfg, err := a.resolveConfig(ctx, alias)
	if err != nil {
		return CredentialResponse{}, err
	}

	state, err := restate.Get[*AuthState](ctx, "state")
	if err != nil {
		return CredentialResponse{}, err
	}
	if state == nil {
		state = &AuthState{Config: cfg}
	}

	// Journaled clock: cache-validity branching and refresh-timer delays must
	// be deterministic on Restate replay, so never read the wall clock directly.
	now, err := journaledNow(ctx)
	if err != nil {
		return CredentialResponse{}, err
	}

	// Check cache validity for non-force requests
	if isCacheValidAt(state.CachedCredential, now) && validAWSAccountID(state.AccountID) {
		return buildResponse(state.CachedCredential, cfg, state.AccountID), nil
	}

	// Resolve fresh credentials. Once an alias has been used, it is permanently
	// bound to that AWS account ID so existing driver state can never be
	// retargeted to another account by a credential configuration change.
	boundAccountID := state.AccountID
	if err := a.resolveCredentials(ctx, state, cfg, alias, now); err != nil {
		state.Error = err.Error()
		restate.Set(ctx, "state", state)
		return CredentialResponse{}, err
	}
	if err := enforceAccountBinding(state, boundAccountID, alias); err != nil {
		state.Error = err.Error()
		restate.Set(ctx, "state", state)
		return CredentialResponse{}, err
	}
	a.scheduleCachedRefresh(ctx, state, now)

	state.LastRefresh = now.Format(time.RFC3339)
	state.Error = ""
	restate.Set(ctx, "state", state)

	return buildResponse(state.CachedCredential, cfg, state.AccountID), nil
}

// RefreshCredentials force-refreshes credentials, ignoring the cache.
func (a *AuthService) RefreshCredentials(ctx restate.ObjectContext, _ string) (CredentialResponse, error) {
	alias := restate.Key(ctx)

	cfg, err := a.resolveConfig(ctx, alias)
	if err != nil {
		return CredentialResponse{}, err
	}

	state, err := restate.Get[*AuthState](ctx, "state")
	if err != nil {
		return CredentialResponse{}, err
	}
	if state == nil {
		state = &AuthState{Config: cfg}
	}

	now, err := journaledNow(ctx)
	if err != nil {
		return CredentialResponse{}, err
	}

	// Clear refresh flag — we're doing the refresh now
	state.RefreshScheduled = false

	// Always resolve fresh (ignore cache), while preserving the immutable
	// account binding established by the first successful resolution.
	boundAccountID := state.AccountID
	state.CachedCredential = nil
	if err := a.resolveCredentials(ctx, state, cfg, alias, now); err != nil {
		state.Error = err.Error()
		restate.Set(ctx, "state", state)
		return CredentialResponse{}, err
	}
	if err := enforceAccountBinding(state, boundAccountID, alias); err != nil {
		state.Error = err.Error()
		restate.Set(ctx, "state", state)
		return CredentialResponse{}, err
	}
	a.scheduleCachedRefresh(ctx, state, now)

	state.LastRefresh = now.Format(time.RFC3339)
	state.Error = ""
	restate.Set(ctx, "state", state)

	return buildResponse(state.CachedCredential, cfg, state.AccountID), nil
}

// GetStatus returns credential health without triggering a refresh (shared handler).
func (a *AuthService) GetStatus(ctx restate.ObjectSharedContext) (CredentialStatus, error) {
	alias := restate.Key(ctx)

	state, err := restate.Get[*AuthState](ctx, "state")
	if err != nil {
		return CredentialStatus{}, err
	}
	if state == nil {
		// Mirror resolveConfig's bootstrap fallback so bootstrap-configured
		// accounts report as known before their first credential resolution.
		// GetStatus is a shared handler and cannot persist state, so only
		// the config fields are reported; Valid stays false until the first
		// GetCredentials call caches a credential.
		if a.bootstrap != nil {
			if cfg, ok := a.bootstrap.Accounts[alias]; ok {
				return CredentialStatus{
					AccountAlias:     alias,
					CredentialSource: cfg.CredentialSource,
					Region:           cfg.Region,
					Valid:            false,
				}, nil
			}
		}
		return CredentialStatus{
			AccountAlias: alias,
			Valid:        false,
		}, nil
	}

	status := CredentialStatus{
		AccountAlias:     alias,
		AccountID:        state.AccountID,
		CredentialSource: state.Config.CredentialSource,
		Region:           state.Config.Region,
		Valid:            isCacheValid(state.CachedCredential),
		LastRefresh:      state.LastRefresh,
		Error:            state.Error,
	}
	if state.CachedCredential != nil {
		status.ExpiresAt = state.CachedCredential.ExpiresAt
	}
	return status, nil
}

// Configure updates the account configuration at runtime.
func (a *AuthService) Configure(ctx restate.ObjectContext, req ConfigureRequest) error {
	alias := restate.Key(ctx)

	if err := req.Config.Validate(alias); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid config for %q: %w", alias, err), 400)
	}

	state, err := restate.Get[*AuthState](ctx, "state")
	if err != nil {
		return err
	}
	if state == nil {
		state = &AuthState{}
	}

	state.Config = req.Config
	state.CachedCredential = nil // clear cache on config change
	state.RefreshScheduled = false
	state.Error = ""
	restate.Set(ctx, "state", state)
	return nil
}

// resolveConfig checks Restate state first, then bootstrap env fallback.
func (a *AuthService) resolveConfig(ctx restate.ObjectContext, alias string) (AccountConfig, error) {
	state, err := restate.Get[*AuthState](ctx, "state")
	if err != nil {
		return AccountConfig{}, err
	}
	if state != nil && state.Config.Region != "" {
		return state.Config, nil
	}

	if a.bootstrap != nil {
		if cfg, ok := a.bootstrap.Accounts[alias]; ok {
			restate.Set(ctx, "state", &AuthState{Config: cfg})
			return cfg, nil
		}
	}

	return AccountConfig{}, restate.TerminalError(
		fmt.Errorf("account %q is not configured — call Configure to register it", alias), 404,
	)
}

// resolveCredentials resolves fresh credentials based on the credential source.
// Dispatches to source-specific resolvers:
//   - "static": uses inline access key ID + secret from config
//   - "role": calls STS AssumeRole and caches temporary credentials
//   - "" or "default": uses the AWS default credential chain (env, IMDS, etc.)
func (a *AuthService) resolveCredentials(ctx restate.ObjectContext, state *AuthState, cfg AccountConfig, alias string, now time.Time) error {
	switch cfg.CredentialSource {
	case "static":
		return a.resolveStatic(ctx, state, cfg, alias)
	case "role":
		return a.resolveRole(ctx, state, cfg, alias, now)
	case "", "default":
		return a.resolveDefault(ctx, state, cfg, alias)
	default:
		return restate.TerminalError(errUnsupportedSource(alias, cfg.CredentialSource), 400)
	}
}

// resolveStatic validates and stores static (long-lived) AWS credentials.
// Static credentials never expire, so no refresh timer is scheduled.
func (a *AuthService) resolveStatic(ctx restate.ObjectContext, state *AuthState, cfg AccountConfig, alias string) error {
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return restate.TerminalError(errMissingStaticCredentials(alias), 401)
	}
	baseCfg, err := resolveBaseConfig(cfg)
	if err != nil {
		authErr := errConfigLoad(alias, err)
		if authErr.IsRetryable() {
			return authErr
		}
		return restate.TerminalError(authErr, restate.Code(authErr.HTTPCode()))
	}
	accountID, err := a.resolveAccountID(ctx, baseCfg, alias)
	if err != nil {
		return err
	}
	state.CachedCredential = &CachedCredential{
		AccessKeyID:     cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey,
	}
	state.AccountID = accountID
	return nil
}

// resolveRole calls STS AssumeRole to obtain temporary credentials for a
// cross-account or role-based configuration. On success, caches the credentials
// and schedules a proactive refresh 10 minutes before expiry.
func (a *AuthService) resolveRole(ctx restate.ObjectContext, state *AuthState, cfg AccountConfig, alias string, now time.Time) error {
	if cfg.RoleARN == "" {
		return restate.TerminalError(errMissingRoleARN(alias), 401)
	}
	roleARN, err := awsarn.Parse(cfg.RoleARN)
	if err != nil || !validAWSAccountID(roleARN.AccountID) {
		return restate.TerminalError(
			fmt.Errorf("account %q has role ARN without a valid AWS account ID: %q", alias, cfg.RoleARN), 400,
		)
	}

	baseCfg, err := resolveBaseConfig(cfg)
	if err != nil {
		authErr := errConfigLoad(alias, err)
		if authErr.IsRetryable() {
			return authErr
		}
		return restate.TerminalError(authErr, restate.Code(authErr.HTTPCode()))
	}

	stsAPI := a.stsFactory(baseCfg)
	duration := cfg.SessionDuration
	if duration == 0 {
		duration = time.Hour
	}

	// Classification must happen inside the Run callback: a bare error from
	// the callback is retried by Restate and never reaches this handler, and
	// errors that cross the journal lose their Go types.
	creds, err := restate.Run(ctx, func(rc restate.RunContext) (*Credentials, error) {
		creds, err := stsAPI.AssumeRole(rc, cfg.RoleARN, AssumeRoleOpts{
			ExternalID:      cfg.ExternalID,
			SessionDuration: duration,
		})
		if err != nil {
			return nil, classifySTSError(errAssumeRole(alias, err), err)
		}
		return creds, nil
	})
	if err != nil {
		return err
	}

	state.CachedCredential = &CachedCredential{
		AccessKeyID:     creds.AccessKeyID,
		SecretAccessKey: creds.SecretAccessKey,
		SessionToken:    creds.SessionToken,
		ExpiresAt:       creds.ExpiresAt.UTC().Format(time.RFC3339),
	}
	state.AccountID = roleARN.AccountID

	return nil
}

func (a *AuthService) resolveDefault(ctx restate.ObjectContext, state *AuthState, cfg AccountConfig, alias string) error {
	baseCfg, err := a.baseConfig(cfg)
	if err != nil {
		authErr := errConfigLoad(alias, err)
		if authErr.IsRetryable() {
			return authErr
		}
		return restate.TerminalError(authErr, restate.Code(authErr.HTTPCode()))
	}

	type defaultSnapshot struct {
		AccessKeyID     string `json:"accessKeyId"`
		SecretAccessKey string `json:"secretAccessKey"`
		SessionToken    string `json:"sessionToken,omitempty"`
		ExpiresAt       string `json:"expiresAt,omitempty"`
		AccountID       string `json:"accountId"`
	}
	snapshot, err := restate.Run(ctx, func(rc restate.RunContext) (defaultSnapshot, error) {
		resolved, retrieveErr := baseCfg.Credentials.Retrieve(rc)
		if retrieveErr != nil {
			return defaultSnapshot{}, classifySTSError(errCredentialRetrieval(alias, retrieveErr), retrieveErr)
		}
		frozenCfg := baseCfg
		frozenCfg.Credentials = credentials.NewStaticCredentialsProvider(
			resolved.AccessKeyID, resolved.SecretAccessKey, resolved.SessionToken,
		)
		identity, identityErr := a.stsFactory(frozenCfg).GetCallerIdentity(rc)
		if identityErr != nil {
			return defaultSnapshot{}, classifySTSError(errCredentialRetrieval(alias, identityErr), identityErr)
		}
		if identity == nil || !validAWSAccountID(identity.Account) {
			return defaultSnapshot{}, restate.TerminalError(
				fmt.Errorf("account %q: STS returned an invalid account ID", alias), 500,
			)
		}
		expiresAt := ""
		if resolved.CanExpire && !resolved.Expires.IsZero() {
			expiresAt = resolved.Expires.UTC().Format(time.RFC3339)
		}
		return defaultSnapshot{
			AccessKeyID:     resolved.AccessKeyID,
			SecretAccessKey: resolved.SecretAccessKey,
			SessionToken:    resolved.SessionToken,
			ExpiresAt:       expiresAt,
			AccountID:       identity.Account,
		}, nil
	})
	if err != nil {
		return err
	}

	// Snapshot the default chain too. The snapshot used for STS is the exact
	// snapshot returned to drivers, preventing a later SDK provider refresh
	// from silently targeting a different account.
	state.CachedCredential = &CachedCredential{
		AccessKeyID:     snapshot.AccessKeyID,
		SecretAccessKey: snapshot.SecretAccessKey,
		SessionToken:    snapshot.SessionToken,
		ExpiresAt:       snapshot.ExpiresAt,
		Source:          SourceDefaultChain,
	}
	state.AccountID = snapshot.AccountID
	return nil
}

// resolveAccountID validates credentials and returns the stable AWS account
// ID. The provider call is inside restate.Run so retries and replay preserve
// the durable-execution boundary.
func (a *AuthService) resolveAccountID(ctx restate.ObjectContext, cfg aws.Config, alias string) (string, error) {
	stsAPI := a.stsFactory(cfg)
	identity, err := restate.Run(ctx, func(rc restate.RunContext) (*CallerIdentity, error) {
		identity, err := stsAPI.GetCallerIdentity(rc)
		if err != nil {
			return nil, classifySTSError(errCredentialRetrieval(alias, err), err)
		}
		return identity, nil
	})
	if err != nil {
		return "", err
	}
	if identity == nil || !validAWSAccountID(identity.Account) {
		return "", restate.TerminalError(
			fmt.Errorf("account %q: STS returned an invalid account ID", alias), 500,
		)
	}
	return identity.Account, nil
}

func validAWSAccountID(accountID string) bool {
	accountID = strings.TrimSpace(accountID)
	if len(accountID) != 12 {
		return false
	}
	for _, ch := range accountID {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func enforceAccountBinding(state *AuthState, boundAccountID, alias string) error {
	if state == nil || boundAccountID == "" || state.AccountID == boundAccountID {
		return nil
	}
	resolvedAccountID := state.AccountID
	state.AccountID = boundAccountID
	state.CachedCredential = nil
	state.RefreshScheduled = false
	return restate.TerminalError(fmt.Errorf(
		"account alias %q is already bound to AWS account %s and cannot be retargeted to %s; configure a new alias",
		alias, boundAccountID, resolvedAccountID,
	), 409)
}

// scheduleCachedRefresh runs only after immutable account binding succeeds, so
// rejected credential retargeting cannot leave a self-perpetuating refresh
// timer behind.
func (a *AuthService) scheduleCachedRefresh(ctx restate.ObjectContext, state *AuthState, now time.Time) {
	if state == nil || state.CachedCredential == nil || state.CachedCredential.ExpiresAt == "" {
		return
	}
	expiresAt, err := time.Parse(time.RFC3339, state.CachedCredential.ExpiresAt)
	if err != nil {
		return
	}
	a.scheduleRefresh(ctx, state, expiresAt, now)
}

// classifySTSError wraps terminal STS failures in restate.TerminalError so
// Restate does not retry them. Access denied and validation-class failures
// are terminal; everything else (throttling, network) is returned as the
// wrapped AuthError for retry. cause is the raw AWS error (types intact).
func classifySTSError(authErr *AuthError, cause error) error {
	if isAccessDenied(cause) {
		return restate.TerminalError(authErr, 403)
	}
	if isValidationFailure(cause) {
		return restate.TerminalError(authErr, 400)
	}
	return authErr
}

// journaledNow returns the current time through the Restate journal so the
// value is stable across replays.
func journaledNow(ctx restate.ObjectContext) (time.Time, error) {
	return restate.Run(ctx, func(restate.RunContext) (time.Time, error) {
		return time.Now().UTC(), nil
	})
}

// scheduleRefresh schedules a proactive credential refresh before expiry.
// Uses a Restate delayed message (durable timer) so the refresh survives
// process restarts. The delay is set to 10 minutes before expiry, with a
// minimum of 1 minute to avoid scheduling in the past.
// The RefreshScheduled flag prevents duplicate timers if scheduleRefresh
// is called multiple times for the same credential.
func (a *AuthService) scheduleRefresh(ctx restate.ObjectContext, state *AuthState, expiresAt, now time.Time) {
	if state.RefreshScheduled {
		return
	}

	delay := expiresAt.Sub(now) - 10*time.Minute
	delay = max(delay, time.Minute)

	restate.ObjectSend(ctx, ServiceName, restate.Key(ctx), "RefreshCredentials").
		Send(restate.Key(ctx), restate.WithDelay(delay))
	state.RefreshScheduled = true
}

// isCacheValid checks whether cached credentials are still usable as of the
// real wall clock. Only safe in handlers whose journaled command sequence
// does not depend on the result (e.g. the read-only GetStatus); durable
// handlers must use isCacheValidAt with a journaled timestamp.
func isCacheValid(cached *CachedCredential) bool {
	return isCacheValidAt(cached, time.Now().UTC())
}

// isCacheValidAt checks whether cached credentials are still usable at the
// given instant. Credentials without an expiry (static/default) are always
// valid. Temporary credentials (from AssumeRole) are valid if they have at
// least 5 minutes of remaining lifetime, providing a safety margin for
// in-flight requests.
func isCacheValidAt(cached *CachedCredential, now time.Time) bool {
	if cached == nil {
		return false
	}
	if cached.ExpiresAt == "" {
		return true
	}
	expiry, err := time.Parse(time.RFC3339, cached.ExpiresAt)
	if err != nil {
		return false
	}
	return expiry.Sub(now) >= 5*time.Minute
}

// buildResponse maps cached credentials and account config into a
// CredentialResponse suitable for JSON serialization over Restate RPC.
func buildResponse(cached *CachedCredential, cfg AccountConfig, accountID string) CredentialResponse {
	resp := CredentialResponse{
		AccountID:   accountID,
		Region:      cfg.Region,
		EndpointURL: cfg.EndpointURL,
	}
	if cached != nil {
		resp.AccessKeyID = cached.AccessKeyID
		resp.SecretAccessKey = cached.SecretAccessKey
		resp.SessionToken = cached.SessionToken
		resp.ExpiresAt = cached.ExpiresAt
		resp.Source = cached.Source
	}
	return resp
}

// resolveBaseConfig creates an aws.Config from account settings. For static
// credentials, it injects a static credentials provider. For other sources,
// it uses the default credential chain. If EndpointURL is set (Moto),
// it configures the BaseEndpoint accordingly.
func resolveBaseConfig(account AccountConfig) (aws.Config, error) {
	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(account.Region),
	}
	if account.CredentialSource == "static" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				account.AccessKeyID, account.SecretAccessKey, "",
			),
		))
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("load base AWS config: %w", err)
	}
	if account.EndpointURL != "" {
		cfg.BaseEndpoint = aws.String(account.EndpointURL)
	}
	return cfg, nil
}
