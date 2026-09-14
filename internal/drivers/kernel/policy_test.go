package kernel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/pkg/types"
)

type policySpec struct {
	Encryption struct {
		Algorithm string `json:"algorithm"`
	} `json:"encryption"`
	Tags map[string]string `json:"tags,omitempty"`
}

type policyObserved struct {
	EncryptionAlgo string            `json:"encryptionAlgo"`
	Tags           map[string]string `json:"tags,omitempty"`
}

func policyDescriptor() Descriptor[policySpec, struct{}, policyObserved] {
	return Descriptor[policySpec, struct{}, policyObserved]{
		ServiceName: "PolicyTest",
		DesiredFromObserved: func(_ types.ImportRef, observed policyObserved) policySpec {
			var spec policySpec
			spec.Encryption.Algorithm = observed.EncryptionAlgo
			spec.Tags = observed.Tags
			return spec
		},
		HasDrift: func(desired policySpec, observed policyObserved) bool {
			return desired.Encryption.Algorithm != observed.EncryptionAlgo || !assert.ObjectsAreEqual(desired.Tags, observed.Tags)
		},
		FieldDiffs: func(desired policySpec, observed policyObserved) []types.FieldDiff {
			var diffs []types.FieldDiff
			if desired.Encryption.Algorithm != observed.EncryptionAlgo {
				diffs = append(diffs, types.FieldDiff{Path: "spec.encryption.algorithm"})
			}
			for key, desiredValue := range desired.Tags {
				if observed.Tags[key] != desiredValue {
					diffs = append(diffs, types.FieldDiff{Path: "tags." + key})
				}
			}
			return diffs
		},
	}
}

func TestCorrectionSpecUsesSemanticDriftAcrossDifferentStateShapes(t *testing.T) {
	desired := policySpec{Tags: map[string]string{"audit": "desired"}}
	desired.Encryption.Algorithm = "aws:kms"
	observed := policyObserved{EncryptionAlgo: "AES256", Tags: map[string]string{"audit": "external"}}

	_, drift, err := correctionSpec(policyDescriptor(), desired, observed, []string{"encryption.algorithm", "tags.audit"})
	require.NoError(t, err)
	assert.False(t, drift)

	_, drift, err = correctionSpec(policyDescriptor(), desired, observed, []string{"tags.audit"})
	require.NoError(t, err)
	assert.True(t, drift)
}

type overlaySpec struct {
	Nested struct {
		Ignored string `json:"ignored"`
		Keep    string `json:"keep"`
	} `json:"nested"`
	Tags     map[string]string `json:"tags"`
	Groups   []string          `json:"groups"`
	Optional *struct {
		Ignored string `json:"ignored"`
		Keep    string `json:"keep"`
	} `json:"optional,omitempty"`
}

type overlayObserved struct {
	Ignored string
	Tags    map[string]string
	Groups  []string
}

func TestDesiredWithIgnoredObservedPreservesNestedSiblingsListsAndAbsentValues(t *testing.T) {
	desired := overlaySpec{Tags: map[string]string{"managed": "desired", "keep": "desired"}, Groups: []string{"group-a", "group-b"}}
	desired.Nested.Ignored = "desired"
	desired.Nested.Keep = "managed"
	desired.Optional = &struct {
		Ignored string `json:"ignored"`
		Keep    string `json:"keep"`
	}{Ignored: "desired", Keep: "managed"}
	observed := overlayObserved{Ignored: "external", Tags: map[string]string{"managed": "external"}, Groups: []string{"group-external"}}
	descriptor := Descriptor[overlaySpec, struct{}, overlayObserved]{
		ServiceName: "OverlayTest",
		DesiredFromObserved: func(types.ImportRef, overlayObserved) overlaySpec {
			observedSpec := overlaySpec{Tags: observed.Tags, Groups: observed.Groups}
			observedSpec.Nested.Ignored = observed.Ignored
			// Optional is absent in the provider projection.
			return observedSpec
		},
		FieldDiffs: func(overlaySpec, overlayObserved) []types.FieldDiff {
			return []types.FieldDiff{
				{Path: "spec.nested.ignored"}, {Path: "tags.managed"}, {Path: "spec.groups"}, {Path: "spec.optional.ignored"},
			}
		},
	}

	merged, err := desiredWithIgnoredObserved(descriptor, desired, observed, []string{"nested.ignored", "tags.managed", "groups", "optional.ignored"})
	require.NoError(t, err)
	assert.Equal(t, "external", merged.Nested.Ignored)
	assert.Equal(t, "managed", merged.Nested.Keep, "an absent observed branch must not delete nonignored siblings")
	assert.Equal(t, map[string]string{"managed": "external", "keep": "desired"}, merged.Tags)
	assert.Equal(t, []string{"group-external"}, merged.Groups)
	require.NotNil(t, merged.Optional)
	assert.Empty(t, merged.Optional.Ignored, "an absent observed leaf is cleared")
	assert.Equal(t, "managed", merged.Optional.Keep, "an absent observed leaf must not delete nonignored siblings")
}

func TestDesiredWithIgnoredObservedRejectsUnprojectedObservedValues(t *testing.T) {
	desired := overlaySpec{Tags: map[string]string{"managed": "desired"}}
	descriptor := Descriptor[overlaySpec, struct{}, overlayObserved]{
		ServiceName: "IncompleteOverlayTest",
		DesiredFromObserved: func(types.ImportRef, overlayObserved) overlaySpec {
			return overlaySpec{}
		},
		FieldDiffs: func(overlaySpec, overlayObserved) []types.FieldDiff {
			return []types.FieldDiff{{Path: "tags.managed", OldValue: "external", NewValue: "desired"}}
		},
	}
	_, err := desiredWithIgnoredObserved(descriptor, desired, overlayObserved{}, []string{"tags.managed"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not project observed value")
}

func TestIgnoredDiffPathsAcceptsAncestorDiff(t *testing.T) {
	paths := ignoredDiffPaths([]types.FieldDiff{{Path: "spec.tags"}}, []string{"tags.team"})
	assert.Equal(t, []string{"tags.team"}, paths)
}
