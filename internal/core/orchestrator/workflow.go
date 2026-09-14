// workflow.go implements the apply/re-apply deployment workflow.
//
// The workflow is a Restate durable workflow keyed by deployment. Restate
// guarantees that Run() will execute exactly once for each workflow start,
// automatically journaling completed steps so that restarts after transient
// failures resume from the last successful step rather than re-executing
// side-effecting driver calls.
package orchestrator

import (
	"fmt"
	"maps"
	"time"

	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/dag"
	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/drivers"
	"github.com/shirvan/praxis/pkg/types"
)

// DeploymentWorkflow executes one apply/re-apply run for a deployment.
//
// The workflow itself is intentionally thin on durable state. The authoritative
// lifecycle record lives in DeploymentStateObj. This keeps the workflow focused
// on scheduling, dispatching, waiting, and translating driver outcomes into
// deployment-level state transitions.
//
// Architecture note: DeploymentWorkflow is a Restate Workflow (not a Virtual
// Object). Each apply invocation gets its own durable execution. The workflow
// communicates with DeploymentStateObj (a Virtual Object) to persist state that
// must survive across workflow generations (e.g. re-apply increments generation
// but keeps the same deployment key).
type DeploymentWorkflow struct {
	// providers is the registry of typed provider adapters that translate
	// abstract resource kinds (e.g. "praxis:aws:s3:Bucket") into concrete
	// driver service calls.
	providers *provider.Registry
}

// NewDeploymentWorkflow constructs the apply workflow.
func NewDeploymentWorkflow(providers *provider.Registry) *DeploymentWorkflow {
	return &DeploymentWorkflow{providers: providers}
}

// ServiceName returns the Restate service name under which this workflow is
// registered. Callers use DeploymentWorkflowServiceName to start new runs.
func (*DeploymentWorkflow) ServiceName() string {
	return DeploymentWorkflowServiceName
}

