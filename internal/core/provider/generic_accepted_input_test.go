package provider

import (
	"encoding/json"
	"reflect"
	"testing"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/mocks"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/pkg/types"
)

type acceptedInputTestSpec struct {
	Code     map[string]any `json:"code"`
	Password string         `json:"password,omitempty"`
}

type acceptedInputTestOutput struct{}

func acceptedInputTestDescriptor() GenericDescriptor[acceptedInputTestSpec, acceptedInputTestOutput, struct{}] {
	return GenericDescriptor[acceptedInputTestSpec, acceptedInputTestOutput, struct{}]{
		Kind: "AcceptedInputTest",
		DecodeSpec: func(raw json.RawMessage, _ string) (acceptedInputTestSpec, error) {
			var spec acceptedInputTestSpec
			err := json.Unmarshal(raw, &spec)
			return spec, err
		},
		PlanIdentity:                 func(acceptedInputTestSpec, acceptedInputTestOutput) (string, bool) { return "id", true },
		DiffFields:                   func(acceptedInputTestSpec, struct{}, acceptedInputTestOutput) []types.FieldDiff { return nil },
		AcceptedInputFields:          []string{"spec.code", "spec.password"},
		OmitEmptyAcceptedInputFields: []string{"spec.password"},
		SensitiveFields:              []string{"spec.password"},
	}
}

func TestGenericPlan_UsesAcceptedInputsForChangeOnlyFields(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	mockCtx.On("Value", mock.Anything).Return(nil)
	configureAcceptedPlanRuns(mockCtx)
	mockCtx.EXPECT().MockObjectClient("AcceptedInputTest", "key", "GetOutputs").
		RequestAndReturn(restate.Void{}, acceptedInputTestOutput{}, nil)
	mockCtx.EXPECT().MockObjectClient("AcceptedInputTest", "key", "GetInputs").
		RequestAndReturn(restate.Void{}, acceptedInputTestSpec{
			Code: map[string]any{"s3": map[string]any{"key": "v1.zip"}}, Password: "old-secret",
		}, nil)
	adapter := NewGenericAdapterWithProbe(acceptedInputTestDescriptor(), func(restate.RunContext, PlanProbeInput[acceptedInputTestSpec, acceptedInputTestOutput]) (struct{}, bool, error) {
		return struct{}{}, true, nil
	})

	op, diffs, err := adapter.Plan(restate.WithMockContext(mockCtx), "key", "default", acceptedInputTestSpec{
		Code: map[string]any{"s3": map[string]any{"key": "v2.zip"}}, Password: "new-secret",
	})
	require.NoError(t, err)
	require.Equal(t, types.OpUpdate, op)
	require.Len(t, diffs, 2)
	encoded, err := json.Marshal(diffs)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "old-secret")
	require.NotContains(t, string(encoded), "new-secret")
}

func TestGenericPlan_UnchangedAcceptedInputsIsNoOp(t *testing.T) {
	mockCtx := mocks.NewMockContext(t)
	mockCtx.On("Value", mock.Anything).Return(nil)
	configureAcceptedPlanRuns(mockCtx)
	mockCtx.EXPECT().MockObjectClient("AcceptedInputTest", "key", "GetOutputs").
		RequestAndReturn(restate.Void{}, acceptedInputTestOutput{}, nil)
	mockCtx.EXPECT().MockObjectClient("AcceptedInputTest", "key", "GetInputs").
		RequestAndReturn(restate.Void{}, acceptedInputTestSpec{Code: map[string]any{"zipFile": "same"}, Password: "old-secret"}, nil)
	adapter := NewGenericAdapterWithProbe(acceptedInputTestDescriptor(), func(restate.RunContext, PlanProbeInput[acceptedInputTestSpec, acceptedInputTestOutput]) (struct{}, bool, error) {
		return struct{}{}, true, nil
	})

	op, diffs, err := adapter.Plan(restate.WithMockContext(mockCtx), "key", "default", acceptedInputTestSpec{Code: map[string]any{"zipFile": "same"}})
	require.NoError(t, err)
	require.Equal(t, types.OpNoOp, op)
	require.Empty(t, diffs)
}

func configureAcceptedPlanRuns(mockCtx *mocks.MockContext) {
	mockCtx.On("Run", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		fn := args.Get(0).(func(restate.RunContext) (any, error))
		value, err := fn(mockCtx)
		if err == nil && value != nil {
			reflect.ValueOf(args.Get(1)).Elem().Set(reflect.ValueOf(value))
		}
	}).Return(nil)
}

func TestAppendAcceptedInputDiffs_LambdaCodeChangeIsAnUpdate(t *testing.T) {
	desired := struct {
		Code map[string]any `json:"code"`
	}{Code: map[string]any{"s3": map[string]any{"bucket": "artifacts", "key": "v2.zip"}}}
	accepted := struct {
		Code map[string]any `json:"code"`
	}{Code: map[string]any{"s3": map[string]any{"bucket": "artifacts", "key": "v1.zip"}}}

	diffs, err := appendAcceptedInputDiffs(nil, desired, accepted, []string{"spec.code"}, nil, nil)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	require.Equal(t, "spec.code.s3.key", diffs[0].Path)
}

