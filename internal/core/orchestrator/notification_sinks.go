// notification_sinks.go implements the notification sink configuration and
// delivery subsystem.
//
// The subsystem has two Restate services:
//
//   - NotificationSinkConfig (Virtual Object, global key): stores registered
//     sinks, validates them against CUE schemas, tracks delivery health with a
//     circuit breaker, and exposes CRUD + health endpoints.
//
//   - SinkRouter (stateless Service): receives sequenced CloudEvents from the
//     EventBus and durably enqueues them for all matching sinks.
//
//   - SinkDeliveryOutbox (Virtual Object, keyed by sink + deployment): delivers
//     one stream in sequence and does not advance its cursor until the external
//     destination acknowledges the event.
//
// Sink types: webhook (HTTP POST with CloudEvent JSON body) and restate_rpc
// (acknowledged Restate service-to-service request, the extension hook for
// custom consumers).
//
// Circuit breaker: after 3 consecutive failures, a sink enters "open" state
// for 5 minutes. Outboxes pause durably during this window, then resume with
// the oldest unacknowledged event.
package orchestrator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ssm"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"

	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/core/cuevalidate"
	"github.com/shirvan/praxis/internal/core/resolver"
)

// NotificationSinkConfig is the Restate Virtual Object that stores and validates
// notification sink registrations. It uses a single global key so all sinks are
// managed atomically.
type NotificationSinkConfig struct {
	// schemaDir points to the CUE schema directory for sink validation.
	schemaDir string
}

// sinkDeliveryAttempt captures the result of a single delivery attempt inside
// a restate.Run block. The Error field is non-empty on failure.
type sinkDeliveryAttempt struct {
	Error string `json:"error,omitempty"`
}

// SinkDeliveryEnvelope is the durable handoff from the router to one keyed
// delivery stream. The sink configuration is deliberately looked up at
// delivery time so endpoint rotations can recover already-queued events.
type SinkDeliveryEnvelope struct {
	SinkName       string              `json:"sinkName"`
	SinkGeneration int64               `json:"sinkGeneration,omitempty"`
	Record         SequencedCloudEvent `json:"record"`
}

const sinkGenerationStateKey = "sink-generations"

// sinkHeaderResolver resolves SSM parameter references in sink headers.
type sinkHeaderResolver interface {
	Resolve(ctx restate.Context, rawSpecs map[string]json.RawMessage) (map[string]json.RawMessage, *resolver.SensitiveParams, error)
}

// sinkWorkspaceInfo carries workspace metadata needed to resolve the AWS
// account for SSM-backed sink headers.
type sinkWorkspaceInfo struct {
	Account string `json:"account"`
}

var newSinkHeaderResolver = func(ctx restate.Context, accountAlias string) (sinkHeaderResolver, error) {
	awsCfg, err := authservice.NewAuthClient().GetCredentials(ctx, accountAlias)
	if err != nil {
		return nil, err
	}
	return resolver.NewRestateSSMResolver(resolver.NewSSMResolver(ssm.NewFromConfig(awsCfg))), nil
}

// Circuit breaker constants.
const (
	// sinkCircuitBreakerThreshold is the number of consecutive failures before
	// the circuit opens.
	sinkCircuitBreakerThreshold = 3
	// sinkCircuitOpenDuration is how long the circuit stays open before
	// allowing delivery attempts again.
	sinkCircuitOpenDuration = 5 * time.Minute
)

// NewNotificationSinkConfig constructs the sink config object.
func NewNotificationSinkConfig(schemaDir string) *NotificationSinkConfig {
	return &NotificationSinkConfig{schemaDir: schemaDir}
}

// ServiceName returns the Restate service name for the sink config object.
func (*NotificationSinkConfig) ServiceName() string {
	return NotificationSinkConfigServiceName
}