// Run executes the deployment plan using eager dispatch:
//
//   - resources start as soon as their direct dependencies complete
//   - outputs are fed back into dispatch-time expression hydration
//   - dependency failures mark downstream resources as Skipped
//   - cancellation stops new dispatches but lets in-flight operations finish
func (w *DeploymentWorkflow) Run(ctx restate.WorkflowContext, plan DeploymentPlan) (DeploymentResult, error) {
	if plan.Key == "" {
		return DeploymentResult{}, restate.TerminalError(fmt.Errorf("deployment key is required"), 400)
	}

	// ---------------------------------------------------------------
	// Phase 1: Validate preconditions
	// ---------------------------------------------------------------
	// The deployment must already be initialised in DeploymentStateObj.
	// Initialisation happens in the command layer before the workflow starts,
	// ensuring the durable state record exists with generation > 0.
	state, err := getDeploymentState(ctx, plan.Key)
	if err != nil {
		return DeploymentResult{}, err
	}
	if state == nil {
		return DeploymentResult{}, restate.TerminalError(
			fmt.Errorf("deployment %q must be initialized in %s before starting the workflow", plan.Key, DeploymentStateServiceName),
			404,
		)
	}

	// Build the DAG from the plan's resource dependency declarations.
	// graphFromPlanResources validates that the dependency graph is acyclic.
	// An invalid graph (cycles, missing nodes) is a terminal error because
	// no amount of retrying will fix structural template problems.
	graph, err := graphFromPlanResources(plan.Resources)
	if err != nil {
		now, nowErr := currentTime(ctx)
		if nowErr == nil {
			if finalizeErr := finalizeDeployment(ctx, plan.Key, FinalizeRequest{
				Status:    types.DeploymentFailed,
				Error:     err.Error(),
				UpdatedAt: now,
			}); finalizeErr != nil {
				return DeploymentResult{}, restate.TerminalError(
					fmt.Errorf("invalid deployment graph: %w (additionally, failed to finalize deployment: %w)", err, finalizeErr),
					400,
				)
			}
		}
		return DeploymentResult{}, restate.TerminalError(fmt.Errorf("invalid deployment graph: %w", err), 400)
	}

	// ---------------------------------------------------------------
	// Phase 1b: Approval gate (protected workspaces)
	// ---------------------------------------------------------------
	// The plan is fully computed and validated but nothing has been
	// dispatched. A protected deployment suspends here on a durable
	// awakeable until the command service's Approve/Reject handler resolves
	// it — the suspension survives crashes and costs nothing while parked.
	if plan.RequiresApproval {
		approval := restate.Awakeable[types.ApprovalDecision](ctx)
		gateTime, err := currentTime(ctx)
		if err != nil {
			return DeploymentResult{}, err
		}
		if err := requestApproval(ctx, plan.Key, ApprovalGate{
			AwakeableID: approval.Id(),
			RequestedAt: gateTime,
		}); err != nil {
			return DeploymentResult{}, err
		}
		state.Status = types.DeploymentAwaitingApproval
		state.UpdatedAt = gateTime
		if err := upsertDeploymentSummary(ctx, deploymentSummaryFromState(state)); err != nil {
			return DeploymentResult{}, err
		}
		requestedEvent, err := NewDeploymentApprovalRequestedEvent(plan.Key, plan.Workspace, state.Generation, gateTime)
		if err != nil {
			return DeploymentResult{}, err
		}
		EmitDeploymentCloudEventBestEffort(ctx, requestedEvent)

		decision, decisionErr := approval.Result()
		if decisionErr != nil {
			// A rejected awakeable surfaces as an error; treat it as a
			// rejection so the deployment still terminates cleanly.
			decision = types.ApprovalDecision{Approved: false, Comment: decisionErr.Error()}
		}
		decidedAt, err := currentTime(ctx)
		if err != nil {
			return DeploymentResult{}, err
		}
		decidedEvent, err := NewDeploymentApprovalDecidedEvent(plan.Key, plan.Workspace, state.Generation, decidedAt, decision)
		if err != nil {
			return DeploymentResult{}, err
		}
		EmitDeploymentCloudEventBestEffort(ctx, decidedEvent)
		if !decision.Approved {
			message := "deployment rejected"
			if decision.DecidedBy != "" {
				message += " by " + decision.DecidedBy
			}
			if decision.Comment != "" {
				message += ": " + decision.Comment
			}
			if err := finalizeDeployment(ctx, plan.Key, FinalizeRequest{
				Status:    types.DeploymentCancelled,
				Error:     message,
				UpdatedAt: decidedAt,
			}); err != nil {
				return DeploymentResult{}, err
			}
			state.Status = types.DeploymentCancelled
			state.Error = message
			state.UpdatedAt = decidedAt
			if err := upsertDeploymentSummary(ctx, deploymentSummaryFromState(state)); err != nil {
				return DeploymentResult{}, err
			}
			terminalEvent, err := NewDeploymentTerminalEvent(plan.Key, plan.Workspace, state.Generation, decidedAt, types.DeploymentCancelled, message)
			if err != nil {
				return DeploymentResult{}, err
			}
			// Terminal events are load-bearing: `praxis observe` exits only when
			// it reads one from the event store. Must persist, not best-effort.
			if err := EmitDeploymentCloudEvent(ctx, terminalEvent); err != nil {
				return DeploymentResult{}, err
			}
			return DeploymentResult{Key: plan.Key, Status: types.DeploymentCancelled, Error: message}, nil
		}
	}

	// ---------------------------------------------------------------
	// Phase 2: Transition to Running
	// ---------------------------------------------------------------
	// currentTime is wrapped in restate.Run so Restate journals the timestamp,
	// ensuring deterministic replay if the workflow restarts.
	now, err := currentTime(ctx)
	if err != nil {
		return DeploymentResult{}, err
	}
	// Persist the Running status in both DeploymentStateObj and the global
	// DeploymentIndex so the CLI can poll for progress.
	if err := setDeploymentStatus(ctx, plan.Key, StatusUpdate{
		Status:    types.DeploymentRunning,
		UpdatedAt: now,
	}); err != nil {
		return DeploymentResult{}, err
	}
	state.Status = types.DeploymentRunning
	state.UpdatedAt = now
	if err := upsertDeploymentSummary(ctx, deploymentSummaryFromState(state)); err != nil {
		return DeploymentResult{}, err
	}
	startedEvent, err := NewDeploymentStartedEvent(plan.Key, plan.Workspace, state.Generation, now)
	if err != nil {
		return DeploymentResult{}, err
	}
	EmitDeploymentCloudEventBestEffort(ctx, startedEvent)

	// Omitted resources were accepted and durably reserved by InitDeployment.
	// Clean them only after the approval gate and Running transition. A failure
	// leaves their prior ownership and PendingRemoval records intact so a later
	// apply or delete can safely resume cleanup.
	if err := cleanupPendingRemovals(ctx, w.providers, plan.Key, state, false, false); err != nil {
		failedAt, timeErr := currentTime(ctx)
		if timeErr != nil {
			return DeploymentResult{}, timeErr
		}
		message := fmt.Sprintf("remove omitted resources: %v", err)
		if finalizeErr := finalizeDeployment(ctx, plan.Key, FinalizeRequest{
			Status: types.DeploymentFailed, Error: message, UpdatedAt: failedAt,
		}); finalizeErr != nil {
			return DeploymentResult{}, fmt.Errorf("%s; finalize failed deployment: %w", message, finalizeErr)
		}
		state.Status = types.DeploymentFailed
		state.Error = message
		state.UpdatedAt = failedAt
		if err := upsertDeploymentSummary(ctx, deploymentSummaryFromState(state)); err != nil {
			return DeploymentResult{}, err
		}
		if err := emitDeploymentFailureTerminal(ctx, plan.Key, plan.Workspace, state.Generation, failedAt, message); err != nil {
			return DeploymentResult{}, err
		}
		return DeploymentResult{Key: plan.Key, Status: types.DeploymentFailed, Error: message}, nil
	}

	// ---------------------------------------------------------------
	// Phase 3: Prepare the DAG scheduler and execution state
	// ---------------------------------------------------------------
	// The Schedule wraps the DAG graph and exposes a Ready() method that
	// returns resources whose direct dependencies are all in the completed
	// set. This is the core of the eager parallel dispatch strategy.
	schedule := dag.NewSchedule(graph)

	// executionState tracks per-resource statuses, outputs, and errors across
	// the dispatch loop. loadOutputs seeds it with any outputs persisted from
	// a previous generation (relevant for re-apply scenarios).
	exec := newExecutionState(plan.Resources)
	exec.loadOutputs(state.Outputs)

	// ForceReplace resources will be deleted before re-provisioning.
	replaceSet := make(map[string]bool, len(plan.ForceReplace))
	for _, name := range plan.ForceReplace {
		replaceSet[name] = true
	}

	// inFlight tracks resources currently being provisioned by their driver.
	// Each entry maps resource name → ProvisionInvocation, which wraps a
	// Restate future for the async driver call.
	inFlight := make(map[string]*inFlightProvision)
	readiness := make(map[string]*pendingReadiness)
	cancellationRequested := false

	// ---------------------------------------------------------------
	// Phase 4: Main dispatch loop (eager parallel execution)
	// ---------------------------------------------------------------
	// Each iteration:
	//   1. Check for cancellation (polls DeploymentStateObj.IsCancelled).
	//   2. Collect "ready" resources (all deps satisfied, not yet dispatched).
	//   3. For each ready resource:
	//      a. Hydrate expressions: resolve "resources.X.outputs.Y" references
	//         from completed resource outputs into the resource spec.
	//      b. Look up the provider adapter for this resource kind.
	//      c. If force-replace, delete the old resource first.
	//      d. Dispatch the driver Provision call (async via Restate).
	//   4. Wait for any one in-flight resource to complete (WaitFirst).
	//   5. Record the outcome (Ready or Error), feed outputs back for hydration.
	//   6. Repeat until no resources are left to dispatch and nothing is in-flight.
	for {
		// --- Step 4a: Check cancellation flag ---
		// The cancel flag is a durable boolean in DeploymentStateObj. Polling
		// it via a shared handler is safe because it's read-only. Once set,
		// no new resources are dispatched, but in-flight ones run to completion.
		if !cancellationRequested {
			cancelled, err := deploymentCancelled(ctx, plan.Key)
			if err != nil {
				return DeploymentResult{}, err
			}
			if cancelled {
				cancellationRequested = true
				cancelEvent, eventErr := NewCommandCancelEvent(plan.Key, plan.Workspace, state.Generation, time.Time{})
				if eventErr != nil {
					return DeploymentResult{}, eventErr
				}
				EmitDeploymentCloudEventBestEffort(ctx, cancelEvent)
			}
		}

		loopNow, err := currentTime(ctx)
		if err != nil {
			return DeploymentResult{}, err
		}

		// --- Step 4b: Dispatch ready resources ---
		if !cancellationRequested {
			ready := exec.readyAt(schedule, loopNow)
			for _, name := range ready {
				if plan.MaxParallelism > 0 && len(inFlight) >= plan.MaxParallelism {
					break
				}
				resource := exec.plan[name]

				// Expression hydration: resolve cross-resource output references.
				// For example, a security group rule may reference
				// "resources.vpc.outputs.vpcId" which gets replaced with the
				// actual VPC ID from the completed VPC resource's outputs.
				// HydrateExprs writes typed values (ints stay ints, arrays stay
				// arrays) back into the JSON spec at the recorded paths.
				hydratedSpec, err := HydrateExprs(resource.Spec, resource.Expressions, exec.outputs)
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("failed to hydrate spec: %v", err)); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}

				// Look up the typed provider adapter for this resource's driver kind.
				// The adapter translates between the generic orchestrator protocol
				// (Provision/Delete with raw JSON) and the typed driver interface.
				adapter, err := w.providers.Get(resource.Kind)
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, err.Error()); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}

				// Decode the hydrated JSON spec into the driver's typed Go struct.
				// This catches schema mismatches early before hitting the wire.
				decodedSpec, err := adapter.DecodeSpec(hydratedSpec)
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("failed to decode driver spec: %v", err)); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}

				// Force replacement: delete the existing resource before re-provisioning.
				if replaceSet[name] {
					if resource.Lifecycle != nil && resource.Lifecycle.PreventDestroy {
						policyEvent, eventErr := NewPolicyPreventedDestroyEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, name, resource.Kind, "force-replace")
						if eventErr != nil {
							return DeploymentResult{}, eventErr
						}
						EmitCloudEventBestEffort(ctx, policyEvent)
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind,
							fmt.Sprintf("resource %s has lifecycle.preventDestroy enabled; refusing to force-replace", name)); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}

					replaceEvent, eventErr := NewResourceReplaceStartedEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, name, resource.Kind)
					if eventErr != nil {
						return DeploymentResult{}, eventErr
					}
					EmitDeploymentCloudEventBestEffort(ctx, replaceEvent)

					replaceDeleteTimeout, timeoutErr := resolveDeleteTimeout(adapter, resource.Lifecycle)
					if timeoutErr != nil {
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, timeoutErr.Error()); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}

					delInvocation, err := adapter.Delete(ctx, resource.Key)
					if err != nil {
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("force-replace delete dispatch failed: %v", err)); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}
					// Use a timeout to prevent a stuck force-replace delete from
					// blocking the entire dispatch loop.
					delTimeout := restate.After(ctx, replaceDeleteTimeout)
					delFirst, delErr := restate.WaitFirst(ctx, delInvocation.Future(), delTimeout)
					if delErr != nil {
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("force-replace delete wait error: %v", delErr)); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}
					if delFirst == delTimeout {
						errMsg := timeoutOutcomeMessage("force-replace delete", replaceDeleteTimeout)
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, errMsg); err != nil {
							return DeploymentResult{}, err
						}
						if err := recordTimeoutEvidence(ctx, plan.Key, plan.Workspace, state.Generation, exec, name, resource.Kind, "force-replace delete", replaceDeleteTimeout, errMsg); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}
					if err := delInvocation.Done(); err != nil {
						if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("force-replace delete failed: %v", err)); err != nil {
							return DeploymentResult{}, err
						}
						continue
					}
				}

				// Dispatch the async provisioning call. This creates a Restate
				// invocation to the driver service and returns a future. The driver
				// call runs independently; the workflow awaits it in the WaitFirst
				// block below.
				provisionTimeout, err := resolveProvisionTimeout(adapter, resource.Lifecycle, state.Resources[name] != nil && state.Resources[name].PriorReady)
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, err.Error()); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}
				_, pollInterval, readinessTimeout, err := readinessConfig(adapter, resource.Lifecycle, provisionTimeout)
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, err.Error()); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}

				invocation, err := adapter.Provision(ctx, resource.Key, resourceAccount(resource, plan), decodedSpec, types.NormalizeLifecyclePolicy(resource.Lifecycle))
				if err != nil {
					if err := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, name, resource.Kind, fmt.Sprintf("failed to dispatch driver call: %v", err)); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}

				exec.markProvisioning(name)
				conditions := dispatchedConditions(exec.conditionsFor(name), loopNow, "resource operation dispatched")
				exec.setConditions(name, conditions)
				inFlight[name] = &inFlightProvision{
					invocation:       invocation,
					adapter:          adapter,
					timeout:          provisionTimeout,
					deadline:         restate.After(ctx, provisionTimeout),
					readinessMaxWait: readinessTimeout,
					pollInterval:     pollInterval,
				}

				dispatchStatus := types.DeploymentResourceProvisioning
				if rs := state.Resources[name]; rs != nil && rs.PriorReady {
					dispatchStatus = types.DeploymentResourceUpdating
				}
				if err := updateDeploymentResource(ctx, plan.Key, ResourceUpdate{
					Name:       name,
					Status:     dispatchStatus,
					Conditions: conditions,
				}); err != nil {
					return DeploymentResult{}, err
				}
				dispatchedEvent, eventErr := NewResourceDispatchedEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, name, resource.Kind)
				if eventErr != nil {
					return DeploymentResult{}, eventErr
				}
				EmitDeploymentCloudEventBestEffort(ctx, dispatchedEvent)
			}
		}

		if len(inFlight) == 0 && len(readiness) == 0 {
			if cancellationRequested {
				break
			}
			if nextRetryAt, ok := exec.nextRetryAt(); ok {
				if loopNow.Before(nextRetryAt) {
					if err := restate.Sleep(ctx, nextRetryAt.Sub(loopNow)); err != nil {
						return DeploymentResult{}, err
					}
				}
				continue
			}
			if len(exec.readyAt(schedule, loopNow)) == 0 {
				break
			}
		}

		if len(inFlight) == 0 && len(readiness) == 0 {
			continue
		}

		// Provision completion, dispatch deadlines, and readiness polls are
		// selected together. A pending readiness check therefore cannot hold
		// independent DAG branches behind a blocking sleep loop.
		nextRetryAt, _ := exec.nextRetryAt()
		event, err := waitForSchedulerEvent(ctx, inFlight, readiness, nextRetryAt, loopNow)
		if err != nil {
			return DeploymentResult{}, fmt.Errorf("wait for scheduled resource event: %w", err)
		}
		if event.kind == schedulerRetryReady {
			continue
		}
		resourceName := event.name
		resource := exec.plan[resourceName]
		if event.kind == schedulerReadinessResourceTimedOut || event.kind == schedulerReadinessMaxWaitTimedOut {
			pending := readiness[resourceName]
			delete(readiness, resourceName)
			timeout := pending.timeout
			operation := "resource readiness"
			if event.kind == schedulerReadinessMaxWaitTimedOut {
				timeout = pending.maxWait
				operation = "resource readiness max wait"
			}
			errMsg := timeoutOutcomeMessage(operation, timeout)
			if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, errMsg); recErr != nil {
				return DeploymentResult{}, recErr
			}
			waitEvent, eventErr := NewResourceWaitTimeoutEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, resourceName, resource.Kind, errMsg)
			if eventErr != nil {
				return DeploymentResult{}, eventErr
			}
			EmitDeploymentCloudEventBestEffort(ctx, waitEvent)
			continue
		}
		if event.kind == schedulerReadinessPoll {
			pending := readiness[resourceName]
			pending.probe = pending.waiter.BeginReadiness(ctx, pending.key)
			continue
		}
		if event.kind == schedulerReadinessResponse {
			pending := readiness[resourceName]
			result, complete, waitErr := pending.probe.Result()
			if waitErr != nil {
				delete(readiness, resourceName)
				if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, waitErr.Error()); recErr != nil {
					return DeploymentResult{}, recErr
				}
				continue
			}
			if !complete {
				continue
			}
			pending.probe = nil
			if !result.Ready {
				pending.poll = restate.After(ctx, pending.interval)
				continue
			}
			delete(readiness, resourceName)
			outputs := mergeReadinessOutputs(pending.outputs, result.Outputs)
			if err := w.recordResourceReady(ctx, plan, state.Generation, exec, resourceName, resource, outputs); err != nil {
				return DeploymentResult{}, err
			}
			continue
		}

		pending := inFlight[resourceName]
		delete(inFlight, resourceName)
		if event.kind == schedulerProvisionTimedOut {
			errMsg := timeoutOutcomeMessage("resource provision", pending.timeout)
			if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, errMsg); recErr != nil {
				return DeploymentResult{}, recErr
			}
			if recErr := recordTimeoutEvidence(ctx, plan.Key, plan.Workspace, state.Generation, exec, resourceName, resource.Kind, "resource provision", pending.timeout, errMsg); recErr != nil {
				return DeploymentResult{}, recErr
			}
			continue
		}

		// Retrieve the resource outputs from the completed driver call.
		// If the driver returned an error, this is a resource-level failure
		// (not a workflow infrastructure error). The resource is marked Error,
		// and all transitive dependents are marked Skipped.
		outputs, err := pending.invocation.Outputs()
		if err != nil {
			resource := exec.plan[resourceName]

			if retryable, ok := types.IsRetryable(err); ok {
				retryConfig, cfgErr := resolveRetryConfig(plan, resource.Lifecycle)
				if cfgErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, cfgErr.Error()); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				nextAttempt := exec.retryCount(resourceName) + 1
				if nextAttempt <= retryConfig.MaxRetries {
					retryDelay := nextRetryDelay(resourceName, nextAttempt, retryConfig, retryable.RetryAfter)
					retryAt, timeErr := currentTime(ctx)
					if timeErr != nil {
						return DeploymentResult{}, timeErr
					}
					retryAt = retryAt.Add(retryDelay)
					message := fmt.Sprintf("retry %d/%d scheduled after %s: %s", nextAttempt, retryConfig.MaxRetries, retryDelay, err.Error())
					exec.markRetrying(resourceName, message, retryAt)
					conditions := retryingConditions(exec.conditionsFor(resourceName), retryAt, message)
					exec.setConditions(resourceName, conditions)
					if err := updateDeploymentResource(ctx, plan.Key, ResourceUpdate{
						Name:       resourceName,
						Status:     types.DeploymentResourcePending,
						Error:      message,
						Conditions: conditions,
					}); err != nil {
						return DeploymentResult{}, err
					}
					continue
				}
				err = fmt.Errorf("retry limit exceeded after %d attempt(s): %w", exec.retryCount(resourceName), err)
			}

			// Auto-replace: only an explicit replacement-required terminal
			// result authorizes deletion when the plan has AllowReplace enabled.
			// Ordinary conflicts, including ownership conflicts, must fail.
			// The workflow will delete the
			// resource and re-provision it instead of failing outright.
			if shouldAutoReplace(plan, err) {
				// Respect lifecycle.preventDestroy even in auto-replace.
				if resource.Lifecycle != nil && resource.Lifecycle.PreventDestroy {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("resource %s requires replacement (immutable field conflict) but has lifecycle.preventDestroy enabled: %s", resourceName, err.Error())); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				// Emit a warning event so operators can see auto-replace activity.
				autoReplaceEvent, eventErr := NewResourceAutoReplaceStartedEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, resourceName, resource.Kind, err.Error())
				if eventErr != nil {
					return DeploymentResult{}, eventErr
				}
				EmitDeploymentCloudEventBestEffort(ctx, autoReplaceEvent)
				ctx.Log().Warn("auto-replacing resource due to immutable field conflict",
					"resource", resourceName, "kind", resource.Kind, "error", err.Error())

				// Look up the adapter again for the delete+re-provision sequence.
				adapter, adapterErr := w.providers.Get(resource.Kind)
				if adapterErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace failed: %v", adapterErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				// Delete the existing resource (same timeout as force-replace).
				replaceDeleteTimeout, timeoutErr := resolveDeleteTimeout(adapter, resource.Lifecycle)
				if timeoutErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, timeoutErr.Error()); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				delInvocation, delErr := adapter.Delete(ctx, resource.Key)
				if delErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace delete dispatch failed: %v", delErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				delTimeout := restate.After(ctx, replaceDeleteTimeout)
				delFirst, delWaitErr := restate.WaitFirst(ctx, delInvocation.Future(), delTimeout)
				if delWaitErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace delete wait error: %v", delWaitErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				if delFirst == delTimeout {
					errMsg := timeoutOutcomeMessage("auto-replace delete", replaceDeleteTimeout)
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, errMsg); recErr != nil {
						return DeploymentResult{}, recErr
					}
					if recErr := recordTimeoutEvidence(ctx, plan.Key, plan.Workspace, state.Generation, exec, resourceName, resource.Kind, "auto-replace delete", replaceDeleteTimeout, errMsg); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				if doneErr := delInvocation.Done(); doneErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace delete failed: %v", doneErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				// Re-decode the spec and re-dispatch provision.
				hydratedSpec, hydrErr := HydrateExprs(resource.Spec, resource.Expressions, exec.outputs)
				if hydrErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace re-hydrate failed: %v", hydrErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				decodedSpec, decErr := adapter.DecodeSpec(hydratedSpec)
				if decErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace decode spec failed: %v", decErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				_, pollInterval, readinessTimeout, waitErr := readinessConfig(adapter, resource.Lifecycle, pending.timeout)
				if waitErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, waitErr.Error()); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}
				reProvInvocation, provErr := adapter.Provision(ctx, resource.Key, resourceAccount(resource, plan), decodedSpec, types.NormalizeLifecyclePolicy(resource.Lifecycle))
				if provErr != nil {
					if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind,
						fmt.Sprintf("auto-replace re-provision dispatch failed: %v", provErr)); recErr != nil {
						return DeploymentResult{}, recErr
					}
					continue
				}

				// Put the re-provisioned resource back in flight.
				exec.resetToPending(resourceName)
				exec.markProvisioning(resourceName)
				dispatchTime, timeErr := currentTime(ctx)
				if timeErr != nil {
					return DeploymentResult{}, timeErr
				}
				conditions := dispatchedConditions(exec.conditionsFor(resourceName), dispatchTime, "resource operation re-dispatched after replacement")
				exec.setConditions(resourceName, conditions)
				inFlight[resourceName] = &inFlightProvision{
					invocation:       reProvInvocation,
					adapter:          adapter,
					timeout:          pending.timeout,
					deadline:         restate.After(ctx, pending.timeout),
					readinessMaxWait: readinessTimeout,
					pollInterval:     pollInterval,
				}
				continue
			}

			if recErr := w.recordApplyFailure(ctx, plan.Key, plan.Workspace, state.Generation, exec, schedule, resourceName, resource.Kind, err.Error()); recErr != nil {
				return DeploymentResult{}, recErr
			}
			continue
		}

		if waiter, ok := pending.adapter.(provider.ReadyWaiter); ok && waitEnabled(resource.Lifecycle) {
			readiness[resourceName] = &pendingReadiness{
				waiter:   waiter,
				key:      resource.Key,
				outputs:  outputs,
				deadline: pending.deadline,
				poll:     restate.After(ctx, 0),
				interval: pending.pollInterval,
				timeout:  pending.timeout,
				maxWait:  pending.readinessMaxWait,
			}
			if pending.readinessMaxWait > 0 {
				readiness[resourceName].maxDeadline = restate.After(ctx, pending.readinessMaxWait)
			}
			continue
		}
		if err := w.recordResourceReady(ctx, plan, state.Generation, exec, resourceName, resource, outputs); err != nil {
			return DeploymentResult{}, err
		}
	}

	// ---------------------------------------------------------------
	// Phase 5: Determine final deployment status
	// ---------------------------------------------------------------
	finalStatus := types.DeploymentComplete
	finalError := ""
	if cancellationRequested {
		pending := exec.skipPendingForCancellation()
		// Fetch a fresh timestamp: `now` was journaled before the dispatch
		// loop, which can run for many minutes.
		skippedAt, err := currentTime(ctx)
		if err != nil {
			return DeploymentResult{}, err
		}
		for _, name := range pending {
			resource := exec.plan[name]
			conditions := skippedConditions(exec.conditionsFor(name), skippedAt, exec.errors[name])
			exec.setConditions(name, conditions)
			if err := updateDeploymentResource(ctx, plan.Key, ResourceUpdate{
				Name:       name,
				Status:     types.DeploymentResourceSkipped,
				Error:      exec.errors[name],
				Conditions: conditions,
			}); err != nil {
				return DeploymentResult{}, err
			}
			skippedEvent, eventErr := NewResourceSkippedEvent(plan.Key, plan.Workspace, state.Generation, time.Time{}, name, resource.Kind, types.DeploymentCancelled, exec.errors[name])
			if eventErr != nil {
				return DeploymentResult{}, eventErr
			}
			EmitDeploymentCloudEventBestEffort(ctx, skippedEvent)
		}
		finalStatus = types.DeploymentCancelled
		finalError = exec.failureSummary()
	} else if exec.hasFailures() {
		finalStatus = types.DeploymentFailed
		finalError = exec.failureSummary()
	}

	// ---------------------------------------------------------------
	// Phase 6: Finalize and emit terminal event
	// ---------------------------------------------------------------
	now, err = currentTime(ctx)
	if err != nil {
		return DeploymentResult{}, err
	}
	// Write the terminal status to DeploymentStateObj.Finalize, which also
	// cleans up resource-event-owner mappings if the deployment was fully deleted.
	if err := finalizeDeployment(ctx, plan.Key, FinalizeRequest{
		Status:    finalStatus,
		Error:     finalError,
		UpdatedAt: now,
	}); err != nil {
		return DeploymentResult{}, err
	}
	state.Status = finalStatus
	state.Error = finalError
	state.UpdatedAt = now
	state.Outputs = exec.outputs
	if err := upsertDeploymentSummary(ctx, deploymentSummaryFromState(state)); err != nil {
		return DeploymentResult{}, err
	}
	// Sync failed/skipped resources to the resource index so cross-deployment
	// queries reflect the terminal state of every resource in this deployment.
	for _, name := range exec.order {
		status := exec.statuses[name]
		if status == types.DeploymentResourceReady {
			continue // already indexed at dispatch time
		}
		resource := exec.plan[name]
		if err := upsertResourceIndex(ctx, ResourceIndexEntry{
			Kind:          resource.Kind,
			Key:           resource.Key,
			Account:       resource.Account,
			AccountID:     resource.AccountID,
			DeploymentKey: plan.Key,
			ResourceName:  name,
			Workspace:     plan.Workspace,
			Status:        string(status),
			CreatedAt:     plan.CreatedAt,
		}); err != nil {
			return DeploymentResult{}, err
		}
	}
	terminalEvent, err := NewDeploymentTerminalEvent(plan.Key, plan.Workspace, state.Generation, now, finalStatus, finalError)
	if err != nil {
		return DeploymentResult{}, err
	}
	// Terminal events are load-bearing: `praxis observe` exits only when it
	// reads one from the event store. Must persist, not best-effort.
	if err := EmitDeploymentCloudEvent(ctx, terminalEvent); err != nil {
		return DeploymentResult{}, err
	}

	return exec.result(plan.Key, finalStatus, finalError), nil
}

