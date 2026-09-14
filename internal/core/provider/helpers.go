package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/pkg/types"
)

// provisionHandle is the generic implementation of ProvisionInvocation.
// Type parameter O is the concrete driver output type (e.g. s3types.BucketOutput).
// It wraps a Restate ResponseFuture and a normalize function that converts the
// typed driver output into the generic map[string]any stored in deployment state.
type provisionHandle[O any] struct {
	id        string
	raw       restate.ResponseFuture[O]
	normalize func(any) (map[string]any, error)
}

func (h *provisionHandle[O]) ID() string {
	return h.id
}

func (h *provisionHandle[O]) Future() restate.Future {
	return h.raw
}

func (h *provisionHandle[O]) Outputs() (map[string]any, error) {
	output, err := h.raw.Response()
	if err != nil {
		if retryable := decodeRetryableInvocationError(err); retryable != nil {
			return nil, retryable
		}
		return nil, err
	}
	return h.normalize(output)
}

// deleteHandle is the implementation of DeleteInvocation.
// It wraps a Restate ResponseFuture[restate.Void] because delete operations
// return no payload — only success or error.
type deleteHandle struct {
	id  string
	raw restate.ResponseFuture[restate.Void]
}

func (h *deleteHandle) ID() string {
	return h.id
}

func (h *deleteHandle) Future() restate.Future {
	return h.raw
}

func (h *deleteHandle) Done() error {
	_, err := h.raw.Response()
	return err
}

// decodeRetryableInvocationError reconstitutes a retryable error after a driver
// invocation crosses a Restate RPC boundary. types.RetryableError does not
// survive the boundary, so the fallback keys off the terminal error's status
// code: throttling, limit, and unavailable responses (425 TooEarly, 429
// throttled/limit, 503 unavailable) are retryable at the orchestrator level even
// though the driver invocation itself is done. Drivers signal these as
// restate.TerminalError(rawAWSErr, 429) with raw AWS messages that do NOT contain
// the word "retryable", so matching on the message would (and did) miss every
// real case — the code alone is authoritative.
func decodeRetryableInvocationError(err error) error {
	if err == nil {
		return nil
	}
	if retryable, ok := types.IsRetryable(err); ok {
		return retryable
	}
	switch restate.ErrorCode(err) {
	case 425, 429, 503:
		message := strings.TrimSpace(err.Error())
		if message == "" {
			message = "retryable resource operation failed"
		}
		return types.NewRetryableError(errors.New(message))
	default:
		return nil
	}
}

// castSpec safely casts a generic spec (any) to the concrete driver input type T.
// This is called by each adapter's DecodeSpec to convert the any produced by
// JSON unmarshalling into the specific Go struct the driver expects.
func castSpec[T any](spec any) (T, error) {
	return castOutput[T](spec)
}

// castOutput safely casts a generic value to type T, handling both value and
// pointer forms. This flexibility is needed because Restate's JSON codec may
// deserialize the same type as either T or *T depending on the call context.
func castOutput[T any](value any) (T, error) {
	var zero T
	if typed, ok := value.(T); ok {
		return typed, nil
	}
	ptr, ok := value.(*T)
	if ok && ptr != nil {
		return *ptr, nil
	}
	return zero, fmt.Errorf("expected %T but got %T", zero, value)
}

// createFieldDiffsFromSpec generates a flat list of FieldDiff entries from a
// spec struct. This is used for "create" operations where there is no existing
// state to diff against — every field is reported as a new value. The spec is
// round-tripped through JSON to get a generic map, then recursively flattened.
func createFieldDiffsFromSpec(spec any) ([]types.FieldDiff, error) {
	if spec == nil {
		return nil, nil
	}

	encoded, err := json.Marshal(spec)
	if err != nil {
		return nil, fmt.Errorf("marshal spec for create diff: %w", err)
	}

	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		return nil, fmt.Errorf("decode spec for create diff: %w", err)
	}

	var diffs []types.FieldDiff
	flattenFieldDiffs("spec", decoded, &diffs)
	return diffs, nil
}

