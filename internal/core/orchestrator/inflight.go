package orchestrator

import (
	"fmt"
	"sort"
	"time"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/provider"
)

type inFlightProvision struct {
	invocation       provider.ProvisionInvocation
	adapter          provider.Adapter
	timeout          time.Duration
	deadline         restate.Future
	readinessMaxWait time.Duration
	pollInterval     time.Duration
}

type pendingReadiness struct {
	waiter      provider.ReadyWaiter
	key         string
	outputs     map[string]any
	deadline    restate.Future
	maxDeadline restate.Future
	poll        restate.Future
	interval    time.Duration
	timeout     time.Duration
	maxWait     time.Duration
	probe       provider.ReadinessProbe
}

type inFlightDelete struct {
	invocation provider.DeleteInvocation
	adapter    provider.Adapter
	timeout    time.Duration
	deadline   restate.Future
}

type schedulerEventKind uint8

const (
	schedulerProvisionCompleted schedulerEventKind = iota
	schedulerProvisionTimedOut
	schedulerReadinessPoll
	schedulerReadinessResponse
	schedulerReadinessResourceTimedOut
	schedulerReadinessMaxWaitTimedOut
	schedulerRetryReady
)

type schedulerEvent struct {
	name string
	kind schedulerEventKind
}

type scheduledFuture[T any] struct {
	value  T
	future restate.Future
}

func waitFirstScheduled[T any](ctx restate.WorkflowContext, candidates []scheduledFuture[T]) (T, error) {
	var zero T
	futures := make([]restate.Future, len(candidates))
	for i := range candidates {
		futures[i] = candidates[i].future
	}
	selected, err := restate.WaitFirst(ctx, futures...)
	if err != nil {
		return zero, err
	}
	for _, candidate := range candidates {
		if selected == candidate.future {
			return candidate.value, nil
		}
	}
	return zero, fmt.Errorf("scheduler selected an unknown future")
}

// waitForSchedulerEvent selects every in-flight provision, dispatch deadline,
// readiness poll, readiness deadline, and retry wakeup in a stable input order.
// Restate records the selected future, so sorting is required for deterministic
// replay when two events become ready at the same time.
func waitForSchedulerEvent(
	ctx restate.WorkflowContext,
	inFlight map[string]*inFlightProvision,
	readiness map[string]*pendingReadiness,
	retryAt time.Time,
	now time.Time,
) (schedulerEvent, error) {
	candidates := make([]scheduledFuture[schedulerEvent], 0, 2*(len(inFlight)+len(readiness))+1)
	provisionNames := make([]string, 0, len(inFlight))
	for name := range inFlight {
		provisionNames = append(provisionNames, name)
	}
	sort.Strings(provisionNames)
	for _, name := range provisionNames {
		pending := inFlight[name]
		candidates = append(candidates,
			scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerProvisionCompleted}, pending.invocation.Future()},
			scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerProvisionTimedOut}, pending.deadline},
		)
	}
	readinessNames := make([]string, 0, len(readiness))
	for name := range readiness {
		readinessNames = append(readinessNames, name)
	}
	sort.Strings(readinessNames)
	for _, name := range readinessNames {
		pending := readiness[name]
		if pending.probe != nil {
			candidates = append(candidates, scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerReadinessResponse}, pending.probe.Future()})
		} else {
			candidates = append(candidates, scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerReadinessPoll}, pending.poll})
		}
		candidates = append(candidates, scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerReadinessResourceTimedOut}, pending.deadline})
		if pending.maxDeadline != nil {
			candidates = append(candidates, scheduledFuture[schedulerEvent]{schedulerEvent{name: name, kind: schedulerReadinessMaxWaitTimedOut}, pending.maxDeadline})
		}
	}
	if !retryAt.IsZero() {
		delay := retryAt.Sub(now)
		delay = max(time.Duration(0), delay)
		candidates = append(candidates, scheduledFuture[schedulerEvent]{
			value:  schedulerEvent{kind: schedulerRetryReady},
			future: restate.After(ctx, delay),
		})
	}
	return waitFirstScheduled(ctx, candidates)
}

func waitForDeleteSchedulerEvent(ctx restate.WorkflowContext, inFlight map[string]*inFlightDelete) (string, bool, error) {
	names := make([]string, 0, len(inFlight))
	for name := range inFlight {
		names = append(names, name)
	}
	sort.Strings(names)
	type deleteEvent struct {
		name     string
		timedOut bool
	}
	candidates := make([]scheduledFuture[deleteEvent], 0, len(names)*2)
	for _, name := range names {
		pending := inFlight[name]
		candidates = append(candidates,
			scheduledFuture[deleteEvent]{deleteEvent{name: name}, pending.invocation.Future()},
			scheduledFuture[deleteEvent]{deleteEvent{name: name, timedOut: true}, pending.deadline},
		)
	}
	event, err := waitFirstScheduled(ctx, candidates)
	if err != nil {
		return "", false, err
	}
	return event.name, event.timedOut, nil
}
