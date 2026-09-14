package kernel

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/shirvan/praxis/pkg/types"
)

func validateLifecyclePolicy(policy types.LifecyclePolicy) error {
	return types.ValidateLifecyclePolicy(policy)
}

// correctionSpec applies lifecycle.ignoreChanges to a spec-shaped observed
// projection, then delegates the final decision to HasDrift. FieldDiffs remain
// display data and may include immutable or otherwise informational changes.
func correctionSpec[S, O, Obs any](descriptor Descriptor[S, O, Obs], desired S, observed Obs, ignoreChanges []string) (S, bool, error) {
	correctionDesired, err := desiredWithIgnoredObserved(descriptor, desired, observed, ignoreChanges)
	if err != nil {
		return desired, false, err
	}
	return correctionDesired, descriptor.HasDrift(correctionDesired, observed), nil
}

// desiredWithIgnoredObserved returns a one-shot correction spec. It starts
// from the stored desired contract and replaces only ignored paths that have a
// currently reported diff with their spec-shaped observed values. It never
// changes State.Desired.
func desiredWithIgnoredObserved[S, O, Obs any](descriptor Descriptor[S, O, Obs], desired S, observed Obs, ignoreChanges []string) (S, error) {
	if len(ignoreChanges) == 0 {
		return desired, nil
	}
	diffs := descriptor.FieldDiffs(desired, observed)
	paths := ignoredDiffPaths(diffs, ignoreChanges)
	if len(paths) == 0 {
		return desired, nil
	}

	observedDesired := descriptor.DesiredFromObserved(types.ImportRef{}, observed)
	desiredJSON, err := json.Marshal(desired)
	if err != nil {
		return desired, fmt.Errorf("encode desired state for ignored-path correction: %w", err)
	}
	observedJSON, err := json.Marshal(observedDesired)
	if err != nil {
		return desired, fmt.Errorf("encode observed state for ignored-path correction: %w", err)
	}
	var desiredValue any
	var observedValue any
	if err := json.Unmarshal(desiredJSON, &desiredValue); err != nil {
		return desired, fmt.Errorf("decode desired state for ignored-path correction: %w", err)
	}
	if err := json.Unmarshal(observedJSON, &observedValue); err != nil {
		return desired, fmt.Errorf("decode observed state for ignored-path correction: %w", err)
	}
	for _, path := range paths {
		segments := strings.Split(path, ".")
		if ignoredPathHasObservedValue(diffs, path) && !jsonPathExists(observedValue, segments) {
			return desired, fmt.Errorf("kernel descriptor %s does not project observed value for ignored path %q", descriptor.ServiceName, path)
		}
		if err := overlayJSONPath(&desiredValue, observedValue, segments); err != nil {
			return desired, fmt.Errorf("kernel descriptor %s cannot preserve ignored path %q from observed state: %w", descriptor.ServiceName, path, err)
		}
	}
	mergedJSON, err := json.Marshal(desiredValue)
	if err != nil {
		return desired, fmt.Errorf("encode ignored-path correction state: %w", err)
	}
	var merged S
	if err := json.Unmarshal(mergedJSON, &merged); err != nil {
		return desired, fmt.Errorf("decode ignored-path correction state: %w", err)
	}
	return merged, nil
}

// desiredWithIgnoredPrevious is used only by ProvisionChangeOperations. Those
// hooks may act on write-only fields, which have no FieldDiff or observed
// projection. Preserve every ignored path from the last accepted desired
// contract before applying the normal observed projection for visible paths.
func desiredWithIgnoredPrevious[S any](serviceName string, previous, desired S, ignoreChanges []string) (S, error) {
	if len(ignoreChanges) == 0 {
		return desired, nil
	}
	previousJSON, err := json.Marshal(previous)
	if err != nil {
		return desired, fmt.Errorf("encode previous desired state for ignored-path correction: %w", err)
	}
	desiredJSON, err := json.Marshal(desired)
	if err != nil {
		return desired, fmt.Errorf("encode desired state for ignored-path correction: %w", err)
	}
	var previousValue any
	var desiredValue any
	if err := json.Unmarshal(previousJSON, &previousValue); err != nil {
		return desired, fmt.Errorf("decode previous desired state for ignored-path correction: %w", err)
	}
	if err := json.Unmarshal(desiredJSON, &desiredValue); err != nil {
		return desired, fmt.Errorf("decode desired state for ignored-path correction: %w", err)
	}
	for _, path := range ignoreChanges {
		if err := overlayJSONPath(&desiredValue, previousValue, strings.Split(path, ".")); err != nil {
			return desired, fmt.Errorf("kernel descriptor %s cannot preserve ignored path %q from previous desired state: %w", serviceName, path, err)
		}
	}
	mergedJSON, err := json.Marshal(desiredValue)
	if err != nil {
		return desired, fmt.Errorf("encode previous ignored-path correction state: %w", err)
	}
	var merged S
	if err := json.Unmarshal(mergedJSON, &merged); err != nil {
		return desired, fmt.Errorf("decode previous ignored-path correction state: %w", err)
	}
	return merged, nil
}