func TestAppendAcceptedInputDiffs_NestedIgnoredLeafDoesNotHideSibling(t *testing.T) {
	accepted := map[string]any{"code": map[string]any{"s3": map[string]any{"bucket": "artifacts", "key": "v1.zip"}}}

	diffs, err := appendAcceptedInputDiffs(nil,
		map[string]any{"code": map[string]any{"s3": map[string]any{"bucket": "artifacts", "key": "v2.zip"}}},
		accepted, []string{"spec.code"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []types.FieldDiff{{Path: "spec.code.s3.key", OldValue: "v1.zip", NewValue: "v2.zip"}}, diffs)
	require.Empty(t, types.FilterIgnoredFieldDiffs(diffs, []string{"code.s3.key"}))

	diffs, err = appendAcceptedInputDiffs(nil,
		map[string]any{"code": map[string]any{"s3": map[string]any{"bucket": "other-artifacts", "key": "v2.zip"}}},
		accepted, []string{"spec.code"}, nil, nil)
	require.NoError(t, err)
	filtered := types.FilterIgnoredFieldDiffs(diffs, []string{"code.s3.key"})
	require.Equal(t, []types.FieldDiff{{Path: "spec.code.s3.bucket", OldValue: "artifacts", NewValue: "other-artifacts"}}, filtered)
}

func TestAppendJSONValueDiffs_PreservesEmptyContainersAndListLeaves(t *testing.T) {
	var diffs []types.FieldDiff
	appendJSONValueDiffs(&diffs, "spec.code", nil, false, map[string]any{}, true)
	appendJSONValueDiffs(&diffs, "spec.layers", []any{"old"}, true, []any{"new", "added"}, true)

	require.Equal(t, []types.FieldDiff{
		{Path: "spec.code", OldValue: nil, NewValue: map[string]any{}},
		{Path: "spec.layers.0", OldValue: "old", NewValue: "new"},
		{Path: "spec.layers.1", OldValue: nil, NewValue: "added"},
	}, diffs)
}

func TestAppendAcceptedInputDiffsDoesNotDuplicateLiveParentDiff(t *testing.T) {
	live := []types.FieldDiff{{Path: "spec.code", OldValue: "provider-old", NewValue: "provider-new"}}
	diffs, err := appendAcceptedInputDiffs(live,
		map[string]any{"code": map[string]any{"s3": map[string]any{"key": "v2.zip"}}},
		map[string]any{"code": map[string]any{"s3": map[string]any{"key": "v1.zip"}}},
		[]string{"spec.code"}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, live, diffs)
}

func TestAppendAcceptedInputDiffs_PasswordChangeIsMasked(t *testing.T) {
	desired := map[string]any{"masterUserPassword": "new-secret"}
	accepted := map[string]any{"masterUserPassword": "old-secret"}

	diffs, err := appendAcceptedInputDiffs(nil, desired, accepted,
		[]string{"spec.masterUserPassword"},
		[]string{"spec.masterUserPassword"},
		[]string{"spec.masterUserPassword"})
	require.NoError(t, err)
	require.Len(t, diffs, 1)
	require.Equal(t, types.SensitiveFieldPlaceholder, diffs[0].OldValue)
	require.Equal(t, types.SensitiveFieldPlaceholder, diffs[0].NewValue)
	encoded, err := json.Marshal(diffs)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "old-secret")
	require.NotContains(t, string(encoded), "new-secret")
}

func TestAppendAcceptedInputDiffs_UnchangedInputIsNoOp(t *testing.T) {
	value := map[string]any{"code": map[string]any{"zipFile": "same"}}
	diffs, err := appendAcceptedInputDiffs(nil, value, value, []string{"spec.code"}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, diffs)
}

func TestAppendAcceptedInputDiffs_OmitsOnlyConfiguredEmptyInputs(t *testing.T) {
	desired := map[string]any{"masterUserPassword": ""}
	accepted := map[string]any{"masterUserPassword": "retained"}
	diffs, err := appendAcceptedInputDiffs(nil, desired, accepted,
		[]string{"spec.masterUserPassword"},
		[]string{"spec.masterUserPassword"}, nil)
	require.NoError(t, err)
	require.Empty(t, diffs)

	// omitempty fields disappear during JSON encoding when omitted entirely.
	diffs, err = appendAcceptedInputDiffs(nil, map[string]any{}, accepted,
		[]string{"spec.masterUserPassword"},
		[]string{"spec.masterUserPassword"}, nil)
	require.NoError(t, err)
	require.Empty(t, diffs)

	diffs, err = appendAcceptedInputDiffs(nil, desired, accepted,
		[]string{"spec.masterUserPassword"}, nil, nil)
	require.NoError(t, err)
	require.Len(t, diffs, 1)
}
