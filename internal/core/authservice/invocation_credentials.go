package authservice

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	restate "github.com/restatedev/sdk-go"
)

// invocationCredentialsKey is private because snapshots belong to one
// invocation only. They must never become a process-wide credential cache.
type invocationCredentialsKey struct{}

type invocationCredentialScope struct {
	mu        sync.RWMutex
	snapshots map[string]credentialSnapshot
}

type credentialSnapshot struct {
	config      aws.Config
	credentials aws.Credentials
	client      AuthClient
}

// WithCredentialScope installs an empty credential scope before provider
// clients are constructed. AuthClient.GetCredentials fills it lazily for the
// aliases actually used by the invocation, so generic driver handlers need no
// account-specific wiring.
func WithCredentialScope[T restate.Context](ctx T) T {
	if _, ok := credentialScope(ctx); ok {
		return ctx
	}
	return restate.WithValue(ctx, invocationCredentialsKey{}, &invocationCredentialScope{
		snapshots: make(map[string]credentialSnapshot),
	})
}

func normalizedAlias(alias string) string {
	if alias = strings.TrimSpace(alias); alias != "" {
		return alias
	}
	return "default"
}

func credentialScope(ctx context.Context) (*invocationCredentialScope, bool) {
	scope, ok := ctx.Value(invocationCredentialsKey{}).(*invocationCredentialScope)
	return scope, ok && scope != nil
}

// register snapshots credentials in a Run. This is a durable copy for normal
// AuthService responses (which always use a static provider), while retaining
// replay safety for LocalAuthClient fixtures that use another provider type.
func (s *invocationCredentialScope) register(ctx restate.Context, alias string, client AuthClient, cfg aws.Config) error {
	credentials, err := restate.Run(ctx, func(runCtx restate.RunContext) (aws.Credentials, error) {
		return cfg.Credentials.Retrieve(runCtx)
	})
	if err != nil {
		return fmt.Errorf("freeze invocation credentials for %q: %w", alias, err)
	}
	cfg.Credentials = invocationCredentialsProvider{scope: s, alias: alias}
	s.mu.Lock()
	s.snapshots[alias] = credentialSnapshot{config: cfg, credentials: credentials, client: client}
	s.mu.Unlock()
	return nil
}

func (s *invocationCredentialScope) config(alias string) (aws.Config, bool) {
	s.mu.RLock()
	snapshot, ok := s.snapshots[alias]
	s.mu.RUnlock()
	return snapshot.config, ok
}

func (s *invocationCredentialScope) hasSnapshots() bool {
	s.mu.RLock()
	n := len(s.snapshots)
	s.mu.RUnlock()
	return n > 0
}

// refreshAll updates every alias used by this invocation. A terminal Run error
// is serialized by Restate, so its Go data cannot reliably identify one alias
// after replay. Sorting makes multi-alias refresh deterministic.
func (s *invocationCredentialScope) refreshAll(ctx restate.Context) error {
	s.mu.RLock()
	aliases := make([]string, 0, len(s.snapshots))
	clients := make(map[string]AuthClient, len(s.snapshots))
	for alias := range s.snapshots {
		aliases = append(aliases, alias)
		clients[alias] = s.snapshots[alias].client
	}
	s.mu.RUnlock()
	sort.Strings(aliases)
	for _, alias := range aliases {
		client := clients[alias]
		if client == nil {
			return fmt.Errorf("credentials for account %q have no refresh client", alias)
		}
		cfg, err := client.RefreshCredentials(ctx, alias)
		if err != nil {
			return fmt.Errorf("refresh credentials for %q: %w", alias, err)
		}
		if err := s.register(ctx, alias, client, cfg); err != nil {
			return err
		}
	}
	return nil
}

// invocationCredentialsProvider can run on an SDK CredentialsCache goroutine.
// It performs only a mutex-protected map read and never calls Restate.
type invocationCredentialsProvider struct {
	scope *invocationCredentialScope
	alias string
}

func (p invocationCredentialsProvider) Retrieve(context.Context) (aws.Credentials, error) {
	if p.scope == nil {
		return aws.Credentials{}, fmt.Errorf("invocation credential scope is unavailable")
	}
	p.scope.mu.RLock()
	snapshot, ok := p.scope.snapshots[p.alias]
	p.scope.mu.RUnlock()
	if !ok {
		return aws.Credentials{}, fmt.Errorf("credentials for account %q were not initialized", p.alias)
	}
	return snapshot.credentials, nil
}

// scopedConfig reports only a previously registered alias. Auth clients use a
// miss to resolve through AuthService and register the resulting frozen
// snapshot; they never ask the SDK to resolve the process default chain.
func scopedConfig(ctx restate.Context, accountAlias string) (aws.Config, bool) {
	scope, ok := credentialScope(ctx)
	if !ok {
		return aws.Config{}, false
	}
	return scope.config(normalizedAlias(accountAlias))
}

func registerScopedConfig(ctx restate.Context, accountAlias string, client AuthClient, cfg aws.Config) error {
	scope, ok := credentialScope(ctx)
	if !ok {
		return nil
	}
	return scope.register(ctx, normalizedAlias(accountAlias), client, cfg)
}

const credentialExpiredRunCode restate.Code = 598

// RunWithCredentialRefresh journals one provider operation. Expiry produces a
// private terminal Run result, followed by a durable AuthService refresh and a
// new Run for only the failed step. Two refreshes cover replayed repeated
// expiry while bounding permanent credential failures.
func RunWithCredentialRefresh[T any](
	ctx restate.Context,
	operation func(restate.RunContext) (T, error),
	classify func(error) error,
	isExpired func(error) bool,
) (T, error) {
	var zero T
	if classify == nil || isExpired == nil {
		return zero, restate.TerminalError(fmt.Errorf("RunWithCredentialRefresh requires classification and expiry detection"), 500)
	}
	scope, scoped := credentialScope(ctx)
	run := func(allowRefresh bool) (T, error) {
		return restate.Run(ctx, func(runCtx restate.RunContext) (T, error) {
			result, err := operation(runCtx)
			if err != nil && allowRefresh && scoped && scope.hasSnapshots() && isExpired(err) {
				return zero, restate.TerminalError(fmt.Errorf("provider credentials expired: %w", err), credentialExpiredRunCode)
			}
			return result, classify(err)
		})
	}
	const maxRefreshAttempts = 2
	for attempt := 0; ; attempt++ {
		result, err := run(attempt < maxRefreshAttempts)
		if err == nil || !scoped || restate.ErrorCode(err) != credentialExpiredRunCode {
			return result, err
		}
		if refreshErr := scope.refreshAll(ctx); refreshErr != nil {
			return zero, fmt.Errorf("refresh expired invocation credentials: %w", refreshErr)
		}
	}
}
