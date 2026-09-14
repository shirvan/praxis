package lambdalayer

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/shirvan/praxis/internal/core/auth"
	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers/drivertest"
	"github.com/shirvan/praxis/internal/eventing"
	restatetest "github.com/shirvan/praxis/internal/restatetest"
	"github.com/shirvan/praxis/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
)

type statefulLayerAPI struct {
	mu                               sync.Mutex
	versions                         map[int64]ObservedState
	creates, reads, updates, deletes int
	publishCalls                     int
	publishErr                       error
	permissionErr                    error
	permissionErrOnce                bool
	stalePermissionReads             int
	stalePermissionsAfterSync        bool
}

func newStatefulLayerAPI() *statefulLayerAPI {
	return &statefulLayerAPI{versions: map[int64]ObservedState{}}
}
func (f *statefulLayerAPI) PublishLayerVersion(_ context.Context, s LambdaLayerSpec) (LambdaLayerOutputs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishCalls++
	if f.publishErr != nil {
		return LambdaLayerOutputs{}, f.publishErr
	}
	f.creates++
	v := int64(len(f.versions) + 1)
	o := layerObserved(v, s)
	f.versions[v] = o
	return outputsFromObserved(o), nil
}
func (f *statefulLayerAPI) GetLatestLayerVersion(_ context.Context, name string) (ObservedState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	var latest int64
	for v := range f.versions {
		o := f.versions[v]
		if o.LayerName == name && v > latest {
			latest = v
		}
	}
	if latest == 0 {
		return ObservedState{}, layerNotFound()
	}
	observed := f.versions[latest]
	description, _, _ := splitPublicationMarker(observed.Description)
	observed.Description = description
	if f.stalePermissionReads > 0 {
		f.stalePermissionReads--
		observed.Permissions = PermissionsSpec{}
	}
	return observed, nil
}
func (f *statefulLayerAPI) DeleteLayerVersion(_ context.Context, _ string, v int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.versions[v]; !ok {
		return layerNotFound()
	}
	f.deletes++
	delete(f.versions, v)
	return nil
}
func (f *statefulLayerAPI) ListLayerVersions(_ context.Context, name string) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for v := range f.versions {
		o := f.versions[v]
		if o.LayerName == name {
			out = append(out, v)
		}
	}
	return out, nil
}
func (f *statefulLayerAPI) FindPublishedLayerVersion(_ context.Context, name string, wanted publicationMarker) (LambdaLayerOutputs, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for version := range f.versions {
		observed := f.versions[version]
		if observed.LayerName != name {
			continue
		}
		_, marker, marked := splitPublicationMarker(observed.Description)
		if marked && marker == wanted {
			return outputsFromObserved(observed), true, nil
		}
	}
	return LambdaLayerOutputs{}, false, nil
}
func (f *statefulLayerAPI) ListManagedLayerVersions(_ context.Context, name, owner string) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var versions []int64
	for version := range f.versions {
		observed := f.versions[version]
		if observed.LayerName != name {
			continue
		}
		_, marker, marked := splitPublicationMarker(observed.Description)
		if marked && marker.owner == owner {
			versions = append(versions, version)
		}
	}
	return versions, nil
}
func (f *statefulLayerAPI) SyncLayerVersionPermissions(_ context.Context, _ string, v int64, p PermissionsSpec) (PermissionsSpec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.permissionErr != nil {
		err := f.permissionErr
		if f.permissionErrOnce {
			f.permissionErr = nil
			f.permissionErrOnce = false
		}
		return PermissionsSpec{}, err
	}
	o, ok := f.versions[v]
	if !ok {
		return PermissionsSpec{}, layerNotFound()
	}
	f.updates++
	o.Permissions = normalizePermissions(p)
	f.versions[v] = o
	if f.stalePermissionsAfterSync {
		f.stalePermissionsAfterSync = false
		f.stalePermissionReads++
	}
	return o.Permissions, nil
}
func (f *statefulLayerAPI) snapshot() drivertest.ProviderSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return drivertest.ProviderSnapshot{Creates: f.creates, Reads: f.reads, Updates: f.updates, Deletes: f.deletes}
}
func (f *statefulLayerAPI) seed(s LambdaLayerSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.versions[1] = layerObserved(1, s)
}
func (f *statefulLayerAPI) externalPublish(s LambdaLayerSpec) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := int64(len(f.versions) + 1)
	f.versions[v] = layerObserved(v, s)
}
func (f *statefulLayerAPI) failPublish(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishErr = err
}
func (f *statefulLayerAPI) failPermissionOnce(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.permissionErr = err
	f.permissionErrOnce = true
}
func (f *statefulLayerAPI) stalePermissionsAfterNextSync() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stalePermissionsAfterSync = true
}

