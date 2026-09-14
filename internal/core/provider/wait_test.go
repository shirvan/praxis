package provider

import (
	"errors"
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/pkg/types"
)

func readyTestAdapter() *GenericAdapter[struct{}, map[string]any, struct{}] {
	return NewGenericAdapter(GenericDescriptor[struct{}, map[string]any, struct{}]{
		Kind:             "ReadyTest",
		NormalizeOutputs: func(outputs map[string]any) map[string]any { return outputs },
	}, nil)
}

func TestGenericAdapterWaitReady(t *testing.T) {
	t.Run("pending remains pending", func(t *testing.T) {
		mockCtx := mocks.NewMockContext(t)
		status := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetStatus").MockResponseFuture(restate.Void{})
		status.EXPECT().ResponseAndReturn(types.StatusResponse{Status: types.StatusPending}, nil)

		probe := readyTestAdapter().BeginReadiness(restate.WithMockContext(mockCtx), "key")
		result, complete, err := probe.Result()
		require.NoError(t, err)
		assert.True(t, complete)
		assert.False(t, result.Ready)
		assert.Contains(t, result.Message, string(types.StatusPending))
	})

	t.Run("ready returns current outputs", func(t *testing.T) {
		mockCtx := mocks.NewMockContext(t)
		status := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetStatus").MockResponseFuture(restate.Void{})
		status.EXPECT().ResponseAndReturn(types.StatusResponse{Status: types.StatusReady}, nil)
		outputs := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetOutputs").MockResponseFuture(restate.Void{})
		outputs.EXPECT().ResponseAndReturn(map[string]any{"id": "resource-1"}, nil)

		probe := readyTestAdapter().BeginReadiness(restate.WithMockContext(mockCtx), "key")
		_, complete, err := probe.Result()
		require.NoError(t, err)
		assert.False(t, complete)
		result, complete, err := probe.Result()
		require.NoError(t, err)
		assert.True(t, complete)
		assert.True(t, result.Ready)
		assert.Equal(t, map[string]any{"id": "resource-1"}, result.Outputs)
	})

	t.Run("error status fails apply", func(t *testing.T) {
		mockCtx := mocks.NewMockContext(t)
		status := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetStatus").MockResponseFuture(restate.Void{})
		status.EXPECT().ResponseAndReturn(types.StatusResponse{Status: types.StatusError, Error: "provider failed"}, nil)

		probe := readyTestAdapter().BeginReadiness(restate.WithMockContext(mockCtx), "key")
		_, _, err := probe.Result()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "provider failed")
	})

	t.Run("output read failure fails apply", func(t *testing.T) {
		mockCtx := mocks.NewMockContext(t)
		status := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetStatus").MockResponseFuture(restate.Void{})
		status.EXPECT().ResponseAndReturn(types.StatusResponse{Status: types.StatusReady}, nil)
		outputs := mockCtx.EXPECT().MockObjectClient("ReadyTest", "key", "GetOutputs").MockResponseFuture(restate.Void{})
		outputs.EXPECT().ResponseAndReturn(map[string]any(nil), errors.New("outputs unavailable"))

		probe := readyTestAdapter().BeginReadiness(restate.WithMockContext(mockCtx), "key")
		_, complete, err := probe.Result()
		require.NoError(t, err)
		assert.False(t, complete)
		_, _, err = probe.Result()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "outputs unavailable")
	})
}
