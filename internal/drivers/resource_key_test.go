package drivers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProviderResourceKey(t *testing.T) {
	assert.Equal(t, "us-east-1~web", ProviderResourceKey("123456789012~us-east-1~web"))
	assert.Equal(t, "Z123~example.com~A", ProviderResourceKey("123456789012~Z123~example.com~A"))
	assert.Equal(t, "us-east-1~web", ProviderResourceKey("us-east-1~web"))
	assert.Equal(t, "", ProviderResourceKey("  "))
}
