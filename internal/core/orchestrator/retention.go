// retention.go implements workspace-scoped event retention sweeps.
//
// Retention is scheduled via EventBus.ScheduleRetentionSweep, which sends a
// delayed message to EventBus.RunRetentionSweep. The sweep:
//
//  1. Loads the workspace's retention policy (maxAge, maxEventsPerDeployment,
//     sweepInterval).
//  2. Iterates all deployments in the workspace (via DeploymentIndex).
//  3. Prunes each deployment's EventStore.
//  4. Re-schedules itself using Restate's delayed send.
//
// This creates a self-perpetuating sweep loop: each completion schedules the
// next sweep at the configured interval.
package orchestrator

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/pkg/types"
)

const (
	retentionScheduleStateKey = "retentionSchedules"
	retentionSystemStreamBase = "__system__/retention/"
	retentionSinkSystemStream = "__system__/sinks"
	workspaceServiceName      = "WorkspaceService"
)

var defaultRetentionPolicy = retentionPolicySnapshot{
	MaxAge:                 "90d",
	MaxEventsPerDeployment: 10000,
	SweepInterval:          "24h",
}

// retentionPolicySnapshot captures the workspace's event retention configuration
// as loaded from the WorkspaceService.
type retentionPolicySnapshot struct {
	MaxAge                 string `json:"maxAge,omitempty"`
	MaxEventsPerDeployment int    `json:"maxEventsPerDeployment,omitempty"`
	SweepInterval          string `json:"sweepInterval,omitempty"`
}

// ScheduleRetentionSweep registers a delayed Restate message that will trigger
// RunRetentionSweep after the configured sweep interval. Idempotent: if a
// sweep is already scheduled for this workspace, this is a no-op.
func (b EventBus) ScheduleRetentionSweep(ctx restate.ObjectContext, req RetentionSweepRequest) error {
	workspace := strings.TrimSpace(req.Workspace)
	if workspace == "" {
		return restate.TerminalError(fmt.Errorf("workspace is required"), 400)
	}
	policy, err := loadRetentionPolicy(ctx, workspace)
	if err != nil {
		return err
	}
	delay, err := parseRetentionDuration(policy.SweepInterval)
	if err != nil {
		return restate.TerminalError(fmt.Errorf("invalid sweep interval %q: %w", policy.SweepInterval, err), 400)
	}
	scheduled, err := restate.Get[map[string]bool](ctx, retentionScheduleStateKey)
	if err != nil {
		return err
	}
	if scheduled == nil {
		scheduled = make(map[string]bool)
	}
	if scheduled[workspace] {
		return nil
	}
	restate.ObjectSend(ctx, EventBusServiceName, EventBusGlobalKey, "RunRetentionSweep").
		Send(RetentionSweepRequest{Workspace: workspace}, restate.WithDelay(delay))
	scheduled[workspace] = true
	restate.Set(ctx, retentionScheduleStateKey, scheduled)
	return nil
}

// RunRetentionSweep executes a full retention sweep for one workspace:
//  1. Clears the "scheduled" flag so a new sweep can be scheduled.
//  2. Loads the workspace's retention policy.
//  3. Computes the cutoff time from the policy's maxAge.
//  4. Emits a sweep_started system event.
//  5. Prunes each deployment's event store.
//  6. Emits a sweep_completed system event.
//  7. Re-schedules itself for the next interval.
func (b EventBus) RunRetentionSweep(ctx restate.ObjectContext, req RetentionSweepRequest) (RetentionSweepResult, error) {
	workspace := strings.TrimSpace(req.Workspace)
	if workspace == "" {
		return RetentionSweepResult{}, restate.TerminalError(fmt.Errorf("workspace is required"), 400)
	}
	if err := setRetentionScheduled(ctx, workspace, false); err != nil {
		return RetentionSweepResult{}, err
	}

	policy, err := loadRetentionPolicy(ctx, workspace)
	if err != nil {
		// A queued sweep may outlive a deleted workspace. Treat deletion as
		// cancellation and do not schedule another invocation.
		if restate.ErrorCode(err) == 404 && workspace != SystemEventRetentionScope {
			return RetentionSweepResult{Workspace: workspace}, nil
		}
		return RetentionSweepResult{Workspace: workspace}, err
	}
	now, err := currentTime(ctx)
	if err != nil {
		return RetentionSweepResult{Workspace: workspace}, err
	}
	before, err := retentionCutoff(now, policy.MaxAge)
	if err != nil {
		return RetentionSweepResult{Workspace: workspace}, restate.TerminalError(fmt.Errorf("invalid maxAge %q: %w", policy.MaxAge, err), 400)
	}

	_ = b.emitWorkspaceRetentionEvent(ctx, workspace, EventTypeSystemRetentionSweepStarted, EventSeverityInfo, map[string]any{
		"message":   "retention sweep started",
		"workspace": workspace,
		"maxAge":    policy.MaxAge,
	})

	var summaries []types.DeploymentSummary
	if workspace != SystemEventRetentionScope {
		summaries, err = restate.WithRequestType[ListFilter, []types.DeploymentSummary](
			restate.Object[[]types.DeploymentSummary](ctx, DeploymentIndexServiceName, DeploymentIndexGlobalKey, "List"),
		).Request(ListFilter{Workspace: workspace})
		if err != nil {
			return RetentionSweepResult{Workspace: workspace}, err
		}
	}

	result := RetentionSweepResult{
		Workspace:          workspace,
		DeploymentsScanned: len(summaries),
	}
	for _, summary := range summaries {
		pruneResult, pruneErr := pruneEventStream(ctx, summary.Key, before, policy.MaxEventsPerDeployment)
		if pruneErr != nil {
			result.FailedDeployments = append(result.FailedDeployments, summary.Key)
			continue
		}
		if pruneResult.PrunedEvents > 0 {
			result.DeploymentsPruned++
		}
		result.PrunedEvents += pruneResult.PrunedEvents
		result.PrunedChunks += pruneResult.PrunedChunks
	}

	// Retention lifecycle events use a synthetic stream and global sink events
	// use another; neither appears in DeploymentIndex, so prune them explicitly.
	systemStreams := []string{retentionSystemStreamBase + workspace}
	if workspace == SystemEventRetentionScope {
		systemStreams = append(systemStreams, retentionSinkSystemStream)
	}
	for _, streamKey := range systemStreams {
		pruneResult, pruneErr := pruneEventStream(ctx, streamKey, before, policy.MaxEventsPerDeployment)
		if pruneErr != nil {
			result.FailedDeployments = append(result.FailedDeployments, streamKey)
			continue
		}
		result.PrunedEvents += pruneResult.PrunedEvents
		result.PrunedChunks += pruneResult.PrunedChunks
	}

	_ = b.emitWorkspaceRetentionEvent(ctx, workspace, EventTypeSystemRetentionSweepCompleted, EventSeverityInfo, map[string]any{
		"message":            "retention sweep completed",
		"workspace":          workspace,
		"deploymentsScanned": result.DeploymentsScanned,
		"deploymentsPruned":  result.DeploymentsPruned,
		"prunedEvents":       result.PrunedEvents,
		"prunedChunks":       result.PrunedChunks,
		"failedDeployments":  result.FailedDeployments,
	})

	if scheduleErr := b.ScheduleRetentionSweep(ctx, RetentionSweepRequest{Workspace: workspace}); scheduleErr != nil {
		return result, scheduleErr
	}
	return result, nil
}

