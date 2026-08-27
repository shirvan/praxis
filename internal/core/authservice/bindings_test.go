package authservice

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefinitionKeepsCredentialMaterialOffIngress(t *testing.T) {
	handlers := Definition(NewAuthService(nil)).Handlers()
	for _, name := range []string{"GetCredentials", "RefreshCredentials"} {
		handler, ok := handlers[name]
		require.True(t, ok, name)
		require.NotNil(t, handler.GetOptions().IngressPrivate, name)
		assert.True(t, *handler.GetOptions().IngressPrivate, name)
	}
	for _, name := range []string{"Configure", "GetStatus"} {
		handler, ok := handlers[name]
		require.True(t, ok, name)
		if handler.GetOptions().IngressPrivate != nil {
			assert.False(t, *handler.GetOptions().IngressPrivate, name)
		}
	}
}