func mergeReadinessOutputs(outputs, readinessOutputs map[string]any) map[string]any {
	if len(readinessOutputs) == 0 {
		return outputs
	}
	merged := make(map[string]any, len(outputs)+len(readinessOutputs))
	maps.Copy(merged, outputs)
	maps.Copy(merged, readinessOutputs)
	return merged
}

func (w *DeploymentWorkflow) recordResourceReady(
	ctx restate.WorkflowContext,
	plan DeploymentPlan,
	generation int64,
	exec *executionState,
	resourceName string,
	resource PlanResource,
	outputs map[string]any,
) error {
	readyAt, err := currentTime(ctx)
	if err != nil {
		return err
	}
	conditions := readyConditions(exec.conditionsFor(resourceName), readyAt, "resource ready")
	exec.markReady(resourceName, outputs)
	exec.setConditions(resourceName, conditions)
	if err := updateDeploymentResource(ctx, plan.Key, ResourceUpdate{
		Name:       resourceName,
		Status:     types.DeploymentResourceReady,
		Outputs:    outputs,
		Conditions: conditions,
	}); err != nil {
		return err
	}
	readyEvent, err := NewResourceReadyEvent(plan.Key, plan.Workspace, generation, time.Time{}, resourceName, resource.Kind, outputs)
	if err != nil {
		return err
	}
	// resource.ready events are load-bearing: RollbackPlan is built exclusively
	// from them, so a silently dropped event would orphan this resource in every
	// future rollback.
	if err := EmitDeploymentCloudEvent(ctx, readyEvent); err != nil {
		return err
	}
	return upsertResourceIndex(ctx, ResourceIndexEntry{
		Kind:          resource.Kind,
		Key:           resource.Key,
		Account:       resource.Account,
		AccountID:     resource.AccountID,
		DeploymentKey: plan.Key,
		ResourceName:  resourceName,
		Workspace:     plan.Workspace,
		Status:        string(types.DeploymentResourceReady),
		CreatedAt:     plan.CreatedAt,
	})
}