// Upsert validates and stores a notification sink. CUE schema validation
// ensures the sink meets structural requirements. On update, runtime health
// fields (delivery counts, circuit breaker state) are preserved from the
// existing entry.
func (n *NotificationSinkConfig) Upsert(ctx restate.ObjectContext, sink NotificationSink) error {
	var normalized NotificationSink
	if err := cuevalidate.DecodeFile(n.schemaDir, "notifications/sink.cue", "#NotificationSink", sinkValidationInput(sink), &normalized); err != nil {
		return restate.TerminalError(fmt.Errorf("invalid sink config: %w", err), 400)
	}
	if normalized.Type == SinkTypeWebhook {
		if _, err := validateWebhookEndpoint(normalized.URL); err != nil {
			return restate.TerminalError(fmt.Errorf("invalid sink config: %w", err), 400)
		}
	}
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return err
	}
	if entries == nil {
		entries = make(map[string]NotificationSink)
	}
	generations, err := restate.Get[map[string]int64](ctx, sinkGenerationStateKey)
	if err != nil {
		return err
	}
	if generations == nil {
		generations = make(map[string]int64)
	}
	normalized.Retry = normalizeRetryPolicy(normalized.Retry)
	if existing, ok := entries[normalized.Name]; ok {
		preserveSinkRuntime(&normalized, existing)
		if normalized.Generation <= 0 {
			normalized.Generation = max(generations[normalized.Name], int64(1))
			generations[normalized.Name] = normalized.Generation
			restate.Set(ctx, sinkGenerationStateKey, generations)
		}
	} else {
		normalized.Generation = generations[normalized.Name] + 1
		if normalized.Generation <= 0 {
			normalized.Generation = 1
		}
		generations[normalized.Name] = normalized.Generation
		restate.Set(ctx, sinkGenerationStateKey, generations)
	}
	if strings.TrimSpace(normalized.DeliveryState) == "" {
		normalized.DeliveryState = SinkDeliveryStateHealthy
	}
	entries[normalized.Name] = normalized
	restate.Set(ctx, "entries", entries)
	event, eventErr := NewSystemSinkRegisteredEvent(normalized.Name, normalized.Type, time.Time{})
	if eventErr != nil {
		return eventErr
	}
	return EmitCloudEvent(ctx, event)
}

func sinkValidationInput(sink NotificationSink) map[string]any {
	input := map[string]any{
		"name": sink.Name,
		"type": sink.Type,
	}
	if strings.TrimSpace(sink.URL) != "" {
		input["url"] = sink.URL
	}
	if strings.TrimSpace(sink.Target) != "" {
		input["target"] = sink.Target
	}
	if strings.TrimSpace(sink.Handler) != "" {
		input["handler"] = sink.Handler
	}
	if len(sink.Headers) > 0 {
		input["headers"] = sink.Headers
	}
	if sink.Retry.MaxAttempts > 0 || sink.Retry.BackoffMs > 0 {
		input["retry"] = sink.Retry
	}
	if hasSinkFilter(sink.Filter) {
		input["filter"] = sink.Filter
	}
	return input
}

func hasSinkFilter(filter SinkFilter) bool {
	return len(filter.Types) > 0 ||
		len(filter.Categories) > 0 ||
		len(filter.Severities) > 0 ||
		len(filter.Workspaces) > 0 ||
		len(filter.Deployments) > 0
}

// Remove deletes a notification sink by name. Emits a sink.removed system event.
func (*NotificationSinkConfig) Remove(ctx restate.ObjectContext, name string) error {
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return err
	}
	if entries == nil {
		return nil
	}
	if _, ok := entries[name]; !ok {
		return nil
	}
	delete(entries, name)
	restate.Set(ctx, "entries", entries)
	event, eventErr := NewSystemSinkRemovedEvent(name, time.Time{})
	if eventErr != nil {
		return eventErr
	}
	return EmitCloudEvent(ctx, event)
}

