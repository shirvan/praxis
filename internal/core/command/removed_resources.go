package command

import (
	"sort"

	"github.com/shirvan/praxis/internal/core/dag"
	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/pkg/types"
)

func missingDeploymentResources(existing *orchestrator.DeploymentState, desired []orchestrator.PlanResource) []orchestrator.ResourceState {
	if existing == nil || len(existing.Resources) == 0 {
		return nil
	}

	desiredByName := make(map[string]orchestrator.PlanResource, len(desired))
	for i := range desired {
		desiredByName[desired[i].Name] = desired[i]
	}

	missingByName := make(map[string]orchestrator.ResourceState)
	for name, resource := range existing.Resources {
		if resource == nil {
			continue
		}
		if replacement, exists := desiredByName[name]; exists &&
			replacement.Kind == resource.Kind && replacement.Key == resource.Key {
			continue
		}
		dependsOn := append([]string(nil), resource.DependsOn...)
		sort.Strings(dependsOn)
		missingByName[name] = orchestrator.ResourceState{
			Name:          resource.Name,
			Kind:          resource.Kind,
			Account:       resource.Account,
			AccountID:     resource.AccountID,
			DriverService: resource.DriverService,
			Key:           resource.Key,
			DependsOn:     dependsOn,
			Status:        resource.Status,
			Error:         resource.Error,
			Lifecycle:     cloneLifecycle(resource.Lifecycle),
			PriorReady:    resource.PriorReady,
			Conditions:    append([]types.Condition(nil), resource.Conditions...),
		}
	}
	if len(missingByName) == 0 {
		return nil
	}

	nodes := make([]*types.ResourceNode, 0, len(existing.Resources))
	for _, resource := range existing.Resources {
		if resource == nil {
			continue
		}
		nodes = append(nodes, &types.ResourceNode{
			Name:         resource.Name,
			Kind:         resource.Kind,
			Key:          resource.Key,
			Dependencies: append([]string(nil), resource.DependsOn...),
		})
	}

	ordered := make([]orchestrator.ResourceState, 0, len(missingByName))
	graph, err := dag.NewGraph(nodes)
	if err == nil {
		for _, name := range graph.ReverseTopo() {
			if resource, ok := missingByName[name]; ok {
				ordered = append(ordered, resource)
			}
		}
		return ordered
	}

	names := make([]string, 0, len(missingByName))
	for name := range missingByName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ordered = append(ordered, missingByName[name])
	}
	return ordered
}

func shouldDetachMissingResource(resource *orchestrator.ResourceState, orphanRemoved bool) bool {
	if orphanRemoved {
		return true
	}
	if resource.Lifecycle != nil && resource.Lifecycle.DeletionPolicy == types.DeletionPolicyOrphan {
		return true
	}
	switch resource.Status {
	case types.DeploymentResourcePending, types.DeploymentResourceDeleted, types.DeploymentResourceOrphaned:
		return true
	default:
		return false
	}
}

func missingDeletionsForPlan(existing *orchestrator.DeploymentState, desired []orchestrator.PlanResource) []orchestrator.ResourceState {
	missing := missingDeploymentResources(existing, desired)
	if len(missing) == 0 {
		return nil
	}
	filtered := missing[:0]
	for i := range missing {
		if shouldDetachMissingResource(&missing[i], false) {
			continue
		}
		filtered = append(filtered, missing[i])
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}
