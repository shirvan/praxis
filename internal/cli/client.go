// client.go is the Restate ingress client wrapper for the CLI.
//
// The CLI never reads or writes cloud resources directly. Every operation is
// a typed HTTP/JSON call through the Restate ingress endpoint, which routes
// to the correct Restate service handler. This file maps each CLI operation
// to its corresponding Restate service + handler pair.
//
// Service topology accessed from this client:
//
//	PraxisCommandService (Service)       — Apply, Plan, Delete, Import, Deploy,
//	                                       PlanDeploy, RegisterTemplate, etc.
//	DeploymentStateObj   (Virtual Object) — GetDetail, MoveResource, etc.
//	DeploymentIndex      (Virtual Object) — List (key="global")
//	DeploymentEventStore (Virtual Object) — ListSince (per-deployment events)
//	NotificationSinkConfig (Virtual Object) — Upsert, List, Get, Remove, Health
//	SinkRouter           (Service)        — Test delivery
//	WorkspaceService     (Virtual Object) — Configure, Get, Delete, retention
//	WorkspaceIndex       (Virtual Object) — List (key="global")
package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"

	"github.com/shirvan/praxis/internal/core/orchestrator"
	"github.com/shirvan/praxis/internal/core/workspace"
	"github.com/shirvan/praxis/pkg/types"
)

// --------------------------------------------------------------------------
// Restate service name and handler constants
// --------------------------------------------------------------------------

// These must match the service names registered in cmd/praxis-core/main.go.
// They are repeated here rather than importing the internal packages because
// the CLI should depend only on stable contract strings.
const (
	commandServiceName          = "PraxisCommandService"
	stateServiceName            = "DeploymentStateObj"
	indexServiceName            = "DeploymentIndex"
	templateRegistryServiceName = "TemplateRegistry"
	cloudEventStoreName         = "DeploymentEventStore"
	notificationSinkConfigName  = "NotificationSinkConfig"
	sinkRouterServiceName       = "SinkRouter"
	stateMoveWorkflowName       = "StateMoveWorkflow"
	resourceIndexServiceName    = "ResourceIndex"
	indexGlobalKey              = "global"
)

// --------------------------------------------------------------------------
// Client
// --------------------------------------------------------------------------

// Client wraps Restate ingress calls for the Praxis CLI. It encapsulates the
// typed service invocations so that command implementations stay focused on
// user interaction rather than HTTP plumbing.
//
// Every method maps to exactly one Restate handler call, which keeps the CLI
// thin and avoids duplicating any business logic that belongs in Core.
type Client struct {
	rc *ingress.Client
}

// ingressRequestTimeout bounds every ingress HTTP request. All CLI calls are
// quick request-response operations (submits are fire-and-forget, reads query
// locally cached state); long-running waits are implemented client-side as
// polling loops of short requests, so a per-request timeout never interferes
// with --wait flows but prevents a wedged endpoint from hanging forever.
const ingressRequestTimeout = 60 * time.Second

// NewClient creates a new CLI client pointed at the given Restate ingress URL.
func NewClient(endpoint string) *Client {
	return &Client{
		rc: ingress.NewClient(endpoint, restate.WithHttpClient(&http.Client{Timeout: ingressRequestTimeout})),
	}
}

// --------------------------------------------------------------------------
// Command service calls (Apply, Plan, Delete, Import)
// --------------------------------------------------------------------------