// Get returns a single sink by name with plaintext header values redacted.
func (*NotificationSinkConfig) Get(ctx restate.ObjectSharedContext, name string) (*NotificationSink, error) {
	sink, err := getStoredSink(ctx, name)
	if err != nil || sink == nil {
		return sink, err
	}
	redacted := redactSinkHeadersForRead(*sink)
	return &redacted, nil
}

// GetForDelivery returns the stored sink including header values. The
// production binding keeps this handler ingress-private for router/outbox use.
func (*NotificationSinkConfig) GetForDelivery(ctx restate.ObjectSharedContext, name string) (*NotificationSink, error) {
	return getStoredSink(ctx, name)
}

func getStoredSink(ctx restate.ObjectSharedContext, name string) (*NotificationSink, error) {
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return nil, err
	}
	if entries == nil {
		return nil, nil
	}
	sink, ok := entries[name]
	if !ok {
		return nil, nil
	}
	return &sink, nil
}

// List returns all sinks in deterministic order with plaintext header values
// redacted. SSM references remain visible because they are secret pointers.
func (*NotificationSinkConfig) List(ctx restate.ObjectSharedContext) ([]NotificationSink, error) {
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return nil, err
	}
	result := stableSinkList(entries)
	for i := range result {
		result[i] = redactSinkHeadersForRead(result[i])
	}
	return result, nil
}

// ListForDelivery returns complete sink configurations to the internal router.
func (*NotificationSinkConfig) ListForDelivery(ctx restate.ObjectSharedContext) ([]NotificationSink, error) {
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return nil, err
	}
	return stableSinkList(entries), nil
}

func redactSinkHeadersForRead(sink NotificationSink) NotificationSink {
	if len(sink.Headers) == 0 {
		return sink
	}
	redacted := make(map[string]string, len(sink.Headers))
	for key, value := range sink.Headers {
		if strings.HasPrefix(strings.TrimSpace(value), "ssm:///") {
			redacted[key] = value
		} else {
			redacted[key] = "<redacted>"
		}
	}
	sink.Headers = redacted
	return sink
}

// UpdateDeliveryState records a delivery success or failure for a named sink,
// updating delivery counters and circuit breaker state. On failure, if
// consecutive failures reach the threshold, the circuit opens for a cooldown.
func (*NotificationSinkConfig) UpdateDeliveryState(ctx restate.ObjectContext, update SinkDeliveryUpdate) error {
	if strings.TrimSpace(update.Name) == "" {
		return restate.TerminalError(fmt.Errorf("sink name is required"), 400)
	}
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return err
	}
	if entries == nil {
		return nil
	}
	sink, ok := entries[update.Name]
	if !ok {
		return nil
	}
	if update.Generation != sink.Generation {
		// A delivery from a removed registration must not mutate the health of a
		// later sink that happens to reuse the same name.
		return nil
	}
	occurredAt := strings.TrimSpace(update.OccurredAt)
	if update.Succeeded {
		sink.DeliveredCount++
		sink.ConsecutiveFailures = 0
		sink.LastSuccessAt = occurredAt
		sink.LastError = ""
		sink.DeliveryState = SinkDeliveryStateHealthy
		sink.CircuitOpenedAt = ""
		sink.CircuitOpenUntil = ""
	} else {
		sink.FailedCount++
		sink.ConsecutiveFailures++
		sink.LastFailureAt = occurredAt
		sink.LastError = strings.TrimSpace(update.Error)
		if sink.ConsecutiveFailures >= sinkCircuitBreakerThreshold {
			sink.DeliveryState = SinkDeliveryStateOpen
			sink.CircuitOpenedAt = occurredAt
			duration := sinkCircuitOpenDuration
			if sink.CircuitOpenDurationSec > 0 {
				duration = time.Duration(sink.CircuitOpenDurationSec) * time.Second
			}
			if openedAt, parseErr := time.Parse(time.RFC3339, occurredAt); parseErr == nil {
				sink.CircuitOpenUntil = openedAt.Add(duration).UTC().Format(time.RFC3339)
			}
		} else {
			sink.DeliveryState = SinkDeliveryStateDegraded
			sink.CircuitOpenedAt = ""
			sink.CircuitOpenUntil = ""
		}
	}
	entries[update.Name] = sink
	restate.Set(ctx, "entries", entries)
	return nil
}

