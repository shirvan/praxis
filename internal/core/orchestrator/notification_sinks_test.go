package orchestrator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	restatetest "github.com/shirvan/praxis/internal/restatetest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/resolver"
)

type fakeSinkSecretResolver struct{}

func (fakeSinkSecretResolver) Resolve(_ restate.Context, rawSpecs map[string]json.RawMessage) (map[string]json.RawMessage, *resolver.SensitiveParams, error) {
	var payload struct {
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(rawSpecs["headers"], &payload); err != nil {
		return nil, nil, err
	}
	for key, value := range payload.Headers {
		if strings.HasPrefix(value, "ssm:///") {
			payload.Headers[key] = "Bearer resolved-secret"
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return map[string]json.RawMessage{"headers": encoded}, nil, nil
}

func TestSinkRouterDeliver_ResolvesSSMHeaders(t *testing.T) {
	previousFactory := newSinkHeaderResolver
	newSinkHeaderResolver = func(restate.Context, string) (sinkHeaderResolver, error) {
		return fakeSinkSecretResolver{}, nil
	}
	t.Cleanup(func() {
		newSinkHeaderResolver = previousFactory
	})

	absSchemaDir, err := filepath.Abs(filepath.Join("..", "..", "..", "schemas"))
	require.NoError(t, err)

	authorizationHeaders := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorizationHeaders <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	env := restatetest.Start(t,
		restate.Reflect(NewEventBus(absSchemaDir)),
		restate.Reflect(DeploymentEventStore{}),
		restate.Reflect(NewNotificationSinkConfig(absSchemaDir)),
		restate.Reflect(SinkRouter{}),
		restate.Reflect(SinkDeliveryOutbox{}),
	)
	client := env.Ingress()

	_, err = ingress.Object[NotificationSink, restate.Void](
		client,
		NotificationSinkConfigServiceName,
		NotificationSinkConfigGlobalKey,
		"Upsert",
	).Request(t.Context(), NotificationSink{
		Name: "secret-webhook",
		Type: SinkTypeWebhook,
		URL:  server.URL,
		Headers: map[string]string{
			"Authorization": "ssm:///praxis/test/token",
		},
	})
	require.NoError(t, err)

	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID("evt-1")
	event.SetSource("/praxis/default/test-deployment")
	event.SetType(EventTypeDeploymentStarted)
	event.SetTime(time.Now().UTC())
	event.SetExtension(EventExtensionDeployment, "test-deployment")
	event.SetExtension(EventExtensionWorkspace, "")
	event.SetExtension(EventExtensionGeneration, int64(1))
	event.SetExtension(EventExtensionCategory, EventCategoryLifecycle)
	event.SetExtension(EventExtensionSeverity, EventSeverityInfo)
	require.NoError(t, event.SetData(cloudevents.ApplicationJSON, map[string]any{"message": "started"}))

	_, err = ingress.Service[SequencedCloudEvent, restate.Void](
		client,
		SinkRouterServiceName,
		"Deliver",
	).Request(t.Context(), SequencedCloudEvent{Sequence: 1, Event: event})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case header := <-authorizationHeaders:
			return header == "Bearer resolved-secret"
		default:
			return false
		}
	}, 10*time.Second, 50*time.Millisecond)
}

func TestRedactSinkHeadersForRead(t *testing.T) {
	original := NotificationSink{Headers: map[string]string{
		"Authorization": "Bearer plaintext-token",
		"X-Secret":      "ssm:///praxis/sinks/token",
		"X-Embedded":    "Bearer ssm:///praxis/sinks/bearer",
	}}

	redacted := redactSinkHeadersForRead(original)

	assert.Equal(t, "<redacted>", redacted.Headers["Authorization"])
	assert.Equal(t, "ssm:///praxis/sinks/token", redacted.Headers["X-Secret"])
	assert.Equal(t, "<redacted>", redacted.Headers["X-Embedded"])
	assert.Equal(t, "Bearer plaintext-token", original.Headers["Authorization"], "redaction must not mutate stored config")
}

