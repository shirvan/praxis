package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveDeployment_IgnoresHistoricalTerminalEventUntilCurrentStateIsTerminal(t *testing.T) {
	event := cloudevents.NewEvent()
	event.SetType(orchestrator.EventTypeDeploymentCompleted)
	event.SetSource("test")
	event.SetID("historical-complete")
	var details int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/DeploymentEventStore/app/ListSince":
			_ = json.NewEncoder(w).Encode([]orchestrator.SequencedCloudEvent{{Sequence: 1, Event: event}})
		case r.URL.Path == "/DeploymentStateObj/app/GetDetail":
			details++
			status := types.DeploymentRunning
			if details > 1 {
				status = types.DeploymentComplete
			}
			_ = json.NewEncoder(w).Encode(&types.DeploymentDetail{Key: "app", Generation: int64(details + 1), Status: status})
		default:
			t.Fatalf("unexpected request path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	var out bytes.Buffer
	renderer := newRendererWithWriters(false, &out, &bytes.Buffer{})
	err := observeDeployment(context.Background(), NewClient(srv.URL), "app", time.Millisecond, orchestrator.EventQuery{}, OutputTable, renderer, false)
	require.NoError(t, err)
	assert.Equal(t, 2, details, "historical completed event must not stop a running current operation")
	assert.Contains(t, out.String(), "Complete")
}

func TestObserveResource_FollowEmitsConditionChangesAtSameStatus(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		condition := types.Condition{Type: types.ConditionDriftFree, Status: types.ConditionTrue}
		if calls > 1 {
			condition.Status = types.ConditionFalse
		}
		_ = json.NewEncoder(w).Encode(&types.StatusResponse{Status: types.StatusReady, Mode: types.ModeManaged, Conditions: []types.Condition{condition}})
	}))
	defer srv.Close()

	var out bytes.Buffer
	renderer := newRendererWithWriters(false, &out, &bytes.Buffer{})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := observeResource(ctx, NewClient(srv.URL), "S3Bucket", "bucket", time.Millisecond, OutputTable, renderer, true)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, calls, 2, "follow should observe a condition change even when status remains Ready")
	assert.GreaterOrEqual(t, strings.Count(out.String(), "status=Ready"), 2, "condition changes should emit another status snapshot")
}