// Health returns aggregate health stats across all registered sinks.
func (*NotificationSinkConfig) Health(ctx restate.ObjectSharedContext) (NotificationSinkHealth, error) {
	entries, err := restate.Get[map[string]NotificationSink](ctx, "entries")
	if err != nil {
		return NotificationSinkHealth{}, err
	}
	return summarizeSinkHealth(entries, time.Now().UTC()), nil
}

// SinkRouter is a stateless Restate Service that routes CloudEvents to durable
// per-sink, per-deployment outboxes. EventBus invokes it synchronously from its
// globally serialized stream, preserving enqueue order without blocking on an
// external endpoint.
type SinkRouter struct{}

// ServiceName returns the Restate service name for the sink router.
func (SinkRouter) ServiceName() string {
	return SinkRouterServiceName
}

// Deliver durably enqueues a single event for every currently matching sink.
// Circuit state is handled by the outbox so an open circuit pauses delivery
// instead of dropping the event.
func (SinkRouter) Deliver(ctx restate.Context, record SequencedCloudEvent) error {
	sinks, err := restate.Object[[]NotificationSink](ctx, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "ListForDelivery").Request(restate.Void{})
	if err != nil {
		return err
	}
	deploymentKey := strings.TrimSpace(eventStringExtension(record.Event, EventExtensionDeployment))
	if deploymentKey == "" {
		return restate.TerminalError(fmt.Errorf("sink delivery event is missing deployment extension"), 400)
	}
	for i := range sinks {
		if !sinkMatchesEvent(sinks[i].Filter, record.Event) {
			continue
		}
		key, keyErr := sinkDeliveryOutboxKey(sinks[i].Name, deploymentKey)
		if keyErr != nil {
			return restate.TerminalError(keyErr, 400)
		}
		restate.ObjectSend(ctx, SinkDeliveryOutboxServiceName, key, "Deliver").Send(SinkDeliveryEnvelope{
			SinkName:       sinks[i].Name,
			SinkGeneration: sinks[i].Generation,
			Record:         record,
		})
	}
	return nil
}

// SinkDeliveryOutbox is a Virtual Object whose key identifies exactly one
// sink/deployment stream. Object serialization supplies ordering; the durable
// cursor supplies deduplication after acknowledgement.
type SinkDeliveryOutbox struct{}

// ServiceName returns the Restate service name for durable sink delivery.
func (SinkDeliveryOutbox) ServiceName() string { return SinkDeliveryOutboxServiceName }

