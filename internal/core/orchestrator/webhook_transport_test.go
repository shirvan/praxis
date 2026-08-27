package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateWebhookEndpoint(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{
		"https://hooks.example.com/events",
		"http://localhost:8080/events",
		"http://127.0.0.1:8080/events",
	} {
		_, err := validateWebhookEndpoint(endpoint)
		assert.NoError(t, err, endpoint)
	}

	for _, endpoint := range []string{
		"http://hooks.example.com/events",
		"https://127.0.0.1/events",
		"https://10.0.0.1/events",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/events",
		"https://user:secret@hooks.example.com/events",
		"file:///etc/passwd",
	} {
		_, err := validateWebhookEndpoint(endpoint)
		assert.Error(t, err, endpoint)
	}
}

func TestIsPublicWebhookAddress(t *testing.T) {
	t.Parallel()

	assert.True(t, isPublicWebhookAddress(netip.MustParseAddr("8.8.8.8")))
	assert.True(t, isPublicWebhookAddress(netip.MustParseAddr("2606:4700:4700::1111")))
	for _, raw := range []string{
		"0.0.0.0",
		"10.0.0.1",
		"100.64.0.1",
		"127.0.0.1",
		"169.254.169.254",
		"::1",
		"fe80::1",
		"fc00::1",
	} {
		assert.False(t, isPublicWebhookAddress(netip.MustParseAddr(raw)), raw)
	}
}

func TestDeliverToSinkOnce_RefusesRedirectsAndDoesNotForwardHeaders(t *testing.T) {
	var targetRequests atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests.Add(1)
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer sink-secret", r.Header.Get("Authorization"))
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	event := cloudevents.NewEvent(cloudevents.VersionV1)
	event.SetID("redirect-test")
	event.SetSource("/praxis/system/test")
	event.SetType("dev.praxis.system.sink.test")
	event.SetTime(time.Now().UTC())

	err := deliverToSinkOnce(
		context.Background(),
		NotificationSink{Name: "redirecting", Type: SinkTypeWebhook, URL: redirect.URL},
		map[string]string{"Authorization": "Bearer sink-secret"},
		SequencedCloudEvent{Event: event},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected HTTP 307")
	assert.Zero(t, targetRequests.Load())
}