func ignoredPathHasObservedValue(diffs []types.FieldDiff, ignoredPath string) bool {
	for _, diff := range diffs {
		if ignoredPathMatchesDiff(ignoredPath, diff.Path) && diff.OldValue != nil {
			return true
		}
	}
	return false
}

func jsonPathExists(value any, segments []string) bool {
	if len(segments) == 0 {
		return true
	}
	switch node := value.(type) {
	case map[string]any:
		child, ok := node[segments[0]]
		return ok && jsonPathExists(child, segments[1:])
	case []any:
		index, err := strconv.Atoi(segments[0])
		return err == nil && index >= 0 && index < len(node) && jsonPathExists(node[index], segments[1:])
	default:
		return false
	}
}

func ignoredDiffPaths(diffs []types.FieldDiff, ignoreChanges []string) []string {
	seen := make(map[string]struct{}, len(ignoreChanges))
	paths := make([]string, 0, len(ignoreChanges))
	for _, path := range ignoreChanges {
		for _, diff := range diffs {
			if ignoredPathMatchesDiff(path, diff.Path) {
				if _, ok := seen[path]; !ok {
					seen[path] = struct{}{}
					paths = append(paths, path)
				}
				break
			}
		}
	}
	return paths
}

func ignoredPathMatchesDiff(ignoredPath, diffPath string) bool {
	diffPath = strings.TrimPrefix(diffPath, "spec.")
	return types.FieldPathMatches(diffPath, ignoredPath) || types.FieldPathMatches(ignoredPath, diffPath)
}

// overlayJSONPath copies a path from source to destination. A missing source
// leaf removes the destination leaf, which represents an absent provider
// value. Arrays are supported both as complete fields and by numeric index.
func overlayJSONPath(destination *any, source any, segments []string) error {
	if len(segments) == 0 {
		return fmt.Errorf("empty path")
	}
	return overlayJSONPathAt(destination, source, segments)
}

func overlayJSONPathAt(destination *any, source any, segments []string) error {
	if len(segments) == 0 {
		*destination = source
		return nil
	}
	segment := segments[0]
	switch sourceNode := source.(type) {
	case map[string]any:
		sourceChild, sourceOK := sourceNode[segment]
		destinationNode, ok := (*destination).(map[string]any)
		if !ok {
			if *destination == nil {
				destinationNode = map[string]any{}
				*destination = destinationNode
			} else {
				return fmt.Errorf("expected object at %q", segment)
			}
		}
		if len(segments) == 1 {
			if sourceOK {
				destinationNode[segment] = sourceChild
			} else {
				delete(destinationNode, segment)
			}
			return nil
		}
		if !sourceOK {
			deleteJSONPath(destination, segments)
			return nil
		}
		destinationChild, destinationOK := destinationNode[segment]
		if !destinationOK {
			destinationChild = nil
		}
		if err := overlayJSONPathAt(&destinationChild, sourceChild, segments[1:]); err != nil {
			return err
		}
		destinationNode[segment] = destinationChild
		return nil
	case []any:
		index, err := strconv.Atoi(segment)
		if err != nil || index < 0 || index >= len(sourceNode) {
			return fmt.Errorf("expected valid array index %q", segment)
		}
		destinationNode, ok := (*destination).([]any)
		if !ok || index >= len(destinationNode) {
			return fmt.Errorf("expected array at index %q", segment)
		}
		if len(segments) == 1 {
			destinationNode[index] = sourceNode[index]
			return nil
		}
		return overlayJSONPathAt(&destinationNode[index], sourceNode[index], segments[1:])
	default:
		return fmt.Errorf("expected object or array before %q", segment)
	}
}

// deleteJSONPath removes only the requested leaf, pruning now-empty objects
// along that branch. Missing observed parents therefore cannot erase a
// sibling that is still managed by Praxis.
func deleteJSONPath(destination *any, segments []string) bool {
	if len(segments) == 0 {
		return false
	}
	switch node := (*destination).(type) {
	case map[string]any:
		if len(segments) == 1 {
			delete(node, segments[0])
			return len(node) == 0
		}
		child, ok := node[segments[0]]
		if !ok {
			return len(node) == 0
		}
		if deleteJSONPath(&child, segments[1:]) {
			delete(node, segments[0])
		} else {
			node[segments[0]] = child
		}
		return len(node) == 0
	case []any:
		index, err := strconv.Atoi(segments[0])
		if err != nil || index < 0 || index >= len(node) {
			return false
		}
		if len(segments) == 1 {
			node[index] = nil
			return false
		}
		child := node[index]
		if deleteJSONPath(&child, segments[1:]) {
			node[index] = nil
		} else {
			node[index] = child
		}
	}
	return false
}