// Deliver retries one event until it is acknowledged or the sink is removed.
// Later events for the same sink/deployment remain queued behind this handler.
func (SinkDeliveryOutbox) Deliver(ctx restate.ObjectContext, envelope SinkDeliveryEnvelope) error {
	deploymentKey := strings.TrimSpace(eventStringExtension(envelope.Record.Event, EventExtensionDeployment))
	expectedKey, err := sinkDeliveryOutboxKey(envelope.SinkName, deploymentKey)
	if err != nil {
		return restate.TerminalError(err, 400)
	}
	if restate.Key(ctx) != expectedKey {
		return restate.TerminalError(fmt.Errorf("sink delivery key does not match envelope"), 400)
	}
	if envelope.Record.Sequence <= 0 {
		return restate.TerminalError(fmt.Errorf("sink delivery sequence must be positive"), 400)
	}
	lastDelivered, err := restate.Get[int64](ctx, "last-delivered-sequence")
	if err != nil {
		return err
	}
	if envelope.Record.Sequence <= lastDelivered {
		return nil
	}

	for {
		sink, getErr := getNotificationSink(ctx, envelope.SinkName)
		if getErr != nil {
			return getErr
		}
		if sink == nil {
			// Removing a sink explicitly cancels its queued deliveries. Advance the
			// cursor so recreating the same name cannot resurrect an old event.
			setSinkDeliveryCursor(ctx, envelope.Record.Sequence)
			return nil
		}
		if sink.Generation != envelope.SinkGeneration {
			// Removal followed by recreation creates a new generation. Old queued
			// work belongs to the removed registration and is explicitly cancelled.
			setSinkDeliveryCursor(ctx, envelope.Record.Sequence)
			return nil
		}

		now, nowErr := currentTime(ctx)
		if nowErr != nil {
			return nowErr
		}
		if delay := sinkCircuitDelay(*sink, now); delay > 0 {
			if sleepErr := restate.Sleep(ctx, delay); sleepErr != nil {
				return sleepErr
			}
			continue
		}

		if deliveryErr := deliverToSink(ctx, *sink, envelope.Record); deliveryErr == nil {
			setSinkDeliveryCursor(ctx, envelope.Record.Sequence)
			return nil
		} else {
			log.Printf("[sink-outbox] delivery failed for sink %q (event %s seq %d): %v", envelope.SinkName, envelope.Record.Event.Type(), envelope.Record.Sequence, deliveryErr)
		}

		// UpdateDeliveryState may have opened the shared circuit. Refresh it so
		// this invocation durably sleeps through the full cooldown; otherwise
		// use the configured retry delay before beginning a new attempt cycle.
		refreshed, refreshErr := getNotificationSink(ctx, envelope.SinkName)
		if refreshErr != nil {
			return refreshErr
		}
		if refreshed == nil {
			setSinkDeliveryCursor(ctx, envelope.Record.Sequence)
			return nil
		}
		now, nowErr = currentTime(ctx)
		if nowErr != nil {
			return nowErr
		}
		delay := sinkCircuitDelay(*refreshed, now)
		if delay <= 0 {
			delay = time.Duration(normalizeRetryPolicy(refreshed.Retry).BackoffMs) * time.Millisecond
		}
		if sleepErr := restate.Sleep(ctx, delay); sleepErr != nil {
			return sleepErr
		}
	}
}

func sinkDeliveryOutboxKey(sinkName, deploymentKey string) (string, error) {
	sinkName = strings.TrimSpace(sinkName)
	deploymentKey = strings.TrimSpace(deploymentKey)
	if sinkName == "" || deploymentKey == "" {
		return "", fmt.Errorf("sink name and deployment key are required")
	}
	return sinkName + "~" + base64.RawURLEncoding.EncodeToString([]byte(deploymentKey)), nil
}

func getNotificationSink(ctx restate.Context, name string) (*NotificationSink, error) {
	return restate.WithRequestType[string, *NotificationSink](
		restate.Object[*NotificationSink](ctx, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "GetForDelivery"),
	).Request(name)
}

func setSinkDeliveryCursor(ctx restate.ObjectContext, sequence int64) {
	if sequence > 0 {
		restate.Set(ctx, "last-delivered-sequence", sequence)
	}
}

func sinkCircuitDelay(sink NotificationSink, now time.Time) time.Duration {
	if strings.TrimSpace(sink.CircuitOpenUntil) == "" {
		return 0
	}
	openUntil, err := time.Parse(time.RFC3339, sink.CircuitOpenUntil)
	if err != nil || !openUntil.After(now) {
		return 0
	}
	return openUntil.Sub(now)
}

