package subnet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	restate "github.com/restatedev/sdk-go"

	"github.com/restatedev/sdk-go/ingress"
	"github.com/shirvan/praxis/internal/core/auth"
	"github.com/shirvan/praxis/internal/core/authservice"
	"github.com/shirvan/praxis/internal/drivers/drivertest"
	"github.com/shirvan/praxis/internal/eventing"
	restatetest "github.com/shirvan/praxis/internal/restatetest"

	"github.com/shirvan/praxis/pkg/types"
)

const subnetDriftRecorderObjectServiceName = "SubnetTestDriftRecorder"

type subnetDriftRecorder struct{}

func (subnetDriftRecorder) ServiceName() string {
	return eventing.ResourceEventBridgeServiceName
}

func (subnetDriftRecorder) ReportDrift(ctx restate.Context, req eventing.DriftReportRequest) error {
	_, err := restate.WithRequestType[eventing.DriftReportRequest, restate.Void](
		restate.Object[restate.Void](ctx, subnetDriftRecorderObjectServiceName, req.ResourceKey, "Append"),
	).Request(req)
	return err
}

type subnetDriftRecorderObject struct{}

func (subnetDriftRecorderObject) ServiceName() string {
	return subnetDriftRecorderObjectServiceName
}

func (subnetDriftRecorderObject) Append(ctx restate.ObjectContext, req eventing.DriftReportRequest) error {
	reports, err := restate.Get[[]eventing.DriftReportRequest](ctx, "reports")
	if err != nil {
		return err
	}
	reports = append(reports, req)
	restate.Set(ctx, "reports", reports)
	return nil
}

func (subnetDriftRecorderObject) List(ctx restate.ObjectSharedContext, _ restate.Void) ([]eventing.DriftReportRequest, error) {
	reports, err := restate.Get[[]eventing.DriftReportRequest](ctx, "reports")
	if err != nil || reports == nil {
		return nil, err
	}
	return reports, nil
}

type fakeSubnetAPI struct {
	mu sync.Mutex

	nextID      string
	observed    map[string]ObservedState
	managedKeys map[string]string

	createCalls int
	readCalls   int
	waitCalls   int
	modifyCalls int
	updateCalls int
	deleteCalls int

	modifyValues []bool

	createFunc   func(context.Context, SubnetSpec) (string, error)
	describeFunc func(context.Context, string) (ObservedState, error)
	deleteFunc   func(context.Context, string) error
	waitFunc     func(context.Context, string) error
	modifyFunc   func(context.Context, string, bool) error
	updateFunc   func(context.Context, string, map[string]string) error
	findFunc     func(context.Context, string) (string, error)

	createAfterApplyErrors []error
	waitErrors             []error
}

func newFakeSubnetAPI() *fakeSubnetAPI {
	return &fakeSubnetAPI{
		nextID:      "subnet-123",
		observed:    map[string]ObservedState{},
		managedKeys: map[string]string{},
	}
}

