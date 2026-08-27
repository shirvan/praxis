package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTemplateIndexDefinitionKeepsMutationsOffIngress(t *testing.T) {
	handlers := TemplateIndexDefinition().Handlers()
	for _, name := range []string{"Upsert", "Remove"} {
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
