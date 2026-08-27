// Package eventing defines the event contracts shared between Praxis driver
// services and the central event bridge. These types flow over Restate RPC
// and must remain JSON-serializable.
//
// The event flow is:
//
//	Driver (Reconcile detects drift)
//	  → ReportDriftEvent() sends a one-way message to ResourceEventBridge
//	    → ResourceEventBridge fans out to notification sinks (webhooks)
//
// ResourceEventOwner is a separate concern: it tracks which deployment/stream
// owns a given resource key, so the event bridge can enrich events with
// deployment context before routing them.
package eventing

import (
	"encoding/base64"
	"fmt"
	"strings"
)

const (
	// ResourceEventOwnerServiceName is the Restate Virtual Object name for the
	// service that tracks resource → deployment ownership. Keyed by a collision-
	// free encoding of resource kind and account-scoped driver key.
	ResourceEventOwnerServiceName = "ResourceEventOwner"

	// ResourceEventBridgeServiceName is the Restate service that receives drift
	// reports and fans them out to registered notification sinks.
	ResourceEventBridgeServiceName = "ResourceEventBridge"

	// DriftEventDetected indicates the driver's Reconcile handler found that
	// the observed cloud state differs from the desired spec. In Managed mode
	// this is followed by a correction attempt; in Observed mode, it is
	// report-only.
	DriftEventDetected = "detected"

	// DriftEventCorrected indicates the driver successfully re-applied the
	// desired spec to bring the resource back into compliance. Only emitted
	// in Managed mode.
	DriftEventCorrected = "corrected"

	// DriftEventExternalDelete indicates the driver discovered that the
	// cloud resource was deleted outside of Praxis (e.g., manual console
	// action or another IaC tool). The resource status transitions to Error.
	DriftEventExternalDelete = "external_delete"
)

// ResourceEventOwner links a driver-level resource key back to its owning
// deployment stream, workspace, and template-local name. The event bridge
// stores one of these per resource key so it can enrich drift events with
// deployment context before routing to notification sinks.
type ResourceEventOwner struct {
	// ResourceKey is the account-scoped Restate Virtual Object key for the
	// driver instance (e.g., "123456789012~us-east-1~my-bucket").
	ResourceKey string `json:"resourceKey,omitempty"`

	// StreamKey is the deployment stream identifier that owns this resource.
	// Used to correlate events back to a specific deployment.
	StreamKey string `json:"streamKey"`

	// Workspace is the isolation namespace the resource belongs to.
	Workspace string `json:"workspace,omitempty"`

	// Generation is the monotonically increasing version counter from the
	// driver's state, used to detect stale ownership records.
	Generation int64 `json:"generation,omitempty"`

	// ResourceName is the template-local name (e.g., "webBucket").
	ResourceName string `json:"resourceName"`

	// ResourceKind is the driver type (e.g., "S3Bucket", "SecurityGroup").
	ResourceKind string `json:"resourceKind"`
}

// ResourceOwnerClaimResult records the previous value replaced by a successful
// claim. Callers use it to restore already-acquired claims if a later resource
// in the same deployment plan conflicts.
type ResourceOwnerClaimResult struct {
	Changed  bool                `json:"changed"`
	Previous *ResourceEventOwner `json:"previous,omitempty"`
}

// ResourceOwnerRestoreRequest conditionally restores a claim's previous value.
// Expected must still own the identity; this prevents rollback from clearing a
// claim that has since been transferred.
type ResourceOwnerRestoreRequest struct {
	Expected ResourceEventOwner  `json:"expected"`
	Previous *ResourceEventOwner `json:"previous,omitempty"`
}

// ResourceOwnerTransferRequest atomically changes the logical owner of one
// resource identity. The resource kind and key must remain unchanged.
type ResourceOwnerTransferRequest struct {
	From ResourceEventOwner `json:"from"`
	To   ResourceEventOwner `json:"to"`
}

// ResourceIdentityKey returns the Restate key for the ownership object. The
// driver key is base64url encoded because custom keys may themselves contain
// the canonical '~' separator.
func ResourceIdentityKey(resourceKind, resourceKey string) (string, error) {
	resourceKind = strings.TrimSpace(resourceKind)
	resourceKey = strings.TrimSpace(resourceKey)
	if resourceKind == "" {
		return "", fmt.Errorf("resource kind is required")
	}
	if strings.Contains(resourceKind, "~") {
		return "", fmt.Errorf("resource kind %q cannot contain %q", resourceKind, "~")
	}
	if resourceKey == "" {
		return "", fmt.Errorf("resource key is required")
	}
	return resourceKind + "~" + base64.RawURLEncoding.EncodeToString([]byte(resourceKey)), nil
}

// DriftReportRequest is the payload sent by drivers to the ResourceEventBridge
// when a reconciliation cycle detects drift, corrects it, or discovers an
// external deletion. The bridge uses this to fire CloudEvents to registered
// notification sinks.
type DriftReportRequest struct {
	// ResourceKey is the Restate Virtual Object key identifying the resource.
	ResourceKey string `json:"resourceKey"`

	// ResourceKind is the driver type for display purposes.
	ResourceKind string `json:"resourceKind,omitempty"`

	// EventType is one of DriftEventDetected, DriftEventCorrected, or
	// DriftEventExternalDelete.
	EventType string `json:"eventType"`

	// Error is set when the drift detection or correction itself failed.
	// Empty on successful detection/correction.
	Error string `json:"error,omitempty"`
}