func shouldAutoReplace(plan DeploymentPlan, err error) bool {
	return plan.AllowReplace && drivers.IsReplacementRequired(err)
}

func emitDeploymentFailureTerminal(ctx restate.Context, deploymentKey, workspace string, generation int64, occurredAt time.Time, message string) error {
	event, err := NewDeploymentTerminalEvent(deploymentKey, workspace, generation, occurredAt, types.DeploymentFailed, message)
	if err != nil {
		return err
	}
	return EmitDeploymentCloudEvent(ctx, event)
}

// cleanupPendingRemovals completes the provider action recorded by
// InitDeployment before releasing the prior generation's ownership claim. It
// is deliberately synchronous and ordered: dependencies are deleted after the
// resources that consume them, and every successful step is journaled.
func cleanupPendingRemovals(
	ctx restate.Context,
	providers *provider.Registry,
	deploymentKey string,
	state *DeploymentState,
	forceOrphan bool,
	forceDelete bool,
) error {
	if state == nil || len(state.PendingRemovals) == 0 {
		return nil
	}
	if providers == nil {
		return fmt.Errorf("provider registry is unavailable while removing omitted resources")
	}
	for i := range state.PendingRemovals {
		pending := state.PendingRemovals[i]
		resource := pending.Resource
		orphan := forceOrphan || pending.Orphan
		adapter, err := providers.Get(resource.Kind)
		if err != nil {
			return err
		}
		deleteTimeout, err := resolveDeleteTimeout(adapter, resource.Lifecycle)
		if err != nil {
			return fmt.Errorf("resolve removal timeout for %s: %w", resource.Name, err)
		}
		if orphan {
			timedOut, err := clearProviderStateWithTimeout(ctx, adapter, resource.Key, deleteTimeout)
			if err != nil || timedOut {
				message := fmt.Sprintf("clear orphaned resource state for %s", resource.Name)
				if timedOut {
					message += ": " + timeoutOutcomeMessage("removed resource state clear", deleteTimeout)
					emitPendingRemovalTimeout(ctx, deploymentKey, state, resource, deleteTimeout, "removed resource state clear", message)
				} else {
					message += fmt.Sprintf(": %v", err)
					emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
				}
				return fmt.Errorf("%s", message)
			}
		} else {
			if resource.Lifecycle != nil && resource.Lifecycle.PreventDestroy && !forceDelete {
				message := fmt.Sprintf("resource %s has lifecycle.preventDestroy enabled; refusing to remove or replace it", resource.Name)
				policyEvent, eventErr := NewPolicyPreventedDestroyEvent(deploymentKey, state.Workspace, state.Generation, time.Time{}, resource.Name, resource.Kind, "remove-missing")
				if eventErr == nil {
					EmitDeploymentCloudEventBestEffort(ctx, policyEvent)
				}
				emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
				return restate.TerminalError(fmt.Errorf("%s", message), 409)
			}
			if resource.Lifecycle != nil && resource.Lifecycle.PreventDestroy && forceDelete {
				overrideEvent, eventErr := NewForceDeleteOverrideEvent(deploymentKey, state.Workspace, state.Generation, time.Time{}, resource.Name, resource.Kind, "remove-missing")
				if eventErr == nil {
					EmitDeploymentCloudEventBestEffort(ctx, overrideEvent)
				}
			}
			invocation, err := adapter.Delete(ctx, resource.Key)
			if err != nil {
				message := fmt.Sprintf("dispatch delete for removed resource %s: %v", resource.Name, err)
				emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
				return fmt.Errorf("%s", message)
			}
			deadline := restate.After(ctx, deleteTimeout)
			first, waitErr := restate.WaitFirst(ctx, invocation.Future(), deadline)
			if waitErr != nil {
				message := fmt.Sprintf("wait to delete removed resource %s: %v", resource.Name, waitErr)
				emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
				return fmt.Errorf("%s", message)
			}
			if first == deadline {
				message := timeoutOutcomeMessage("removed resource delete", deleteTimeout)
				emitPendingRemovalTimeout(ctx, deploymentKey, state, resource, deleteTimeout, "removed resource delete", message)
				return fmt.Errorf("%s: %s", resource.Name, message)
			}
			if err := invocation.Done(); err != nil {
				message := fmt.Sprintf("delete removed resource %s: %v", resource.Name, err)
				emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
				return fmt.Errorf("%s", message)
			}
		}
		if err := completePendingRemoval(ctx, deploymentKey, pending); err != nil {
			return fmt.Errorf("complete removal of resource %s: %w", resource.Name, err)
		}
	}
	return nil
}

