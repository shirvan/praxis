package workspace

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexDefinitionKeepsMutationsOffIngress(t *testing.T) {
	handlers := IndexDefinition().Handlers()
	for _, name := range []string{"Register", "Deregister"} {
		handler, ok := handlers[name]
		require.True(t, ok, name)
		require.NotNil(t, handler.GetOptions().IngressPrivate, name)
		assert.True(t, *handler.GetOptions().IngressPrivate, name)
	}
	handler, ok := handlers["List"]
	require.True(t, ok)
	if handler.GetOptions().IngressPrivate != nil {
		assert.False(t, *handler.GetOptions().IngressPrivate)
	}
}