// Test sends a synthetic test event to a named sink to verify connectivity.
// Returns an error if the sink's circuit is open or delivery fails.
func (SinkRouter) Test(ctx restate.Context, sinkName string) error {
	sink, err := restate.WithRequestType[string, *NotificationSink](
		restate.Object[*NotificationSink](ctx, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "GetForDelivery"),
	).Request(sinkName)
	if err != nil {
		return err
	}
	if sink == nil {
		return restate.TerminalError(fmt.Errorf("sink %q not found", sinkName), 404)
	}
	now, err := currentTime(ctx)
	if err != nil {
		return err
	}
	if sinkCircuitOpen(*sink, now) {
		until := sink.CircuitOpenUntil
		if until == "" {
			until = "the current cooldown window ends"
		}
		return restate.TerminalError(fmt.Errorf("sink %q circuit is open until %s", sinkName, until), 409)
	}
	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID(fmt.Sprintf("test-%d", now.UnixNano()))
	event.SetSource("/praxis/system/test")
	event.SetType("dev.praxis.system.sink.test")
	event.SetTime(now)
	event.SetExtension(EventExtensionDeployment, "test-deployment")
	event.SetExtension(EventExtensionWorkspace, "test")
	event.SetExtension(EventExtensionGeneration, int64(0))
	event.SetExtension(EventExtensionCategory, EventCategorySystem)
	event.SetExtension(EventExtensionSeverity, EventSeverityInfo)
	if err := event.SetData(cloudevents.ApplicationJSON, map[string]any{
		"message": "notification sink test event",
	}); err != nil {
		return err
	}
	if err := deliverToSink(ctx, *sink, SequencedCloudEvent{Event: event}); err != nil {
		return restate.TerminalError(err, 502)
	}
	return nil
}

// deliverToSink dispatches a single event to one sink with retry logic.
// For restate_rpc sinks, delivery is an acknowledged service-to-service call.
// For HTTP-based sinks, deliverWithRetry handles retries and backoff.
// On success or failure, the sink's delivery state is updated.
func deliverToSink(ctx restate.Context, sink NotificationSink, record SequencedCloudEvent) error {
	// Restate-RPC delivery waits for the consumer handler to acknowledge the
	// event. This keeps the outbox cursor and per-deployment ordering tied to
	// completed handling rather than merely accepted invocation enqueue.
	if sink.Type == SinkTypeRestateRPC && sink.Target != "" && sink.Handler != "" {
		if _, err := restate.Service[restate.Void](ctx, sink.Target, sink.Handler).Request(record); err != nil {
			return err
		}
		now, nowErr := currentTime(ctx)
		if nowErr == nil {
			_ = recordSinkDeliveryState(ctx, SinkDeliveryUpdate{
				Name:       sink.Name,
				Generation: sink.Generation,
				Succeeded:  true,
				OccurredAt: now.UTC().Format(time.RFC3339),
			})
		}
		return nil
	}
	err := deliverWithRetry(ctx, sink, record)
	now, nowErr := currentTime(ctx)
	if err == nil {
		if nowErr == nil {
			_ = recordSinkDeliveryState(ctx, SinkDeliveryUpdate{
				Name:       sink.Name,
				Generation: sink.Generation,
				Succeeded:  true,
				OccurredAt: now.UTC().Format(time.RFC3339),
			})
		}
		return nil
	}
	if nowErr == nil {
		_ = recordSinkDeliveryState(ctx, SinkDeliveryUpdate{
			Name:       sink.Name,
			Generation: sink.Generation,
			Succeeded:  false,
			OccurredAt: now.UTC().Format(time.RFC3339),
			Error:      err.Error(),
		})
	}
	if nowErr == nil {
		if event, eventErr := NewSystemSinkDeliveryFailedEvent(sink.Name, sink.Type, record, err, now); eventErr == nil {
			_ = EmitCloudEvent(ctx, event)
		}
	}
	return err
}