type ambiguousPublishLayerAPI struct {
	*statefulLayerAPI
	lostResponse bool
}

func (f *ambiguousPublishLayerAPI) PublishLayerVersion(ctx context.Context, spec LambdaLayerSpec) (LambdaLayerOutputs, error) {
	outputs, err := f.statefulLayerAPI.PublishLayerVersion(ctx, spec)
	if err == nil && !f.lostResponse {
		f.lostResponse = true
		return LambdaLayerOutputs{}, errors.New("network response lost after publishing layer version")
	}
	return outputs, err
}
func layerObserved(v int64, s LambdaLayerSpec) ObservedState {
	return ObservedState{LayerArn: "arn:layer:" + s.LayerName, LayerVersionArn: "arn:layer:" + s.LayerName + ":" + string(rune('0'+v)), LayerName: s.LayerName, Version: v, Description: s.Description, CompatibleRuntimes: append([]string(nil), s.CompatibleRuntimes...), CompatibleArchitectures: append([]string(nil), s.CompatibleArchitectures...), LicenseInfo: s.LicenseInfo, CodeSize: 1, CodeSha256: s.Code.ZipFile, Permissions: PermissionsSpec{}}
}
func layerNotFound() error {
	return &smithy.GenericAPIError{Code: "ResourceNotFoundException", Message: "not found"}
}

type layerSink struct{}

func (layerSink) ServiceName() string                                            { return eventing.ResourceEventBridgeServiceName }
func (layerSink) ReportDrift(restate.Context, eventing.DriftReportRequest) error { return nil }
func setupGenericLayer(t *testing.T, api LayerAPI) *ingress.Client {
	t.Helper()
	t.Setenv("PRAXIS_ACCOUNT_NAME", "test")
	t.Setenv("PRAXIS_ACCOUNT_REGION", "us-east-1")
	t.Setenv("PRAXIS_ACCOUNT_CREDENTIAL_SOURCE", "static")
	t.Setenv("PRAXIS_ACCOUNT_ACCESS_KEY_ID", "test")
	t.Setenv("PRAXIS_ACCOUNT_SECRET_ACCESS_KEY", "test")
	d := newGenericLambdaLayerDriverWithFactory(authservice.NewLocalAuthClient(auth.LoadFromEnv()), func(aws.Config) LayerAPI { return api })
	return restatetest.Start(t, restate.Reflect(d), restate.Reflect(layerSink{})).Ingress()
}
func genericLayerSpec() LambdaLayerSpec {
	return LambdaLayerSpec{Account: "test", Region: "us-east-1", LayerName: "common", Description: "v1", Code: CodeSpec{ZipFile: "YQ=="}, Permissions: &PermissionsSpec{AccountIds: []string{}}}
}