func (f *fakeSubnetAPI) CreateSubnet(ctx context.Context, spec SubnetSpec) (string, error) {
	if f.createFunc != nil {
		return f.createFunc(ctx, spec)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	id := f.nextID
	if id == "" {
		id = fmt.Sprintf("subnet-%d", f.createCalls)
	}
	tags := map[string]string{"praxis:managed-key": spec.ManagedKey}
	maps.Copy(tags, spec.Tags)
	f.observed[id] = ObservedState{
		SubnetId:            id,
		VpcId:               spec.VpcId,
		CidrBlock:           spec.CidrBlock,
		AvailabilityZone:    spec.AvailabilityZone,
		AvailabilityZoneId:  "use1-az1",
		MapPublicIpOnLaunch: false,
		State:               "available",
		OwnerId:             "123456789012",
		AvailableIpCount:    251,
		Tags:                tags,
	}
	if spec.ManagedKey != "" {
		f.managedKeys[spec.ManagedKey] = id
	}
	if len(f.createAfterApplyErrors) > 0 {
		err := f.createAfterApplyErrors[0]
		f.createAfterApplyErrors = f.createAfterApplyErrors[1:]
		return "", err
	}
	return id, nil
}

func (f *fakeSubnetAPI) DescribeSubnet(ctx context.Context, subnetID string) (ObservedState, error) {
	if f.describeFunc != nil {
		return f.describeFunc(ctx, subnetID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readCalls++
	obs, ok := f.observed[subnetID]
	if !ok {
		return ObservedState{}, &mockAPIError{code: "InvalidSubnetID.NotFound", message: "missing"}
	}
	return cloneObserved(obs), nil
}

func (f *fakeSubnetAPI) DeleteSubnet(ctx context.Context, subnetID string) error {
	if f.deleteFunc != nil {
		return f.deleteFunc(ctx, subnetID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	if _, ok := f.observed[subnetID]; !ok {
		return &mockAPIError{code: "InvalidSubnetID.NotFound", message: "missing"}
	}
	delete(f.observed, subnetID)
	for key, value := range f.managedKeys {
		if value == subnetID {
			delete(f.managedKeys, key)
		}
	}
	return nil
}

func (f *fakeSubnetAPI) WaitUntilAvailable(ctx context.Context, subnetID string) error {
	if f.waitFunc != nil {
		return f.waitFunc(ctx, subnetID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waitCalls++
	if len(f.waitErrors) > 0 {
		err := f.waitErrors[0]
		f.waitErrors = f.waitErrors[1:]
		return err
	}
	obs := f.observed[subnetID]
	obs.State = "available"
	f.observed[subnetID] = obs
	return nil
}

func (f *fakeSubnetAPI) snapshot() drivertest.ProviderSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return drivertest.ProviderSnapshot{
		Creates: f.createCalls, Reads: f.readCalls,
		Updates: f.modifyCalls + f.updateCalls, Deletes: f.deleteCalls,
	}
}

func (f *fakeSubnetAPI) ModifyMapPublicIp(ctx context.Context, subnetID string, enabled bool) error {
	if f.modifyFunc != nil {
		return f.modifyFunc(ctx, subnetID, enabled)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modifyCalls++
	f.modifyValues = append(f.modifyValues, enabled)
	obs, ok := f.observed[subnetID]
	if !ok {
		return &mockAPIError{code: "InvalidSubnetID.NotFound", message: "missing"}
	}
	obs.MapPublicIpOnLaunch = enabled
	f.observed[subnetID] = obs
	return nil
}

func (f *fakeSubnetAPI) UpdateTags(ctx context.Context, subnetID string, tags map[string]string) error {
	if f.updateFunc != nil {
		return f.updateFunc(ctx, subnetID, tags)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateCalls++
	obs, ok := f.observed[subnetID]
	if !ok {
		return &mockAPIError{code: "InvalidSubnetID.NotFound", message: "missing"}
	}
	praxisTags := map[string]string{}
	for key, value := range obs.Tags {
		if len(key) >= 7 && key[:7] == "praxis:" {
			praxisTags[key] = value
		}
	}
	obs.Tags = map[string]string{}
	maps.Copy(obs.Tags, praxisTags)
	maps.Copy(obs.Tags, tags)
	f.observed[subnetID] = obs
	return nil
}

func (f *fakeSubnetAPI) FindByManagedKey(ctx context.Context, managedKey string) (string, error) {
	if f.findFunc != nil {
		return f.findFunc(ctx, managedKey)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.managedKeys[managedKey], nil
}

func (f *fakeSubnetAPI) FindByTags(ctx context.Context, tags map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matches []string
	for id := range f.observed {
		observed := f.observed[id]
		matched := true
		for key, value := range tags {
			if observed.Tags[key] != value {
				matched = false
				break
			}
		}
		if matched {
			matches = append(matches, id)
		}
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("ambiguous lookup")
	}
}

func cloneObserved(obs ObservedState) ObservedState {
	clone := obs
	if obs.Tags != nil {
		clone.Tags = make(map[string]string, len(obs.Tags))
		maps.Copy(clone.Tags, obs.Tags)
	}
	return clone
}

func setupSubnetDriver(t *testing.T, api SubnetAPI) *ingress.Client {
	t.Helper()
	t.Setenv("PRAXIS_ACCOUNT_NAME", "test")
	t.Setenv("PRAXIS_ACCOUNT_REGION", "us-east-1")
	t.Setenv("PRAXIS_ACCOUNT_CREDENTIAL_SOURCE", "static")
	t.Setenv("PRAXIS_ACCOUNT_ACCESS_KEY_ID", "test")
	t.Setenv("PRAXIS_ACCOUNT_SECRET_ACCESS_KEY", "test")

	driver := newGenericSubnetDriverWithFactory(authservice.NewLocalAuthClient(auth.LoadFromEnv()), func(cfg aws.Config) SubnetAPI {
		return api
	})
	env := restatetest.Start(t,
		restate.Reflect(driver),
		restate.Reflect(subnetDriftRecorder{}),
		restate.Reflect(subnetDriftRecorderObject{}),
	)
	return env.Ingress()
}

func pollSubnetEventTypes(t *testing.T, client *ingress.Client, streamKey string, expected ...string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		records, err := ingress.Object[restate.Void, []eventing.DriftReportRequest](client, subnetDriftRecorderObjectServiceName, streamKey, "List").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		typesSeen := make([]string, 0, len(records))
		seen := make(map[string]bool, len(records))
		for _, record := range records {
			typesSeen = append(typesSeen, record.EventType)
			seen[record.EventType] = true
		}
		complete := true
		for _, want := range expected {
			if !seen[want] {
				complete = false
				break
			}
		}
		if complete || time.Now().After(deadline) {
			return typesSeen
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func testSubnetSpec(key, vpcID string, tags map[string]string) SubnetSpec {
	if tags == nil {
		tags = map[string]string{"Name": "public-a"}
	}
	return SubnetSpec{
		Account:          "test",
		Region:           "us-east-1",
		VpcId:            vpcID,
		CidrBlock:        "10.0.1.0/24",
		AvailabilityZone: "us-east-1a",
		Tags:             tags,
		ManagedKey:       key,
	}
}

func TestServiceName(t *testing.T) {
	drv := NewGenericSubnetDriver(nil)
	assert.Equal(t, ServiceName, drv.ServiceName())
}

func TestGenericSubnetCoreLifecycle(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~generic-subnet"
	spec := testSubnetSpec(key, "vpc-123", map[string]string{"Name": "generic-subnet", "env": "test"})

	drivertest.RunCoreLifecycle(t, drivertest.CoreLifecycleFixture[SubnetSpec, SubnetOutputs]{
		Client: client, ServiceName: ServiceName, Key: key, Spec: spec, Snapshot: api.snapshot,
		AssertInputs: func(t *testing.T, inputs SubnetSpec) {
			assert.Equal(t, spec, inputs)
			assert.Equal(t, key, inputs.ManagedKey)
		},
	})
}

func TestGenericSubnetObservedImportLifecycle(t *testing.T) {
	api := newFakeSubnetAPI()
	api.observed["subnet-existing"] = ObservedState{
		SubnetId: "subnet-existing", VpcId: "vpc-123", CidrBlock: "10.0.2.0/24",
		AvailabilityZone: "us-east-1a", AvailabilityZoneId: "use1-az1", State: "available",
		OwnerId: "123456789012", AvailableIpCount: 251,
		Tags: map[string]string{"Name": "existing", "praxis:managed-key": "old-owner"},
	}
	client := setupSubnetDriver(t, api)

	drivertest.RunObservedImportLifecycle(t, drivertest.ObservedImportFixture[SubnetOutputs]{
		Client: client, ServiceName: ServiceName, Key: "us-east-1~subnet-existing",
		Ref: types.ImportRef{ResourceID: "subnet-existing", Account: "test"}, Snapshot: api.snapshot,
	})
}

func TestGenericSubnetRecoversAmbiguousCreateWithoutDuplicate(t *testing.T) {
	api := newFakeSubnetAPI()
	api.createAfterApplyErrors = []error{errors.New("ServiceUnavailable: response lost after CreateSubnet")}
	client := setupSubnetDriver(t, api)
	key := "vpc-123~ambiguous"

	outputs, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(
		t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)),
	)
	require.NoError(t, err)
	assert.Equal(t, "subnet-123", outputs.SubnetId)
	assert.Equal(t, 1, api.snapshot().Creates, "ambiguous create recovery must not create a duplicate subnet")
}

func TestGenericSubnetWaiterRetriesWithoutSecondCreate(t *testing.T) {
	api := newFakeSubnetAPI()
	api.waitErrors = []error{errors.New("RequestLimitExceeded: transient waiter failure")}
	client := setupSubnetDriver(t, api)
	key := "vpc-123~wait-retry"

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(
		t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)),
	)
	require.NoError(t, err)
	assert.Equal(t, 1, api.snapshot().Creates)
	assert.Equal(t, 2, api.waitCalls, "Restate must retry the waiter without replaying CreateSubnet")
}

func TestProvision_CreatesNewSubnet(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	outputs, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", map[string]string{"Name": "public-a", "env": "dev"})))
	require.NoError(t, err)
	assert.Equal(t, "subnet-123", outputs.SubnetId)
	assert.Equal(t, "vpc-123", outputs.VpcId)
	assert.Equal(t, "10.0.1.0/24", outputs.CidrBlock)
	assert.Equal(t, "us-east-1a", outputs.AvailabilityZone)
	assert.Equal(t, 1, api.createCalls)
	assert.Equal(t, 1, api.waitCalls)

	status, err := ingress.Object[restate.Void, types.StatusResponse](client, ServiceName, key, "GetStatus").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.StatusReady, status.Status)
	assert.Equal(t, types.ModeManaged, status.Mode)

	storedOutputs, err := ingress.Object[restate.Void, SubnetOutputs](client, ServiceName, key, "GetOutputs").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, outputs.SubnetId, storedOutputs.SubnetId)
}

func TestProvision_MissingCidrBlockFails(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.CidrBlock = ""

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cidrBlock is required")
}

func TestProvision_MissingRegionFails(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.Region = ""

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "region is required")
	assert.Zero(t, api.snapshot().Creates)
}

func TestProvision_MissingVpcIdFails(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.VpcId = ""

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "vpcId is required")
}

func TestProvision_MissingAvailabilityZoneFails(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.AvailabilityZone = ""

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "availabilityZone is required")
}

func TestProvision_CidrConflictFails(t *testing.T) {
	api := newFakeSubnetAPI()
	api.createFunc = func(ctx context.Context, spec SubnetSpec) (string, error) {
		return "", &mockAPIError{code: "InvalidSubnet.Conflict", message: "overlap"}
	}
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidSubnet.Conflict")
}

func TestProvision_ConflictTaggedSubnetFails(t *testing.T) {
	api := newFakeSubnetAPI()
	api.managedKeys["vpc-123~public-a"] = "subnet-existing"
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already managed by Praxis")
	assert.Equal(t, 0, api.createCalls)
}

func TestProvision_IdempotentReprovision(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)

	out1, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.NoError(t, err)
	out2, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.NoError(t, err)
	assert.Equal(t, out1.SubnetId, out2.SubnetId)
	assert.Equal(t, 1, api.createCalls)
}

func TestProvision_MapPublicIpOnCreate(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.MapPublicIpOnLaunch = true

	outputs, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.NoError(t, err)
	assert.True(t, outputs.MapPublicIpOnLaunch)
	assert.Equal(t, 1, api.modifyCalls)
	assert.Equal(t, []bool{true}, api.modifyValues)
}

func TestProvision_TagUpdate(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", map[string]string{"Name": "public-a", "env": "dev"})))
	require.NoError(t, err)

	_, err = ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", map[string]string{"Name": "public-a", "env": "prod"})))
	require.NoError(t, err)
	assert.Equal(t, 1, api.updateCalls)
	assert.Equal(t, "prod", api.observed["subnet-123"].Tags["env"])
}

func TestImport_ExistingSubnet(t *testing.T) {
	api := newFakeSubnetAPI()
	api.observed["subnet-import"] = ObservedState{
		SubnetId:            "subnet-import",
		VpcId:               "vpc-123",
		CidrBlock:           "10.0.2.0/24",
		AvailabilityZone:    "us-east-1a",
		AvailabilityZoneId:  "use1-az1",
		MapPublicIpOnLaunch: true,
		State:               "available",
		OwnerId:             "123456789012",
		AvailableIpCount:    251,
		Tags:                map[string]string{"Name": "imported"},
	}
	client := setupSubnetDriver(t, api)
	key := "us-east-1~subnet-import"

	outputs, err := ingress.Object[types.ImportRef, SubnetOutputs](client, ServiceName, key, "Import").Request(t.Context(), types.ImportRef{ResourceID: "subnet-import", Account: "test"})
	require.NoError(t, err)
	assert.Equal(t, "subnet-import", outputs.SubnetId)
	assert.True(t, outputs.MapPublicIpOnLaunch)

	status, err := ingress.Object[restate.Void, types.StatusResponse](client, ServiceName, key, "GetStatus").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.ModeObserved, status.Mode)
}

