package provider

import (
	"fmt"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/pkg/types"
)

// WaitReadyResult reports whether a provisioned resource is actually ready for
// downstream consumers.
type WaitReadyResult struct {
	Ready   bool           `json:"ready"`
	Message string         `json:"message,omitempty"`
	Outputs map[string]any `json:"outputs,omitempty"`
}

// ReadyWaiter starts a readiness observation without waiting for it. The
// workflow selects its future alongside every other in-flight resource and
// deadline, so a blocked driver status read cannot monopolize the scheduler.
type ReadyWaiter interface {
	BeginReadiness(ctx restate.Context, key string) ReadinessProbe
}

// ReadinessProbe advances one status/output step after Future is selected.
// Result returns complete=false only when a Ready status has started the
// follow-up typed GetOutputs request; callers then select Future again.
type ReadinessProbe interface {
	Future() restate.Future
	Result() (result WaitReadyResult, complete bool, err error)
}

type genericReadinessProbe[S, O, Obs any] struct {
	adapter *GenericAdapter[S, O, Obs]
	ctx     restate.Context
	key     string
	status  restate.ResponseFuture[types.StatusResponse]
	outputs restate.ResponseFuture[O]
}

// BeginReadiness is the common asynchronous readiness observation for every
// descriptor-backed adapter. The kernel is the lifecycle authority: a driver
// marks itself Ready only after its descriptor has observed a healthy provider
// state. Error and Deleted are terminal for this apply; other statuses poll.
func (a *GenericAdapter[S, O, Obs]) BeginReadiness(ctx restate.Context, key string) ReadinessProbe {
	return &genericReadinessProbe[S, O, Obs]{
		adapter: a,
		ctx:     ctx,
		key:     key,
		status: restate.WithRequestType[restate.Void, types.StatusResponse](
			restate.Object[types.StatusResponse](ctx, a.ServiceName(), key, "GetStatus"),
		).RequestFuture(restate.Void{}),
	}
}

func (p *genericReadinessProbe[S, O, Obs]) Future() restate.Future {
	if p.outputs != nil {
		return p.outputs
	}
	return p.status
}

func (p *genericReadinessProbe[S, O, Obs]) Result() (WaitReadyResult, bool, error) {
	if p.outputs != nil {
		outputs, err := p.outputs.Response()
		if err != nil {
			return WaitReadyResult{}, true, fmt.Errorf("read %s readiness outputs: %w", p.adapter.Kind(), err)
		}
		normalized, err := p.adapter.NormalizeOutputs(outputs)
		if err != nil {
			return WaitReadyResult{}, true, fmt.Errorf("normalize %s readiness outputs: %w", p.adapter.Kind(), err)
		}
		return WaitReadyResult{Ready: true, Message: "resource ready", Outputs: normalized}, true, nil
	}

	status, err := p.status.Response()
	if err != nil {
		return WaitReadyResult{}, true, fmt.Errorf("read %s readiness status: %w", p.adapter.Kind(), err)
	}
	switch status.Status {
	case types.StatusReady:
		p.outputs = restate.WithRequestType[restate.Void, O](
			restate.Object[O](p.ctx, p.adapter.ServiceName(), p.key, "GetOutputs"),
		).RequestFuture(restate.Void{})
		return WaitReadyResult{}, false, nil
	case types.StatusError:
		message := status.Error
		if message == "" {
			message = "driver reported an error"
		}
		return WaitReadyResult{}, true, fmt.Errorf("%s readiness failed: %s", p.adapter.Kind(), message)
	case types.StatusDeleted:
		return WaitReadyResult{}, true, fmt.Errorf("%s was deleted while waiting for readiness", p.adapter.Kind())
	default:
		return WaitReadyResult{Message: fmt.Sprintf("resource status: %s", status.Status)}, true, nil
	}
}