func clearProviderState(ctx restate.Context, adapter provider.Adapter, key string) error {
	_, err := restate.Object[restate.Void](ctx, adapter.ServiceName(), key, "ClearState").Request(restate.Void{})
	return err
}

func clearProviderStateWithTimeout(ctx restate.Context, adapter provider.Adapter, key string, timeout time.Duration) (bool, error) {
	future := restate.WithRequestType[restate.Void, restate.Void](
		restate.Object[restate.Void](ctx, adapter.ServiceName(), key, "ClearState"),
	).RequestFuture(restate.Void{})
	deadline := restate.After(ctx, timeout)
	first, err := restate.WaitFirst(ctx, future, deadline)
	if err != nil {
		return false, err
	}
	if first == deadline {
		return true, nil
	}
	_, err = future.Response()
	return false, err
}

func emitPendingRemovalFailure(ctx restate.Context, deploymentKey string, state *DeploymentState, resource ResourceState, message string) {
	event, err := NewResourceDeleteErrorEvent(deploymentKey, state.Workspace, state.Generation, time.Time{}, resource.Name, resource.Kind, message)
	if err == nil {
		EmitDeploymentCloudEventBestEffort(ctx, event)
	}
}

func emitPendingRemovalTimeout(ctx restate.Context, deploymentKey string, state *DeploymentState, resource ResourceState, timeout time.Duration, operation, message string) {
	emitPendingRemovalFailure(ctx, deploymentKey, state, resource, message)
	event, err := NewResourceTimeoutEvent(deploymentKey, state.Workspace, state.Generation, time.Time{}, resource.Name, resource.Kind, operation, timeout)
	if err == nil {
		EmitDeploymentCloudEventBestEffort(ctx, event)
	}
}