func TestDelete_ObservedModeBlocked(t *testing.T) {
	api := newFakeSubnetAPI()
	api.observed["subnet-import"] = ObservedState{
		SubnetId:         "subnet-import",
		VpcId:            "vpc-123",
		CidrBlock:        "10.0.2.0/24",
		AvailabilityZone: "us-east-1a",
		State:            "available",
		OwnerId:          "123456789012",
		Tags:             map[string]string{"Name": "imported"},
	}
	client := setupSubnetDriver(t, api)
	key := "us-east-1~subnet-import"

	_, err := ingress.Object[types.ImportRef, SubnetOutputs](client, ServiceName, key, "Import").Request(t.Context(), types.ImportRef{ResourceID: "subnet-import", Account: "test"})
	require.NoError(t, err)

	_, err = ingress.Object[restate.Void, restate.Void](client, ServiceName, key, "Delete").Request(t.Context(), restate.Void{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Observed mode")
}

func TestDelete_DependencyViolationFails(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	_, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)))
	require.NoError(t, err)

	api.deleteFunc = func(ctx context.Context, subnetID string) error {
		return &mockAPIError{code: "DependencyViolation", message: "eni exists"}
	}

	_, err = ingress.Object[restate.Void, restate.Void](client, ServiceName, key, "Delete").Request(t.Context(), restate.Void{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dependent resources exist")
}

func TestReconcile_DetectsMapPublicIpDrift(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"
	spec := testSubnetSpec(key, "vpc-123", nil)
	spec.MapPublicIpOnLaunch = true

	outputs, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, spec))
	require.NoError(t, err)

	api.mu.Lock()
	obs := api.observed[outputs.SubnetId]
	obs.MapPublicIpOnLaunch = false
	api.observed[outputs.SubnetId] = obs
	api.mu.Unlock()

	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, result.Drift)
	assert.True(t, result.Correcting)
	assert.Equal(t, 2, api.modifyCalls)
	assert.ElementsMatch(t, []string{eventing.DriftEventDetected, eventing.DriftEventCorrected}, pollSubnetEventTypes(t, client, key, eventing.DriftEventDetected, eventing.DriftEventCorrected))
}

