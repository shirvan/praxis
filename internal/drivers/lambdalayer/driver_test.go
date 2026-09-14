package lambdalayer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServiceName(t *testing.T) {
	assert.Equal(t, ServiceName, NewGenericLambdaLayerDriver(nil).ServiceName())
}

func TestOutputsFromObserved(t *testing.T) {
	obs := ObservedState{LayerArn: "arn:aws:lambda:us-east-1:123:layer:deps", LayerVersionArn: "arn:aws:lambda:us-east-1:123:layer:deps:3", LayerName: "deps", Version: 3, CodeSize: 123, CodeSha256: "abc"}
	out := outputsFromObserved(obs)
	assert.Equal(t, obs.LayerVersionArn, out.LayerVersionArn)
	assert.Equal(t, int64(3), out.Version)
	assert.Equal(t, "abc", out.CodeSha256)
}

func TestValidateProvisionSpec(t *testing.T) {
	spec := applyDefaults(LambdaLayerSpec{Region: "us-east-1", LayerName: "deps", Code: CodeSpec{ZipFile: "Zm9v"}})
	require.NoError(t, validateProvisionSpec(spec))
}

func TestPublicationMarkerIsHiddenFromObservedDescription(t *testing.T) {
	marker := newPublicationMarker("us-east-1~deps", "invocation-1")
	description, err := descriptionWithPublicationMarker("runtime dependencies", marker)
	require.NoError(t, err)
	userDescription, found, marked := splitPublicationMarker(description)
	assert.True(t, marked)
	assert.Equal(t, "runtime dependencies", userDescription)
	assert.Equal(t, marker, found)

	_, _, marked = splitPublicationMarker("user text\n[praxis:owner=not-a-hash;publication=also-not-a-hash]")
	assert.False(t, marked)
}

func TestValidateProvisionSpecReservesDescriptionSpaceForPublicationMarker(t *testing.T) {
	assert.Equal(t, 99, maxUserLayerDescriptionLength())
	spec := LambdaLayerSpec{Region: "us-east-1", LayerName: "deps", Description: strings.Repeat("x", maxUserLayerDescriptionLength()+1), Code: CodeSpec{ZipFile: "Zm9v"}}
	err := validateProvisionSpec(spec)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for Praxis publication tracking")
}