// recordApplyFailure handles a resource-level failure during the apply workflow.
// It marks the resource as Error in both execution state and DeploymentStateObj,
// emits a resource.error CloudEvent, and then computes the transitive set of
// dependent resources that must be skipped (because their dependency failed).
// Each skipped resource also gets a resource.skipped event.
func (w *DeploymentWorkflow) recordApplyFailure(
	ctx restate.WorkflowContext,
	deploymentKey string,
	workspace string,
	generation int64,
	exec *executionState,
	schedule *dag.Schedule,
	resourceName string,
	resourceKind string,
	errMsg string,
) error {
	now, err := currentTime(ctx)
	if err != nil {
		return err
	}
	conditions := failedConditions(exec.conditionsFor(resourceName), now, types.ReasonProvisionFailed, errMsg)
	exec.markFailed(resourceName, errMsg)
	exec.setConditions(resourceName, conditions)
	if err := updateDeploymentResource(ctx, deploymentKey, ResourceUpdate{
		Name:       resourceName,
		Status:     types.DeploymentResourceError,
		Error:      errMsg,
		Conditions: conditions,
	}); err != nil {
		return err
	}
	errorEvent, eventErr := NewResourceErrorEvent(deploymentKey, workspace, generation, time.Time{}, resourceName, resourceKind, types.DeploymentRunning, errMsg)
	if eventErr != nil {
		return eventErr
	}
	EmitDeploymentCloudEventBestEffort(ctx, errorEvent)

	skipped := exec.skipAffectedDependents(schedule, resourceName, fmt.Sprintf("skipped because dependency %s failed", resourceName))
	for _, name := range skipped {
		resource := exec.plan[name]
		skippedConditions := skippedConditions(exec.conditionsFor(name), now, exec.errors[name])
		exec.setConditions(name, skippedConditions)
		if err := updateDeploymentResource(ctx, deploymentKey, ResourceUpdate{
			Name:       name,
			Status:     types.DeploymentResourceSkipped,
			Error:      exec.errors[name],
			Conditions: skippedConditions,
		}); err != nil {
			return err
		}
		skippedEvent, eventErr := NewResourceSkippedEvent(deploymentKey, workspace, generation, time.Time{}, name, resource.Kind, types.DeploymentRunning, exec.errors[name])
		if eventErr != nil {
			return eventErr
		}
		EmitDeploymentCloudEventBestEffort(ctx, skippedEvent)
	}
	return nil
}