// deliverWithRetry attempts to deliver an event up to MaxAttempts times with
// linear backoff. Each attempt is wrapped in restate.Run so the result is
// durably journaled—on replay, successful attempts are not re-executed.
func deliverWithRetry(ctx restate.Context, sink NotificationSink, record SequencedCloudEvent) error {
	headers, err := resolveSinkHeaders(ctx, sink, eventStringExtension(record.Event, EventExtensionWorkspace))
	if err != nil {
		return err
	}
	policy := normalizeRetryPolicy(sink.Retry)
	var lastErr error
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		result, err := restate.Run(ctx, func(runCtx restate.RunContext) (sinkDeliveryAttempt, error) {
			if deliveryErr := deliverToSinkOnce(runCtx, sink, headers, record); deliveryErr != nil {
				return sinkDeliveryAttempt{Error: deliveryErr.Error()}, nil
			}
			return sinkDeliveryAttempt{}, nil
		})
		if err != nil {
			return err
		}
		if result.Error == "" {
			return nil
		}
		lastErr = errors.New(result.Error)
		if attempt == policy.MaxAttempts {
			break
		}
		if err := restate.Sleep(ctx, time.Duration(policy.BackoffMs*attempt)*time.Millisecond); err != nil {
			return err
		}
	}
	return lastErr
}

// preserveSinkRuntime copies runtime health fields from an existing sink entry
// to a newly validated one, so that config updates don't reset delivery stats.
func preserveSinkRuntime(target *NotificationSink, existing NotificationSink) {
	target.Generation = existing.Generation
	target.LastError = existing.LastError
	target.LastSuccessAt = existing.LastSuccessAt
	target.LastFailureAt = existing.LastFailureAt
	target.ConsecutiveFailures = existing.ConsecutiveFailures
	target.DeliveredCount = existing.DeliveredCount
	target.FailedCount = existing.FailedCount
	target.DeliveryState = existing.DeliveryState
	target.CircuitOpenedAt = existing.CircuitOpenedAt
	target.CircuitOpenUntil = existing.CircuitOpenUntil
}

// recordSinkDeliveryState persists a delivery outcome to the NotificationSinkConfig
// virtual object, updating delivery counters and circuit breaker state.
func recordSinkDeliveryState(ctx restate.Context, update SinkDeliveryUpdate) error {
	_, err := restate.WithRequestType[SinkDeliveryUpdate, restate.Void](
		restate.Object[restate.Void](ctx, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "UpdateDeliveryState"),
	).Request(update)
	return err
}

// sinkCircuitOpen checks whether a sink's circuit breaker is currently open
// (delivery attempts should be skipped).
func sinkCircuitOpen(sink NotificationSink, now time.Time) bool {
	if strings.TrimSpace(sink.CircuitOpenUntil) == "" {
		return false
	}
	openUntil, err := time.Parse(time.RFC3339, sink.CircuitOpenUntil)
	if err != nil {
		return false
	}
	return openUntil.After(now)
}

// summarizeSinkHealth builds aggregate health stats for the Health endpoint.
func summarizeSinkHealth(entries map[string]NotificationSink, now time.Time) NotificationSinkHealth {
	health := NotificationSinkHealth{Total: len(entries)}
	stable := stableSinkList(entries)
	for i := range stable {
		health.TotalDelivered += stable[i].DeliveredCount
		health.TotalFailed += stable[i].FailedCount
		switch {
		case sinkCircuitOpen(stable[i], now):
			health.Open++
			health.CircuitBreakers = append(health.CircuitBreakers, SinkCircuitStatus{
				Name:                stable[i].Name,
				State:               SinkDeliveryStateOpen,
				ConsecutiveFailures: stable[i].ConsecutiveFailures,
				OpenUntil:           stable[i].CircuitOpenUntil,
			})
		case stable[i].ConsecutiveFailures > 0 || stable[i].DeliveryState == SinkDeliveryStateDegraded:
			health.Degraded++
			health.CircuitBreakers = append(health.CircuitBreakers, SinkCircuitStatus{
				Name:                stable[i].Name,
				State:               SinkDeliveryStateDegraded,
				ConsecutiveFailures: stable[i].ConsecutiveFailures,
			})
		default:
			health.Healthy++
		}
		last := latestSinkActivity(stable[i])
		if last != "" && last > health.LastDeliveryAt {
			health.LastDeliveryAt = last
		}
	}
	return health
}