func provisionLayer(t *testing.T, client *ingress.Client, key string, spec LambdaLayerSpec, mode types.ReconcileMode) (LambdaLayerOutputs, error) {
	t.Helper()
	encoded, err := json.Marshal(spec)
	require.NoError(t, err)
	request := types.ProvisionRequest{Spec: encoded, Lifecycle: types.LifecyclePolicy{Reconcile: mode}}
	return ingress.Object[types.ProvisionRequest, LambdaLayerOutputs](client, ServiceName, key, "Provision").Request(t.Context(), request)
}
func TestGenericLayerCoreAndImport(t *testing.T) {
	api := newStatefulLayerAPI()
	c := setupGenericLayer(t, api)
	drivertest.RunCoreLifecycle(t, drivertest.CoreLifecycleFixture[LambdaLayerSpec, LambdaLayerOutputs]{Client: c, ServiceName: ServiceName, Key: "us-east-1~layer", Spec: genericLayerSpec(), Snapshot: api.snapshot, AssertInputs: func(t *testing.T, s LambdaLayerSpec) { assert.Equal(t, "us-east-1~layer", s.ManagedKey) }})
	api = newStatefulLayerAPI()
	api.seed(genericLayerSpec())
	c = setupGenericLayer(t, api)
	drivertest.RunObservedImportLifecycle(t, drivertest.ObservedImportFixture[LambdaLayerOutputs]{Client: c, ServiceName: ServiceName, Key: "us-east-1~import", Ref: types.ImportRef{ResourceID: "common", Account: "test"}, Snapshot: api.snapshot})
}
func TestGenericLayerPublishHookAndExternalVersionDrift(t *testing.T) {
	api := newStatefulLayerAPI()
	c := setupGenericLayer(t, api)
	key := "us-east-1~publish"
	s := genericLayerSpec()
	o, err := provisionLayer(t, c, key, s, types.ReconcileModeAuto)
	require.NoError(t, err)
	assert.Equal(t, int64(1), o.Version)
	s.Description = "v2"
	s.Code.ZipFile = "Yg=="
	o, err = provisionLayer(t, c, key, s, types.ReconcileModeAuto)
	require.NoError(t, err)
	assert.Equal(t, int64(2), o.Version)
	r, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](c, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.False(t, r.Drift)
	external := s
	external.Description = "external"
	api.externalPublish(external)
	r, err = ingress.Object[types.ReconcileRequest, types.ReconcileResult](c, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, r.Drift)
	assert.True(t, r.Correcting)
	assert.Empty(t, r.Error)
	assert.Equal(t, 3, api.snapshot().Creates, "external latest version is superseded by a desired republish")
	outputs, err := ingress.Object[restate.Void, LambdaLayerOutputs](c, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, int64(4), outputs.Version)
	before := api.snapshot()
	r, err = ingress.Object[types.ReconcileRequest, types.ReconcileResult](c, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.False(t, r.Drift)
	assert.Equal(t, before.Creates, api.snapshot().Creates, "a corrected layer must reconcile idempotently")
	status, err := ingress.Object[restate.Void, types.StatusResponse](c, ServiceName, key, "GetStatus").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.StatusReady, status.Status)
	assert.Empty(t, status.Error)
}

func TestGenericLayerExternalVersionCorrectionFailureIsVisibleAndDoesNotAdvanceOutputs(t *testing.T) {
	api := newStatefulLayerAPI()
	c := setupGenericLayer(t, api)
	key := "us-east-1~publish-failure"
	spec := genericLayerSpec()
	outputs, err := provisionLayer(t, c, key, spec, types.ReconcileModeAuto)
	require.NoError(t, err)
	external := spec
	external.Description = "external"
	api.externalPublish(external)
	api.failPublish(&smithy.GenericAPIError{Code: "InvalidParameterValueException", Message: "invalid layer artifact"})

	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](c, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, result.Drift)
	assert.True(t, result.Correcting)
	assert.Contains(t, result.Error, "invalid layer artifact")
	stored, err := ingress.Object[restate.Void, LambdaLayerOutputs](c, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, outputs.Version, stored.Version, "failed republish must not claim a new managed version")
	assert.Equal(t, types.StatusError, statusForLayer(t, c, key).Status)

	visible, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](c, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, visible.Drift)
	assert.False(t, visible.Correcting, "error-state reconciliation remains visibility-only")
	stored, err = ingress.Object[restate.Void, LambdaLayerOutputs](c, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, outputs.Version, stored.Version, "visibility-only reconciliation must not adopt the external version")
}

