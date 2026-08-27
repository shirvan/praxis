package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopeKey_RoundTripPreservesCompoundProviderKey(t *testing.T) {
	scoped, err := ScopeKey("123456789012", "us-east-1~vpc-123~web")
	require.NoError(t, err)
	assert.Equal(t, "123456789012~us-east-1~vpc-123~web", scoped)

	accountID, providerKey, err := SplitScopedKey(scoped)
	require.NoError(t, err)
	assert.Equal(t, "123456789012", accountID)
	assert.Equal(t, "us-east-1~vpc-123~web", providerKey)
}

func TestScopeKey_RejectsInvalidAccountAndEmptyKey(t *testing.T) {
	_, err := ScopeKey("prod", "bucket")
	require.Error(t, err)

	_, err = ScopeKey("123456789012", "")
	require.Error(t, err)

	_, _, err = SplitScopedKey("us-east-1~bucket")
	require.Error(t, err)
}
