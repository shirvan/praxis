package drivers

import (
	"errors"
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/stretchr/testify/assert"
)

func TestReplacementRequiredUsesDedicatedTerminalCode(t *testing.T) {
	err := ReplacementRequired(errors.New("immutable identity"))
	assert.True(t, IsReplacementRequired(err))
	assert.Equal(t, restate.Code(ReplacementRequiredCode), restate.ErrorCode(err))
	assert.False(t, IsReplacementRequired(restate.TerminalError(errors.New("ownership conflict"), 409)))
}