// setRetentionScheduled updates the durable flag that tracks whether a sweep
// is currently scheduled for a given workspace.
func setRetentionScheduled(ctx restate.ObjectContext, workspace string, scheduledValue bool) error {
	scheduled, err := restate.Get[map[string]bool](ctx, retentionScheduleStateKey)
	if err != nil {
		return err
	}
	if scheduled == nil {
		scheduled = make(map[string]bool)
	}
	if scheduledValue {
		scheduled[workspace] = true
	} else {
		delete(scheduled, workspace)
	}
	restate.Set(ctx, retentionScheduleStateKey, scheduled)
	return nil
}

// loadRetentionPolicy fetches the event retention policy from the workspace.
func loadRetentionPolicy(ctx restate.Context, workspace string) (retentionPolicySnapshot, error) {
	if workspace == SystemEventRetentionScope {
		return defaultRetentionPolicy, nil
	}
	return restate.Object[retentionPolicySnapshot](ctx, workspaceServiceName, workspace, "GetEventRetention").Request(restate.Void{})
}

func pruneEventStream(ctx restate.Context, key string, before time.Time, maxEvents int) (EventStorePruneResult, error) {
	return restate.WithRequestType[EventStorePruneRequest, EventStorePruneResult](
		restate.Object[EventStorePruneResult](ctx, DeploymentEventStoreServiceName, key, "Prune"),
	).Request(EventStorePruneRequest{Before: before, MaxEvents: maxEvents})
}

// parseRetentionDuration parses duration strings with extended support for "d"
// (days) and "h" (hours) suffixes in addition to Go's standard time.ParseDuration.
func parseRetentionDuration(raw string) (time.Duration, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, fmt.Errorf("duration is required")
	}
	if days, ok := strings.CutSuffix(value, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	// Fall through to time.ParseDuration so values like "1.5h" or "1h30m"
	// (valid Go durations) are not rejected.
	return time.ParseDuration(value)
}

// retentionCutoff computes the timestamp before which events are eligible for
// pruning, given the current time and the policy's maxAge.
func retentionCutoff(now time.Time, maxAge string) (time.Time, error) {
	duration, err := parseRetentionDuration(maxAge)
	if err != nil {
		return time.Time{}, err
	}
	return now.Add(-duration), nil
}

// emitWorkspaceRetentionEvent emits a system-level retention event scoped to
// the workspace (used for sweep_started and sweep_completed).
func (b EventBus) emitWorkspaceRetentionEvent(ctx restate.ObjectContext, workspace, eventType, severity string, data map[string]any) error {
	event, err := newRetentionSystemEvent(retentionSystemStreamBase+workspace, workspace, eventType, severity, "", data)
	if err != nil {
		return err
	}
	return b.Emit(ctx, event)
}

// newRetentionSystemEvent creates a system CloudEvent for retention operations.
func newRetentionSystemEvent(deploymentKey, workspace, eventType, severity, subject string, data map[string]any) (cloudevents.Event, error) {
	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetSource(fmt.Sprintf("/praxis/%s/%s", workspace, deploymentKey))
	event.SetType(eventType)
	if subject != "" {
		event.SetSubject(subject)
	}
	event.SetExtension(EventExtensionDeployment, deploymentKey)
	event.SetExtension(EventExtensionWorkspace, workspace)
	event.SetExtension(EventExtensionGeneration, int64(0))
	event.SetExtension(EventExtensionCategory, EventCategorySystem)
	event.SetExtension(EventExtensionSeverity, severity)
	if data == nil {
		data = map[string]any{"message": eventType}
	}
	if _, ok := data["message"]; !ok {
		data["message"] = eventType
	}
	if err := event.SetData(cloudevents.ApplicationJSON, data); err != nil {
		return cloudevents.Event{}, err
	}
	return event, nil
}
