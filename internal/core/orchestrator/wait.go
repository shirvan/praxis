package orchestrator

import (
	"fmt"
	"time"

	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/pkg/types"
)

const defaultWaitPollInterval = 10 * time.Second

// readinessConfig validates the polling contract before a driver operation is
// dispatched. The total resource deadline starts at dispatch; maxWait remains
// a readiness-phase cap and starts only after Provision has returned.
func readinessConfig(adapter provider.Adapter, lifecycle *types.LifecyclePolicy, resourceTimeout time.Duration) (provider.ReadyWaiter, time.Duration, time.Duration, error) {
	waiter, ok := adapter.(provider.ReadyWaiter)
	if !ok || !waitEnabled(lifecycle) {
		return nil, 0, 0, nil
	}
	interval, err := waitPollInterval(lifecycle)
	if err != nil {
		return nil, 0, 0, err
	}
	maxWait, err := waitMaxWait(lifecycle)
	if err != nil {
		return nil, 0, 0, err
	}
	if resourceTimeout <= 0 {
		return nil, 0, 0, fmt.Errorf("wait ready exceeded the resource timeout budget")
	}
	return waiter, interval, maxWait, nil
}

func waitEnabled(lifecycle *types.LifecyclePolicy) bool {
	if lifecycle == nil || lifecycle.Wait == nil || lifecycle.Wait.Enabled == nil {
		return true
	}
	return *lifecycle.Wait.Enabled
}

func waitPollInterval(lifecycle *types.LifecyclePolicy) (time.Duration, error) {
	if lifecycle == nil || lifecycle.Wait == nil || lifecycle.Wait.PollInterval == "" {
		return defaultWaitPollInterval, nil
	}
	interval, err := time.ParseDuration(lifecycle.Wait.PollInterval)
	if err != nil {
		return 0, err
	}
	if interval <= 0 {
		// A zero/negative interval would hot-loop WaitReady calls and grow the
		// journal until maxWait expires.
		return 0, fmt.Errorf("lifecycle.wait.pollInterval must be positive, got %q", lifecycle.Wait.PollInterval)
	}
	return interval, nil
}

func waitMaxWait(lifecycle *types.LifecyclePolicy) (time.Duration, error) {
	if lifecycle == nil || lifecycle.Wait == nil || lifecycle.Wait.MaxWait == "" {
		return 0, nil
	}
	return time.ParseDuration(lifecycle.Wait.MaxWait)
}
