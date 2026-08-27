package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLoad_Defaults(t *testing.T) {
	for _, k := range []string{
		"PRAXIS_LISTEN_ADDR",
		"PRAXIS_RESTATE_ENDPOINT",
		"PRAXIS_RESTATE_IDENTITY_KEYS",
		"PRAXIS_SCHEMA_DIR",
		"PRAXIS_POLICY_DIR",
		"PRAXIS_PLAN_SIGNING_KEY",
		"PRAXIS_SAVED_PLAN_MAX_AGE",
	} {
		t.Setenv(k, "")
	}

	cfg := Load()

	assert.Equal(t, "0.0.0.0:9080", cfg.ListenAddr)
	assert.Equal(t, "http://localhost:8080", cfg.RestateEndpoint)
	assert.Empty(t, cfg.RestateIdentityKeys)
	assert.Equal(t, "./schemas", cfg.SchemaDir)
	assert.Empty(t, cfg.PolicyDir)
	assert.Empty(t, cfg.PlanSigningKey)
	assert.Equal(t, time.Hour, cfg.SavedPlanMaxAge)
}

func TestLoad_EnvOverrides(t *testing.T) {
	t.Setenv("PRAXIS_LISTEN_ADDR", "127.0.0.1:9999")
	t.Setenv("PRAXIS_RESTATE_ENDPOINT", "http://restate:8080")
	t.Setenv("PRAXIS_RESTATE_IDENTITY_KEYS", "publickeyv1_one, publickeyv1_two\npublickeyv1_three")
	t.Setenv("PRAXIS_SCHEMA_DIR", "/opt/schemas")
	t.Setenv("PRAXIS_POLICY_DIR", "/opt/policies")
	t.Setenv("PRAXIS_PLAN_SIGNING_KEY", "01234567890123456789012345678901")
	t.Setenv("PRAXIS_SAVED_PLAN_MAX_AGE", "30m")

	cfg := Load()

	assert.Equal(t, "127.0.0.1:9999", cfg.ListenAddr)
	assert.Equal(t, "http://restate:8080", cfg.RestateEndpoint)
	assert.Equal(t, []string{"publickeyv1_one", "publickeyv1_two", "publickeyv1_three"}, cfg.RestateIdentityKeys)
	assert.Equal(t, "/opt/schemas", cfg.SchemaDir)
	assert.Equal(t, "/opt/policies", cfg.PolicyDir)
	assert.Equal(t, "01234567890123456789012345678901", cfg.PlanSigningKey)
	assert.Equal(t, 30*time.Minute, cfg.SavedPlanMaxAge)
}

func TestLoad_PartialOverride(t *testing.T) {
	t.Setenv("PRAXIS_LISTEN_ADDR", "")
	// Isolate from ambient operator env (e.g. .env loaded by `just test`).
	t.Setenv("PRAXIS_RESTATE_ENDPOINT", "")

	cfg := Load()

	assert.Equal(t, "0.0.0.0:9080", cfg.ListenAddr, "empty string should fall back to default")
	assert.Equal(t, "http://localhost:8080", cfg.RestateEndpoint)
}