// flattenFieldDiffs recursively walks a generic JSON value (maps, slices,
// scalars) and appends a FieldDiff for each leaf node. Map keys are sorted
// for deterministic output. The resulting paths use dot notation to mirror
// the resource spec structure (e.g. "spec.tags.Environment").
func flattenFieldDiffs(path string, value any, diffs *[]types.FieldDiff) {
	switch typed := value.(type) {
	case map[string]any:
		if len(typed) == 0 {
			*diffs = append(*diffs, types.FieldDiff{Path: path, NewValue: map[string]any{}})
			return
		}
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			flattenFieldDiffs(path+"."+key, typed[key], diffs)
		}
	case []any:
		if len(typed) == 0 {
			*diffs = append(*diffs, types.FieldDiff{Path: path, NewValue: []any{}})
			return
		}
		for index, item := range typed {
			flattenFieldDiffs(path+"."+strconv.Itoa(index), item, diffs)
		}
	default:
		*diffs = append(*diffs, types.FieldDiff{Path: path, NewValue: typed})
	}
}

// appendJSONValueDiffs compares two JSON values and appends one diff for each
// changed leaf. It keeps an empty object or list as a leaf when it is added or
// removed, because flattening it would otherwise erase that meaningful change.
// Absent non-empty objects and lists are expanded, so a lifecycle ignore path
// can select an individual nested value instead of the entire accepted input.
func appendJSONValueDiffs(diffs *[]types.FieldDiff, path string, oldValue any, oldOK bool, newValue any, newOK bool) {
	if oldOK == newOK && reflect.DeepEqual(oldValue, newValue) {
		return
	}

	if !oldOK {
		if value, ok := newValue.(map[string]any); ok && len(value) > 0 {
			appendJSONValueDiffs(diffs, path, map[string]any{}, true, value, true)
			return
		}
		if value, ok := newValue.([]any); ok && len(value) > 0 {
			appendJSONValueDiffs(diffs, path, []any{}, true, value, true)
			return
		}
		*diffs = append(*diffs, types.FieldDiff{Path: path, OldValue: nil, NewValue: newValue})
		return
	}
	if !newOK {
		if value, ok := oldValue.(map[string]any); ok && len(value) > 0 {
			appendJSONValueDiffs(diffs, path, value, true, map[string]any{}, true)
			return
		}
		if value, ok := oldValue.([]any); ok && len(value) > 0 {
			appendJSONValueDiffs(diffs, path, value, true, []any{}, true)
			return
		}
		*diffs = append(*diffs, types.FieldDiff{Path: path, OldValue: oldValue, NewValue: nil})
		return
	}

	oldMap, oldIsMap := oldValue.(map[string]any)
	newMap, newIsMap := newValue.(map[string]any)
	if oldIsMap && newIsMap {
		keys := make(map[string]struct{}, len(oldMap)+len(newMap))
		for key := range oldMap {
			keys[key] = struct{}{}
		}
		for key := range newMap {
			keys[key] = struct{}{}
		}
		ordered := make([]string, 0, len(keys))
		for key := range keys {
			ordered = append(ordered, key)
		}
		sort.Strings(ordered)
		for _, key := range ordered {
			oldChild, oldChildOK := oldMap[key]
			newChild, newChildOK := newMap[key]
			appendJSONValueDiffs(diffs, path+"."+key, oldChild, oldChildOK, newChild, newChildOK)
		}
		return
	}

	oldList, oldIsList := oldValue.([]any)
	newList, newIsList := newValue.([]any)
	if oldIsList && newIsList {
		length := len(oldList)
		if len(newList) > length {
			length = len(newList)
		}
		for index := 0; index < length; index++ {
			var oldItem, newItem any
			oldItemOK := index < len(oldList)
			newItemOK := index < len(newList)
			if oldItemOK {
				oldItem = oldList[index]
			}
			if newItemOK {
				newItem = newList[index]
			}
			appendJSONValueDiffs(diffs, path+"."+strconv.Itoa(index), oldItem, oldItemOK, newItem, newItemOK)
		}
		return
	}

	*diffs = append(*diffs, types.FieldDiff{Path: path, OldValue: oldValue, NewValue: newValue})
}