// Apply submits a CUE template for provisioning through the command service.
// The command service evaluates the template, builds the DAG, and starts the
// deployment workflow asynchronously.
func (c *Client) Apply(ctx context.Context, req types.ApplyRequest) (*types.ApplyResponse, error) {
	resp, err := ingress.Service[types.ApplyRequest, types.ApplyResponse](c.rc, commandServiceName, "Apply").
		Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ApplySavedPlan submits a previously saved execution plan directly.
func (c *Client) ApplySavedPlan(ctx context.Context, req types.ApplySavedPlanRequest) (*types.DeployResponse, error) {
	resp, err := ingress.Service[types.ApplySavedPlanRequest, types.DeployResponse](c.rc, commandServiceName, "ApplySavedPlan").
		Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResolveResourceKey asks Core to prefix a provider-native key with the stable
// AWS account ID selected by the account/workspace context.
func (c *Client) ResolveResourceKey(ctx context.Context, req types.ResolveResourceKeyRequest) (string, error) {
	resp, err := ingress.Service[types.ResolveResourceKeyRequest, types.ResolveResourceKeyResponse](
		c.rc, commandServiceName, "ResolveResourceKey",
	).Request(ctx, req)
	if err != nil {
		return "", fmt.Errorf("resolve %s resource key %q: %w", req.Kind, req.Key, err)
	}
	if strings.TrimSpace(resp.Key) == "" {
		return "", fmt.Errorf("resolve %s resource key %q: Core returned an empty key", req.Kind, req.Key)
	}
	return resp.Key, nil
}

// Plan performs a dry-run evaluation of a CUE template. It returns the plan
// result showing what would change if applied, without actually provisioning
// any resources.
func (c *Client) Plan(ctx context.Context, req types.PlanRequest) (*types.PlanResponse, error) {
	resp, err := ingress.Service[types.PlanRequest, types.PlanResponse](c.rc, commandServiceName, "Plan").
		Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteDeployment starts an asynchronous deletion of all resources in a
// deployment, in reverse dependency order.
func (c *Client) DeleteDeployment(ctx context.Context, key string, force bool, orphan bool, parallelism int) (*types.DeleteDeploymentResponse, error) {
	resp, err := ingress.Service[types.DeleteDeploymentRequest, types.DeleteDeploymentResponse](
		c.rc, commandServiceName, "DeleteDeployment",
	).Request(ctx, types.DeleteDeploymentRequest{DeploymentKey: key, Force: force, Orphan: orphan, Parallelism: parallelism})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// RollbackDeployment starts a rollback that deletes only the resources proven
// ready by the CloudEvents store for a failed or cancelled deployment.
func (c *Client) RollbackDeployment(ctx context.Context, key string, force bool, orphan bool, parallelism int) (*types.DeleteDeploymentResponse, error) {
	resp, err := ingress.Service[types.DeleteDeploymentRequest, types.DeleteDeploymentResponse](
		c.rc, commandServiceName, "RollbackDeployment",
	).Request(ctx, types.DeleteDeploymentRequest{DeploymentKey: key, Force: force, Orphan: orphan, Parallelism: parallelism})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// ImportResource adopts an existing cloud resource under Praxis management.
func (c *Client) ImportResource(ctx context.Context, req types.ImportRequest) (*types.ImportResponse, error) {
	resp, err := ingress.Service[types.ImportRequest, types.ImportResponse](
		c.rc, commandServiceName, "Import",
	).Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// --------------------------------------------------------------------------
// Read model calls (Deployment state, index, events)
// --------------------------------------------------------------------------

// GetDeployment returns the full deployment detail from the DeploymentState
// virtual object. This is the primary read path for `praxis get Deployment/<key>`.
func (c *Client) GetDeployment(ctx context.Context, key string) (*types.DeploymentDetail, error) {
	resp, err := ingress.Object[restate.Void, *types.DeploymentDetail](
		c.rc, stateServiceName, key, "GetDetail",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("get deployment %q: %w", key, err)
	}
	return resp, nil
}

// GetTemplateSource returns the raw source for a registered template.
func (c *Client) GetTemplateSource(ctx context.Context, name string) (string, error) {
	resp, err := ingress.Object[restate.Void, string](
		c.rc, templateRegistryServiceName, name, "GetSource",
	).Request(ctx, restate.Void{})
	if err != nil {
		return "", fmt.Errorf("get template source %q: %w", name, err)
	}
	return resp, nil
}

// ListDeployments returns all deployment summaries from the global index.
// If workspace is non-empty, results are filtered to that workspace.
func (c *Client) ListDeployments(ctx context.Context, workspace string) ([]types.DeploymentSummary, error) {
	resp, err := ingress.Object[orchestrator.ListFilter, []types.DeploymentSummary](
		c.rc, indexServiceName, indexGlobalKey, "List",
	).Request(ctx, orchestrator.ListFilter{Workspace: workspace})
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	return resp, nil
}

// GetDeploymentCloudEvents returns CloudEvents for one deployment with
// sequence > since from the new chunked event store.
func (c *Client) GetDeploymentCloudEvents(ctx context.Context, key string, since int64) ([]orchestrator.SequencedCloudEvent, error) {
	resp, err := ingress.Object[int64, []orchestrator.SequencedCloudEvent](
		c.rc, cloudEventStoreName, key, "ListSince",
	).Request(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("get CloudEvents for %q: %w", key, err)
	}
	return resp, nil
}

// UpsertNotificationSink creates or updates a sink configuration.
func (c *Client) UpsertNotificationSink(ctx context.Context, sink orchestrator.NotificationSink) error {
	_, err := ingress.Object[orchestrator.NotificationSink, restate.Void](
		c.rc, notificationSinkConfigName, indexGlobalKey, "Upsert",
	).Request(ctx, sink)
	if err != nil {
		return fmt.Errorf("upsert sink %q: %w", sink.Name, err)
	}
	return nil
}

// ListNotificationSinks returns the configured notification sinks.
func (c *Client) ListNotificationSinks(ctx context.Context) ([]orchestrator.NotificationSink, error) {
	resp, err := ingress.Object[restate.Void, []orchestrator.NotificationSink](
		c.rc, notificationSinkConfigName, indexGlobalKey, "List",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("list notification sinks: %w", err)
	}
	return resp, nil
}

// GetNotificationSink returns one configured sink by name.
func (c *Client) GetNotificationSink(ctx context.Context, name string) (*orchestrator.NotificationSink, error) {
	resp, err := ingress.Object[string, *orchestrator.NotificationSink](
		c.rc, notificationSinkConfigName, indexGlobalKey, "Get",
	).Request(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("get notification sink %q: %w", name, err)
	}
	return resp, nil
}

// GetNotificationSinkHealth returns the aggregate health/read model for all sinks.
func (c *Client) GetNotificationSinkHealth(ctx context.Context) (orchestrator.NotificationSinkHealth, error) {
	resp, err := ingress.Object[restate.Void, orchestrator.NotificationSinkHealth](
		c.rc, notificationSinkConfigName, indexGlobalKey, "Health",
	).Request(ctx, restate.Void{})
	if err != nil {
		return orchestrator.NotificationSinkHealth{}, fmt.Errorf("get notification sink health: %w", err)
	}
	return resp, nil
}

// RemoveNotificationSink deletes one configured sink by name.
func (c *Client) RemoveNotificationSink(ctx context.Context, name string) error {
	_, err := ingress.Object[string, restate.Void](
		c.rc, notificationSinkConfigName, indexGlobalKey, "Remove",
	).Request(ctx, name)
	if err != nil {
		return fmt.Errorf("remove notification sink %q: %w", name, err)
	}
	return nil
}

// TestNotificationSink delivers a synthetic event to one sink.
func (c *Client) TestNotificationSink(ctx context.Context, name string) error {
	_, err := ingress.Service[string, restate.Void](c.rc, sinkRouterServiceName, "Test").Request(ctx, name)
	if err != nil {
		return fmt.Errorf("test notification sink %q: %w", name, err)
	}
	return nil
}

// --------------------------------------------------------------------------
// Resource reads (direct driver queries)
// --------------------------------------------------------------------------

// escapeKey percent-encodes a resource key for use as a URL path segment.
// Canonical keys may contain slashes (e.g. "us-east-1~/praxis/prod/db-host");
// the ingress client splices the key into the request path verbatim, so
// unescaped slashes would be parsed as extra path segments.
func escapeKey(key string) string {
	return url.PathEscape(key)
}

// GetResourceStatus reads a resource's current status from its driver service.
// kind is the Restate service name (e.g., "S3Bucket"), key is the canonical
// resource key (e.g., "my-bucket" or "vpc-123~web-sg").
func (c *Client) GetResourceStatus(ctx context.Context, kind, key string) (*types.StatusResponse, error) {
	resp, err := ingress.Object[restate.Void, types.StatusResponse](
		c.rc, kind, escapeKey(key), "GetStatus",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("get resource status %s/%s: %w", kind, key, err)
	}
	return &resp, nil
}

// ReconcileResource triggers an on-demand reconciliation of a single resource.
// kind is the Restate service name (e.g., "S3Bucket"), key is the canonical
// resource key. The handler compares actual cloud state against the desired
// spec and, in Managed mode, corrects any drift.
func (c *Client) ReconcileResource(ctx context.Context, kind, key string) (*types.ReconcileResult, error) {
	resp, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](
		c.rc, kind, escapeKey(key), "Reconcile",
	).Request(ctx, types.ReconcileRequest{})
	if err != nil {
		return nil, fmt.Errorf("reconcile %s/%s: %w", kind, key, err)
	}
	return &resp, nil
}

// ReconcileDeployment triggers reconcile fan-out for all resources in a deployment.
func (c *Client) ReconcileDeployment(ctx context.Context, deploymentKey string, force bool) (*orchestrator.ReconcileAllResponse, error) {
	resp, err := ingress.Object[orchestrator.ReconcileAllRequest, orchestrator.ReconcileAllResponse](
		c.rc, stateServiceName, deploymentKey, "ReconcileAll",
	).Request(ctx, orchestrator.ReconcileAllRequest{Force: force})
	if err != nil {
		return nil, fmt.Errorf("reconcile deployment %q: %w", deploymentKey, err)
	}
	return &resp, nil
}

// RollbackTo reverts a deployment to a previous known-good generation by
// replaying that generation's stored plan.
func (c *Client) RollbackTo(ctx context.Context, req types.RollbackToRequest) (*types.DeployResponse, error) {
	resp, err := ingress.Service[types.RollbackToRequest, types.DeployResponse](
		c.rc, commandServiceName, "RollbackTo",
	).Request(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("rollback deployment %q to generation %d: %w", req.DeploymentKey, req.ToGeneration, err)
	}
	return &resp, nil
}

// ListGenerations returns a deployment's bounded apply history.
func (c *Client) ListGenerations(ctx context.Context, deploymentKey string) ([]orchestrator.GenerationRecord, error) {
	resp, err := ingress.Object[restate.Void, []orchestrator.GenerationRecord](
		c.rc, stateServiceName, deploymentKey, "ListGenerations",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("list generations for %q: %w", deploymentKey, err)
	}
	return resp, nil
}

// ApproveDeployment resumes a deployment suspended at its approval gate.
func (c *Client) ApproveDeployment(ctx context.Context, req types.ApprovalRequest) (*types.ApprovalResponse, error) {
	resp, err := ingress.Service[types.ApprovalRequest, types.ApprovalResponse](
		c.rc, commandServiceName, "Approve",
	).Request(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("approve deployment %q: %w", req.DeploymentKey, err)
	}
	return &resp, nil
}

// RejectDeployment terminates a deployment suspended at its approval gate.
func (c *Client) RejectDeployment(ctx context.Context, req types.ApprovalRequest) (*types.ApprovalResponse, error) {
	resp, err := ingress.Service[types.ApprovalRequest, types.ApprovalResponse](
		c.rc, commandServiceName, "Reject",
	).Request(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("reject deployment %q: %w", req.DeploymentKey, err)
	}
	return &resp, nil
}

// GetResourceOutputs reads a resource's outputs as raw JSON from its driver.
// The outputs are returned as a generic map since different drivers return
// different typed structs.
func (c *Client) GetResourceOutputs(ctx context.Context, kind, key string) (map[string]any, error) {
	resp, err := ingress.Object[restate.Void, json.RawMessage](
		c.rc, kind, escapeKey(key), "GetOutputs",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("get resource outputs %s/%s: %w", kind, key, err)
	}
	if len(resp) == 0 || string(resp) == "null" {
		return nil, nil
	}
	var outputs map[string]any
	if err := json.Unmarshal(resp, &outputs); err != nil {
		return nil, fmt.Errorf("decode resource outputs: %w", err)
	}
	return outputs, nil
}

// sensitiveInputPaths lists, per resource kind, the paths (relative to the
// GetInputs response, which is the bare spec object) whose values must be
// masked before display so secret material never reaches terminals or CI logs.
// The drivers return GetInputs unmasked on purpose — the orchestrator's
// observe-before-act comparison needs the real values — so the CLI is the
// masking boundary. Kept in sync with the adapters' declared SensitiveFields
// by TestSensitiveInputPaths_MatchesProviderRegistry.
var sensitiveInputPaths = map[string][]string{
	"SecretsManagerSecret": {"secretString"},
	"SSMParameter":         {"value"},
	"RDSInstance":          {"masterUserPassword"},
	"AuroraCluster":        {"masterUserPassword"},
}

// GetResourceInputs reads a resource's desired input spec as raw JSON from its
// driver. The inputs are returned as a generic map since different drivers
// define different typed spec structs. Sensitive fields are masked before the
// map leaves this method, so every rendering path (--inputs, -o json) is safe.
func (c *Client) GetResourceInputs(ctx context.Context, kind, key string) (map[string]any, error) {
	resp, err := ingress.Object[restate.Void, json.RawMessage](
		c.rc, kind, escapeKey(key), "GetInputs",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, fmt.Errorf("get resource inputs %s/%s: %w", kind, key, err)
	}
	if len(resp) == 0 || string(resp) == "null" {
		return nil, nil
	}
	var inputs map[string]any
	if err := json.Unmarshal(resp, &inputs); err != nil {
		return nil, fmt.Errorf("decode resource inputs: %w", err)
	}
	types.MaskJSONPaths(inputs, sensitiveInputPaths[kind])
	return inputs, nil
}

// DeleteResource deletes a standalone imported cloud resource through the
// command service. Core serializes the operation with the ownership claim and
// rejects resources that belong to a deployment.
func (c *Client) DeleteResource(ctx context.Context, kind, key string) error {
	_, err := ingress.Service[types.DeleteResourceRequest, restate.Void](
		c.rc, "PraxisCommandService", "DeleteResource",
	).Request(ctx, types.DeleteResourceRequest{Kind: kind, Key: key})
	if err != nil {
		return fmt.Errorf("delete %s/%s: %w", kind, key, err)
	}
	return nil
}

// ResourceListItem represents a single resource returned by ListResourcesByKind.
type ResourceListItem struct {
	Kind          string `json:"kind"`
	Key           string `json:"key"`
	DeploymentKey string `json:"deploymentKey,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	Status        string `json:"status"`
	CreatedAt     string `json:"createdAt,omitempty"`
}

// ListResourcesByKind queries the ResourceIndex for all resources of a given
// Kind across deployments. If workspace is non-empty, results are filtered to
// that workspace.
func (c *Client) ListResourcesByKind(ctx context.Context, kind, workspace string) ([]ResourceListItem, error) {
	type resourceQuery struct {
		Kind      string `json:"kind,omitempty"`
		Workspace string `json:"workspace,omitempty"`
	}
	type resourceIndexEntry struct {
		Kind          string `json:"kind"`
		Key           string `json:"key"`
		DeploymentKey string `json:"deploymentKey"`
		ResourceName  string `json:"resourceName"`
		Workspace     string `json:"workspace,omitempty"`
		Status        string `json:"status"`
		CreatedAt     string `json:"createdAt,omitempty"`
	}

	entries, err := ingress.Object[resourceQuery, []resourceIndexEntry](
		c.rc, resourceIndexServiceName, indexGlobalKey, "Query",
	).Request(ctx, resourceQuery{Kind: kind, Workspace: workspace})
	if err != nil {
		return nil, fmt.Errorf("query resource index for %q: %w", kind, err)
	}

	items := make([]ResourceListItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, ResourceListItem{
			Kind:          e.Kind,
			Key:           e.Key,
			DeploymentKey: e.DeploymentKey,
			Workspace:     e.Workspace,
			Status:        e.Status,
			CreatedAt:     e.CreatedAt,
		})
	}
	return items, nil
}

// --------------------------------------------------------------------------
// Deploy service calls (template-first user API)
// --------------------------------------------------------------------------

// Deploy submits a deployment request against a registered template.
func (c *Client) Deploy(ctx context.Context, req types.DeployRequest) (*types.DeployResponse, error) {
	resp, err := ingress.Service[types.DeployRequest, types.DeployResponse](
		c.rc, commandServiceName, "Deploy",
	).Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// PlanDeploy performs a dry-run against a registered template.
func (c *Client) PlanDeploy(ctx context.Context, req types.PlanDeployRequest) (*types.PlanDeployResponse, error) {
	resp, err := ingress.Service[types.PlanDeployRequest, types.PlanDeployResponse](
		c.rc, commandServiceName, "PlanDeploy",
	).Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// --------------------------------------------------------------------------
// Template management calls
// --------------------------------------------------------------------------

// RegisterTemplate registers or updates a template in the registry.
func (c *Client) RegisterTemplate(ctx context.Context, req types.RegisterTemplateRequest) (*types.RegisterTemplateResponse, error) {
	resp, err := ingress.Service[types.RegisterTemplateRequest, types.RegisterTemplateResponse](
		c.rc, commandServiceName, "RegisterTemplate",
	).Request(ctx, req)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTemplate retrieves a registered template's full record.
func (c *Client) GetTemplate(ctx context.Context, name string) (*types.TemplateRecord, error) {
	resp, err := ingress.Service[string, types.TemplateRecord](
		c.rc, commandServiceName, "GetTemplate",
	).Request(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("get template %q: %w", name, err)
	}
	return &resp, nil
}

// ListTemplates returns all template summaries from the registry index.
func (c *Client) ListTemplates(ctx context.Context) ([]types.TemplateSummary, error) {
	resp, err := ingress.Service[restate.Void, []types.TemplateSummary](
		c.rc, commandServiceName, "ListTemplates",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// DeleteTemplate removes a registered template from the registry.
func (c *Client) DeleteTemplate(ctx context.Context, name string) error {
	_, err := ingress.Service[types.DeleteTemplateRequest, restate.Void](
		c.rc, commandServiceName, "DeleteTemplate",
	).Request(ctx, types.DeleteTemplateRequest{Name: name})
	if err != nil {
		return err
	}
	return nil
}

// --------------------------------------------------------------------------
// Workspace service calls
// --------------------------------------------------------------------------

const (
	workspaceServiceName = "WorkspaceService"
	workspaceIndexName   = "WorkspaceIndex"
	workspaceIndexKey    = "global"
)

// ConfigureWorkspace creates or updates a workspace.
func (c *Client) ConfigureWorkspace(ctx context.Context, cfg workspace.WorkspaceConfig) error {
	_, err := ingress.Object[workspace.WorkspaceConfig, restate.Void](
		c.rc, workspaceServiceName, cfg.Name, "Configure",
	).Request(ctx, cfg)
	return err
}

// GetWorkspace returns the workspace info for the given name.
func (c *Client) GetWorkspace(ctx context.Context, name string) (*workspace.WorkspaceInfo, error) {
	resp, err := ingress.Object[restate.Void, workspace.WorkspaceInfo](
		c.rc, workspaceServiceName, name, "Get",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteWorkspace removes a workspace.
func (c *Client) DeleteWorkspace(ctx context.Context, name string) error {
	_, err := ingress.Object[restate.Void, restate.Void](
		c.rc, workspaceServiceName, name, "Delete",
	).Request(ctx, restate.Void{})
	return err
}

// ListWorkspaces returns all workspace names in sorted order.
func (c *Client) ListWorkspaces(ctx context.Context) ([]string, error) {
	resp, err := ingress.Object[restate.Void, []string](
		c.rc, workspaceIndexName, workspaceIndexKey, "List",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// GetWorkspaceEventRetention returns the current event retention policy for a workspace.
func (c *Client) GetWorkspaceEventRetention(ctx context.Context, name string) (*workspace.EventRetentionPolicy, error) {
	resp, err := ingress.Object[restate.Void, workspace.EventRetentionPolicy](
		c.rc, workspaceServiceName, name, "GetEventRetention",
	).Request(ctx, restate.Void{})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetWorkspaceEventRetention updates the event retention policy for a workspace.
func (c *Client) SetWorkspaceEventRetention(ctx context.Context, name string, policy workspace.EventRetentionPolicy) error {
	_, err := ingress.Object[workspace.EventRetentionPolicy, restate.Void](
		c.rc, workspaceServiceName, name, "SetEventRetention",
	).Request(ctx, policy)
	return err
}

// --------------------------------------------------------------------------
// State management calls
// --------------------------------------------------------------------------

// StateMv renames a resource within one deployment or submits a durable,
// idempotent workflow for a cross-deployment transfer.
func (c *Client) StateMv(ctx context.Context, req types.StateMvRequest) (*types.StateMvResponse, error) {
	newName := req.NewName
	if newName == "" {
		newName = req.ResourceName
	}

	if req.SourceDeployment == req.DestDeployment {
		// Same-deployment rename.
		_, err := ingress.Object[orchestrator.MoveResourceRequest, restate.Void](
			c.rc, stateServiceName, req.SourceDeployment, "MoveResource",
		).Request(ctx, orchestrator.MoveResourceRequest{
			ResourceName: req.ResourceName,
			NewName:      newName,
		})
		if err != nil {
			return nil, fmt.Errorf("rename resource in %q: %w", req.SourceDeployment, err)
		}
	} else {
		// Bind the operation to the source generation. The generation participates
		// in the deterministic workflow ID, so retrying a lost response rejoins
		// the same workflow while a later recreated resource gets a new ID.
		source, err := c.GetDeployment(ctx, req.SourceDeployment)
		if err != nil {
			return nil, fmt.Errorf("inspect source deployment %q: %w", req.SourceDeployment, err)
		}
		if source == nil || source.Generation <= 0 {
			return nil, fmt.Errorf("source deployment %q has no valid generation", req.SourceDeployment)
		}
		req.SourceGeneration = source.Generation
		resp, err := ingress.Workflow[types.StateMvRequest, types.StateMvResponse](
			c.rc, stateMoveWorkflowName, stateMoveWorkflowID(req), "Run",
		).Request(ctx, req)
		if err != nil {
			// A lost response followed by a retry receives "already invoked" from
			// the run handler. Attach to the deterministic workflow ID to recover
			// the original durable result instead of starting another transfer.
			attached, attachErr := ingress.WorkflowHandle[types.StateMvResponse](
				c.rc, stateMoveWorkflowName, stateMoveWorkflowID(req),
			).Attach(ctx)
			if attachErr == nil {
				return &attached, nil
			}
			return nil, fmt.Errorf("move resource %q from %q to %q: %w", req.ResourceName, req.SourceDeployment, req.DestDeployment, err)
		}
		return &resp, nil
	}

	return &types.StateMvResponse{
		SourceDeployment: req.SourceDeployment,
		DestDeployment:   req.DestDeployment,
		OldName:          req.ResourceName,
		NewName:          newName,
	}, nil
}

func stateMoveWorkflowID(req types.StateMvRequest) string {
	payload := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d",
		req.SourceDeployment, req.ResourceName, req.DestDeployment, req.NewName, req.SourceGeneration)
	digest := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("state-mv-%x", digest[:16])
}