func TestGenericLayerPermissionSyncAfterPublishUsesJournalReplayWithoutRollback(t *testing.T) {
	t.Run("transient sync retries without another publish", func(t *testing.T) {
		api := newStatefulLayerAPI()
		client := setupGenericLayer(t, api)
		key := "us-east-1~permission-retry"
		spec := genericLayerSpec()
		spec.Permissions = &PermissionsSpec{Public: true}
		_, err := provisionLayer(t, client, key, spec, types.ReconcileModeAuto)
		require.NoError(t, err)

		external := spec
		external.Description = "external"
		api.externalPublish(external)
		api.failPermissionOnce(errors.New("temporary permission service failure"))

		result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
		require.NoError(t, err)
		assert.True(t, result.Drift)
		assert.True(t, result.Correcting)
		assert.Empty(t, result.Error)
		assert.Equal(t, 2, api.snapshot().Creates, "Restate must replay the journaled publish result")
		assert.Zero(t, api.snapshot().Deletes)
	})

	t.Run("terminal sync preserves the just-published version", func(t *testing.T) {
		api := newStatefulLayerAPI()
		client := setupGenericLayer(t, api)
		key := "us-east-1~permission-rollback"
		spec := genericLayerSpec()
		spec.Permissions = &PermissionsSpec{Public: true}
		_, err := provisionLayer(t, client, key, spec, types.ReconcileModeAuto)
		require.NoError(t, err)

		external := spec
		external.Description = "external"
		api.externalPublish(external)
		api.failPermissionOnce(&smithy.GenericAPIError{Code: "InvalidParameterValueException", Message: "invalid permission"})

		result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
		require.NoError(t, err)
		assert.True(t, result.Drift)
		assert.True(t, result.Correcting)
		assert.Contains(t, result.Error, "invalid permission")
		assert.Equal(t, 2, api.snapshot().Creates)
		assert.Zero(t, api.snapshot().Deletes, "a confirmed publication is never rolled back after permission failure")
		versions, listErr := api.ListLayerVersions(t.Context(), spec.LayerName)
		require.NoError(t, listErr)
		assert.ElementsMatch(t, []int64{1, 2, 3}, versions, "the confirmed desired version remains available for later permission reconciliation")
		stored, getErr := ingress.Object[restate.Void, LambdaLayerOutputs](client, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
		require.NoError(t, getErr)
		assert.Equal(t, int64(3), stored.Version, "the confirmed publication replaces stale outputs despite the later permission error")
		status := statusForLayer(t, client, key)
		assert.Equal(t, types.StatusError, status.Status)
		assert.Contains(t, status.Error, "invalid permission")
		readyStatus := ""
		for _, condition := range status.Conditions {
			if condition.Type == types.ConditionReady {
				readyStatus = condition.Status
				break
			}
		}
		assert.Equal(t, types.ConditionFalse, readyStatus)

		api.stalePermissionsAfterNextSync()
		result, err = ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
		require.NoError(t, err)
		assert.True(t, result.Drift)
		assert.True(t, result.Correcting)
		assert.Contains(t, result.Error, "invalid permission", "a stale describe response keeps the partial failure visible")
		assert.Equal(t, 2, api.snapshot().Creates, "retrying the partial correction syncs permissions without publishing another version")
		assert.Equal(t, 2, api.snapshot().Updates, "one initial permission grant plus the retried partial correction")
		assert.Equal(t, types.StatusError, statusForLayer(t, client, key).Status)

		result, err = ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
		require.NoError(t, err)
		assert.False(t, result.Drift, "a fresh observation confirms the previously stale permission update")
		assert.False(t, result.Correcting)
		assert.Empty(t, result.Error)
		assert.Equal(t, 2, api.snapshot().Creates)
		assert.Equal(t, types.StatusReady, statusForLayer(t, client, key).Status)
	})
}

func TestGenericLayerRecoversOnlyExactMarkedAmbiguousPublication(t *testing.T) {
	api := &ambiguousPublishLayerAPI{statefulLayerAPI: newStatefulLayerAPI()}
	client := setupGenericLayer(t, api)
	outputs, err := provisionLayer(t, client, "us-east-1~ambiguous", genericLayerSpec(), types.ReconcileModeAuto)
	require.NoError(t, err)
	assert.Equal(t, int64(1), outputs.Version)
	assert.Equal(t, 1, api.snapshot().Creates, "the lost response is recovered by its exact publication marker")
	assert.Equal(t, 1, api.publishCalls, "the publish request is never retried")
}

func TestGenericLayerUnknownPublishOutcomeDoesNotRetry(t *testing.T) {
	api := newStatefulLayerAPI()
	api.failPublish(errors.New("network failure before response"))
	client := setupGenericLayer(t, api)
	_, err := provisionLayer(t, client, "us-east-1~unknown", genericLayerSpec(), types.ReconcileModeAuto)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publish outcome is unknown")
	assert.Equal(t, 1, api.publishCalls)
	assert.Zero(t, api.snapshot().Creates)
}

func TestGenericLayerUnknownOutcomeNeverAdoptsArbitraryLatestVersion(t *testing.T) {
	api := newStatefulLayerAPI()
	foreign := genericLayerSpec()
	foreign.Description = "foreign latest"
	api.externalPublish(foreign)
	api.failPublish(errors.New("connection reset"))
	client := setupGenericLayer(t, api)
	_, err := provisionLayer(t, client, "us-east-1~no-adoption", genericLayerSpec(), types.ReconcileModeAuto)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publish outcome is unknown")
	assert.Equal(t, 1, api.publishCalls)
	outputs, getErr := ingress.Object[restate.Void, LambdaLayerOutputs](client, ServiceName, "us-east-1~no-adoption", "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, getErr)
	assert.Zero(t, outputs.Version, "an unmarked latest version is never adopted as this publication")
}

func TestGenericLayerDeleteOnlyRemovesMarkedVersions(t *testing.T) {
	api := newStatefulLayerAPI()
	api.seed(genericLayerSpec()) // Existing version has no Praxis ownership marker.
	client := setupGenericLayer(t, api)
	key := "us-east-1~owned-only"
	_, err := provisionLayer(t, client, key, genericLayerSpec(), types.ReconcileModeAuto)
	require.NoError(t, err)
	_, err = ingress.Object[restate.Void, restate.Void](client, ServiceName, key, "Delete").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	versions, err := api.ListLayerVersions(t.Context(), genericLayerSpec().LayerName)
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, versions, "unmarked versions are outside this object's deletion authority")
}

func TestGenericLayerCreateRetainsPublicationEvidenceWhenPermissionsFail(t *testing.T) {
	api := newStatefulLayerAPI()
	api.failPermissionOnce(&smithy.GenericAPIError{Code: "InvalidParameterValueException", Message: "invalid permission"})
	client := setupGenericLayer(t, api)
	key := "us-east-1~permission-evidence"
	spec := genericLayerSpec()
	spec.Permissions = &PermissionsSpec{Public: true}
	_, err := provisionLayer(t, client, key, spec, types.ReconcileModeAuto)
	require.Error(t, err)
	outputs, getErr := ingress.Object[restate.Void, LambdaLayerOutputs](client, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, getErr)
	assert.Equal(t, int64(1), outputs.Version, "the successful publish remains durable even though permissions failed")
	status := statusForLayer(t, client, key)
	assert.Equal(t, types.StatusError, status.Status)
	assert.Contains(t, status.Error, "invalid permission")
	_, err = ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, api.snapshot().Creates, "retrying a partial create synchronizes the existing version")
	assert.Equal(t, types.StatusReady, statusForLayer(t, client, key).Status)
	_, err = ingress.Object[restate.Void, restate.Void](client, ServiceName, key, "Delete").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, 1, api.snapshot().Deletes, "the stored publication evidence authorizes its marked cleanup")
}

func TestGenericLayerFailedReapplyDoesNotAdoptForeignLatestVersion(t *testing.T) {
	api := newStatefulLayerAPI()
	client := setupGenericLayer(t, api)
	key := "us-east-1~retain-committed"
	spec := genericLayerSpec()
	outputs, err := provisionLayer(t, client, key, spec, types.ReconcileModeAuto)
	require.NoError(t, err)

	foreign := spec
	foreign.Description = "foreign latest"
	foreign.Code.ZipFile = "Yg=="
	api.externalPublish(foreign)
	updated := spec
	updated.Code.ZipFile = "Yw=="
	api.failPublish(errors.New("publish response unavailable"))
	_, err = provisionLayer(t, client, key, updated, types.ReconcileModeAuto)
	require.Error(t, err)

	stored, getErr := ingress.Object[restate.Void, LambdaLayerOutputs](client, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, getErr)
	assert.Equal(t, outputs.Version, stored.Version, "a failed reapply keeps the previously committed identity instead of adopting foreign latest state")
}

func statusForLayer(t *testing.T, client *ingress.Client, key string) types.StatusResponse {
	t.Helper()
	status, err := ingress.Object[restate.Void, types.StatusResponse](client, ServiceName, key, "GetStatus").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	return status
}