func latestSinkActivity(sink NotificationSink) string {
	if sink.LastSuccessAt > sink.LastFailureAt {
		return sink.LastSuccessAt
	}
	return sink.LastFailureAt
}

// resolveSinkHeaders resolves SSM parameter references (ssm:///) in sink header
// values. If no headers contain SSM references, the raw headers are returned
// unchanged. Otherwise, the workspace's AWS account is used to build an SSM
// client for secret resolution.
func resolveSinkHeaders(ctx restate.Context, sink NotificationSink, workspaceName string) (map[string]string, error) {
	if len(sink.Headers) == 0 {
		return nil, nil
	}
	needsResolution := false
	for _, value := range sink.Headers {
		if strings.HasPrefix(strings.TrimSpace(value), "ssm:///") {
			needsResolution = true
			break
		}
	}
	if !needsResolution {
		return sink.Headers, nil
	}

	accountAlias := "default"
	workspaceName = strings.TrimSpace(workspaceName)
	if workspaceName != "" && workspaceName != "system" && workspaceName != "test" {
		info, err := restate.Object[sinkWorkspaceInfo](ctx, workspaceServiceName, workspaceName, "Get").Request(restate.Void{})
		switch {
		case err == nil:
			if strings.TrimSpace(info.Account) != "" {
				accountAlias = info.Account
			}
		case restate.ErrorCode(err) == 404:
			// Workspace was never explicitly configured (e.g. the implicit
			// "default" workspace) — fall back to the default account rather
			// than failing every delivery for this sink.
		default:
			return nil, fmt.Errorf("resolve workspace %q for sink header secrets: %w", workspaceName, err)
		}
	}

	resolverInstance, err := newSinkHeaderResolver(ctx, accountAlias)
	if err != nil {
		return nil, fmt.Errorf("resolve sink header secrets with account %q: %w", accountAlias, err)
	}
	raw, err := json.Marshal(map[string]any{"headers": sink.Headers})
	if err != nil {
		return nil, fmt.Errorf("marshal sink headers for secret resolution: %w", err)
	}
	resolved, _, err := resolverInstance.Resolve(ctx, map[string]json.RawMessage{"headers": raw})
	if err != nil {
		return nil, fmt.Errorf("resolve sink header secrets: %w", err)
	}
	var decoded struct {
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(resolved["headers"], &decoded); err != nil {
		return nil, fmt.Errorf("decode resolved sink headers: %w", err)
	}
	return decoded.Headers, nil
}

// deliverToSinkOnce performs a single delivery attempt to a webhook sink:
// an HTTP POST with the CloudEvent serialized as a JSON body.
func deliverToSinkOnce(ctx context.Context, sink NotificationSink, headers map[string]string, record SequencedCloudEvent) error {
	payload, err := json.Marshal(record.Event)
	if err != nil {
		return fmt.Errorf("marshal event for sink %q: %w", sink.Name, err)
	}

	switch sink.Type {
	case SinkTypeWebhook:
		client, err := newWebhookHTTPClient(sink.URL)
		if err != nil {
			return fmt.Errorf("deliver sink %q: %w", sink.Name, err)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, sink.URL, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("deliver sink %q: build request: %w", sink.Name, err)
		}
		request.Header.Set("Content-Type", "application/json")
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		resp, err := client.Do(request)
		if err != nil {
			return fmt.Errorf("deliver sink %q: %w", sink.Name, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("deliver sink %q: unexpected HTTP %d", sink.Name, resp.StatusCode)
		}
		return nil
	default:
		return fmt.Errorf("unsupported sink type %q", sink.Type)
	}
}