func TestReconcile_ObservedModeReportsOnly(t *testing.T) {
	api := newFakeSubnetAPI()
	api.observed["subnet-import"] = ObservedState{
		SubnetId:            "subnet-import",
		VpcId:               "vpc-123",
		CidrBlock:           "10.0.2.0/24",
		AvailabilityZone:    "us-east-1a",
		AvailabilityZoneId:  "use1-az1",
		MapPublicIpOnLaunch: false,
		State:               "available",
		OwnerId:             "123456789012",
		AvailableIpCount:    251,
		Tags:                map[string]string{"Name": "imported"},
	}
	client := setupSubnetDriver(t, api)
	key := "us-east-1~subnet-import"

	_, err := ingress.Object[types.ImportRef, SubnetOutputs](client, ServiceName, key, "Import").Request(t.Context(), types.ImportRef{ResourceID: "subnet-import", Account: "test"})
	require.NoError(t, err)

	api.mu.Lock()
	obs := api.observed["subnet-import"]
	obs.MapPublicIpOnLaunch = true
	api.observed["subnet-import"] = obs
	api.mu.Unlock()

	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, result.Drift)
	assert.False(t, result.Correcting)
	assert.Equal(t, 0, api.modifyCalls)
	assert.Contains(t, pollSubnetEventTypes(t, client, key, eventing.DriftEventDetected), eventing.DriftEventDetected)
}

func TestReconcile_EmitsExternalDeleteEvent(t *testing.T) {
	api := newFakeSubnetAPI()
	client := setupSubnetDriver(t, api)
	key := "vpc-123~public-a"

	outputs, err := ingress.Object[types.ProvisionRequest, SubnetOutputs](client, ServiceName, key, "Provision").Request(t.Context(), drivertest.ProvisionRequest(t, testSubnetSpec(key, "vpc-123", nil)))
	require.NoError(t, err)

	api.mu.Lock()
	delete(api.observed, outputs.SubnetId)
	api.mu.Unlock()

	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](client, ServiceName, key, "Reconcile").Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.Contains(t, result.Error, "deleted externally")
	assert.True(t, result.ReplacementRequired)
	assert.Equal(t, 1, api.createCalls, "reconcile must not recreate an externally deleted subnet")
	assert.Contains(t, pollSubnetEventTypes(t, client, key, eventing.DriftEventExternalDelete), eventing.DriftEventExternalDelete)
}
