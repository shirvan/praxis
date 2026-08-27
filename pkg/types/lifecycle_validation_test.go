package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateLifecyclePolicy_ValidatesNestedControls(t *testing.T) {
	negative := -1
	tests := []struct {
		name   string
		policy LifecyclePolicy
		want   string
	}{
		{name: "deletion policy", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, DeletionPolicy: "KeepMaybe"}, want: "deletionPolicy"},
		{name: "retry count", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, Retry: &RetryPolicy{MaxRetries: &negative}}, want: "maxRetries"},
		{name: "retry duration", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, Retry: &RetryPolicy{BaseDelay: "later"}}, want: "baseDelay"},
		{name: "timeout", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, Timeouts: &ResourceTimeouts{Delete: "0s"}}, want: "timeouts.delete"},
		{name: "wait ordering", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, Wait: &ResourceWaitPolicy{PollInterval: "2m", MaxWait: "1m"}}, want: "pollInterval must not exceed"},
		{name: "recovery mode", policy: LifecyclePolicy{Reconcile: ReconcileModeAuto, Recovery: &RecoveryPolicy{Mode: "Sometimes"}}, want: "recovery.mode"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorContains(t, ValidateLifecyclePolicy(test.policy), test.want)
		})
	}
}