func TestSinkDeliveryOutbox_RetriesInOrderAndDeduplicates(t *testing.T) {
	absSchemaDir, err := filepath.Abs(filepath.Join("..", "..", "..", "schemas"))
	require.NoError(t, err)

	var (
		mu         sync.Mutex
		attempts   = make(map[string]int)
		acceptedID []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event cloudevents.Event
		if decodeErr := json.NewDecoder(r.Body).Decode(&event); decodeErr != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		attempts[event.ID()]++
		attempt := attempts[event.ID()]
		if event.ID() == "evt-1" && attempt == 1 {
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		acceptedID = append(acceptedID, event.ID())
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	env := restatetest.Start(t,
		restate.Reflect(NewEventBus(absSchemaDir)),
		restate.Reflect(DeploymentEventStore{}),
		restate.Reflect(NewNotificationSinkConfig(absSchemaDir)),
		restate.Reflect(SinkRouter{}),
		restate.Reflect(SinkDeliveryOutbox{}),
	)
	client := env.Ingress()

	_, err = ingress.Object[NotificationSink, restate.Void](
		client, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "Upsert",
	).Request(t.Context(), NotificationSink{
		Name: "ordered-webhook", Type: SinkTypeWebhook, URL: server.URL,
		Retry: RetryPolicy{MaxAttempts: 1, BackoffMs: 100},
	})
	require.NoError(t, err)

	first := testSinkRecord(t, "evt-1", 1)
	second := testSinkRecord(t, "evt-2", 2)
	for _, record := range []SequencedCloudEvent{first, second, second} {
		_, err = ingress.Service[SequencedCloudEvent, restate.Void](
			client, SinkRouterServiceName, "Deliver",
		).Request(t.Context(), record)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(acceptedID) == 2
	}, 15*time.Second, 50*time.Millisecond)
	mu.Lock()
	assert.Equal(t, []string{"evt-1", "evt-2"}, acceptedID)
	assert.Equal(t, map[string]int{"evt-1": 2, "evt-2": 1}, attempts)
	mu.Unlock()

	require.Eventually(t, func() bool {
		sink, getErr := ingress.Object[string, *NotificationSink](
			client, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "Get",
		).Request(t.Context(), "ordered-webhook")
		return getErr == nil && sink != nil && sink.DeliveredCount == 2 && sink.FailedCount == 1
	}, 10*time.Second, 50*time.Millisecond)
}

func TestSinkDeliveryOutbox_RecreatedSinkCancelsRemovedGeneration(t *testing.T) {
	absSchemaDir, err := filepath.Abs(filepath.Join("..", "..", "..", "schemas"))
	require.NoError(t, err)

	oldAttempts := make(chan struct{}, 8)
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldAttempts <- struct{}{}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(oldServer.Close)

	var (
		mu          sync.Mutex
		newAccepted []string
	)
	newServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event cloudevents.Event
		if decodeErr := json.NewDecoder(r.Body).Decode(&event); decodeErr != nil {
			http.Error(w, decodeErr.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		newAccepted = append(newAccepted, event.ID())
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(newServer.Close)

	env := restatetest.Start(t,
		restate.Reflect(NewEventBus(absSchemaDir)),
		restate.Reflect(DeploymentEventStore{}),
		restate.Reflect(NewNotificationSinkConfig(absSchemaDir)),
		restate.Reflect(SinkRouter{}),
		restate.Reflect(SinkDeliveryOutbox{}),
	)
	client := env.Ingress()
	upsert := func(url string) {
		_, upsertErr := ingress.Object[NotificationSink, restate.Void](
			client, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "Upsert",
		).Request(t.Context(), NotificationSink{
			Name: "replaceable-webhook", Type: SinkTypeWebhook, URL: url,
			Retry: RetryPolicy{MaxAttempts: 1, BackoffMs: 100},
		})
		require.NoError(t, upsertErr)
	}

	upsert(oldServer.URL)
	_, err = ingress.Service[SequencedCloudEvent, restate.Void](
		client, SinkRouterServiceName, "Deliver",
	).Request(t.Context(), testSinkRecord(t, "old-generation", 1))
	require.NoError(t, err)
	select {
	case <-oldAttempts:
	case <-time.After(10 * time.Second):
		t.Fatal("old sink did not receive its first attempt")
	}

	_, err = ingress.Object[string, restate.Void](
		client, NotificationSinkConfigServiceName, NotificationSinkConfigGlobalKey, "Remove",
	).Request(t.Context(), "replaceable-webhook")
	require.NoError(t, err)
	upsert(newServer.URL)
	_, err = ingress.Service[SequencedCloudEvent, restate.Void](
		client, SinkRouterServiceName, "Deliver",
	).Request(t.Context(), testSinkRecord(t, "new-generation", 2))
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(newAccepted) == 1
	}, 10*time.Second, 50*time.Millisecond)
	mu.Lock()
	assert.Equal(t, []string{"new-generation"}, newAccepted)
	mu.Unlock()
}

func testSinkRecord(t *testing.T, id string, sequence int64) SequencedCloudEvent {
	t.Helper()
	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID(id)
	event.SetSource("/praxis/default/outbox-deployment")
	event.SetType(EventTypeDeploymentStarted)
	event.SetTime(time.Now().UTC())
	event.SetExtension(EventExtensionDeployment, "outbox-deployment")
	event.SetExtension(EventExtensionWorkspace, "default")
	event.SetExtension(EventExtensionGeneration, int64(1))
	event.SetExtension(EventExtensionCategory, EventCategoryLifecycle)
	event.SetExtension(EventExtensionSeverity, EventSeverityInfo)
	require.NoError(t, event.SetData(cloudevents.ApplicationJSON, map[string]any{"message": id}))
	return SequencedCloudEvent{Sequence: sequence, Event: event}
}

func TestSinkRouter_RestateRPC(t *testing.T) {
	absSchemaDir, err := filepath.Abs(filepath.Join("..", "..", "..", "schemas"))
	require.NoError(t, err)

	received := make(chan string, 1)
	env := restatetest.Start(t,
		restate.Reflect(NewEventBus(absSchemaDir)),
		restate.Reflect(DeploymentEventStore{}),
		restate.Reflect(NewNotificationSinkConfig(absSchemaDir)),
		restate.Reflect(SinkRouter{}),
		restate.Reflect(SinkDeliveryOutbox{}),
		restate.Reflect(rpcSinkTarget{received: received}),
	)
	client := env.Ingress()

	// Register a restate_rpc sink
	_, err = ingress.Object[NotificationSink, restate.Void](
		client,
		NotificationSinkConfigServiceName,
		NotificationSinkConfigGlobalKey,
		"Upsert",
	).Request(t.Context(), NotificationSink{
		Name:    "test-rpc-sink",
		Type:    SinkTypeRestateRPC,
		Target:  "RPCSinkTarget",
		Handler: "Receive",
		Filter:  SinkFilter{},
	})
	require.NoError(t, err)

	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID("evt-rpc-1")
	event.SetSource("/praxis/default/test-deployment")
	event.SetType(EventTypeDeploymentStarted)
	event.SetTime(time.Now().UTC())
	event.SetExtension(EventExtensionDeployment, "test-deployment")
	event.SetExtension(EventExtensionWorkspace, "")
	event.SetExtension(EventExtensionGeneration, int64(1))
	event.SetExtension(EventExtensionCategory, EventCategoryLifecycle)
	event.SetExtension(EventExtensionSeverity, EventSeverityInfo)
	require.NoError(t, event.SetData(cloudevents.ApplicationJSON, map[string]any{"message": "rpc test"}))

	_, err = ingress.Service[SequencedCloudEvent, restate.Void](
		client,
		SinkRouterServiceName,
		"Deliver",
	).Request(t.Context(), SequencedCloudEvent{Sequence: 1, Event: event})
	require.NoError(t, err)
	select {
	case id := <-received:
		assert.Equal(t, "evt-rpc-1", id)
	case <-time.After(10 * time.Second):
		t.Fatal("Restate RPC sink did not acknowledge the event")
	}
}

// rpcSinkTarget is a minimal Restate service used as a target for restate_rpc sink tests.
type rpcSinkTarget struct {
	received chan string
}

func (rpcSinkTarget) ServiceName() string { return "RPCSinkTarget" }

func (r rpcSinkTarget) Receive(_ restate.Context, record SequencedCloudEvent) error {
	r.received <- record.Event.ID()
	return nil
}

func TestSummarizeSinkHealth_AggregatesMetrics(t *testing.T) {
	now := time.Now().UTC()
	entries := map[string]NotificationSink{
		"healthy-sink": {
			Name:           "healthy-sink",
			DeliveredCount: 100,
			FailedCount:    2,
			LastSuccessAt:  now.Add(-1 * time.Minute).Format(time.RFC3339),
		},
		"degraded-sink": {
			Name:                "degraded-sink",
			ConsecutiveFailures: 2,
			DeliveryState:       SinkDeliveryStateDegraded,
			DeliveredCount:      50,
			FailedCount:         10,
		},
		"open-sink": {
			Name:                "open-sink",
			ConsecutiveFailures: 5,
			DeliveryState:       SinkDeliveryStateOpen,
			CircuitOpenedAt:     now.Add(-1 * time.Minute).Format(time.RFC3339),
			CircuitOpenUntil:    now.Add(4 * time.Minute).Format(time.RFC3339),
			DeliveredCount:      30,
			FailedCount:         20,
		},
	}

	health := summarizeSinkHealth(entries, now)

	assert.Equal(t, 3, health.Total)
	assert.Equal(t, 1, health.Healthy)
	assert.Equal(t, 1, health.Degraded)
	assert.Equal(t, 1, health.Open)
	assert.Equal(t, int64(180), health.TotalDelivered)
	assert.Equal(t, int64(32), health.TotalFailed)
	require.Len(t, health.CircuitBreakers, 2)

	// Find the open and degraded entries (order depends on map iteration)
	var openCB, degradedCB SinkCircuitStatus
	for _, cb := range health.CircuitBreakers {
		if cb.State == SinkDeliveryStateOpen {
			openCB = cb
		} else {
			degradedCB = cb
		}
	}
	assert.Equal(t, "open-sink", openCB.Name)
	assert.Equal(t, 5, openCB.ConsecutiveFailures)
	assert.NotEmpty(t, openCB.OpenUntil)
	assert.Equal(t, "degraded-sink", degradedCB.Name)
	assert.Equal(t, 2, degradedCB.ConsecutiveFailures)
}

func TestSummarizeSinkHealth_EmptyEntries(t *testing.T) {
	health := summarizeSinkHealth(nil, time.Now().UTC())
	assert.Equal(t, 0, health.Total)
	assert.Equal(t, int64(0), health.TotalDelivered)
	assert.Equal(t, int64(0), health.TotalFailed)
	assert.Empty(t, health.CircuitBreakers)
}
