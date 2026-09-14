package orchestrator

import (
	"encoding/json"
	"testing"
	"time"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/shirvan/praxis/internal/core/provider"
	"github.com/shirvan/praxis/internal/drivers/s3"
	"github.com/shirvan/praxis/internal/eventing"
	restatetest "github.com/shirvan/praxis/internal/restatetest"
	"github.com/shirvan/praxis/pkg/types"
)

type standaloneDeleteProbe struct{}

func (standaloneDeleteProbe) ServiceName() string { return "S3Bucket" }

func (standaloneDeleteProbe) Delete(ctx restate.ObjectContext, _ restate.Void) error {
	count, err := restate.Get[int](ctx, "delete-count")
	if err != nil {
		return err
	}
	restate.Set(ctx, "delete-count", count+1)
	return nil
}

func (standaloneDeleteProbe) Import(_ restate.ObjectContext, ref types.ImportRef) (s3.S3BucketOutputs, error) {
	return s3.S3BucketOutputs{
		ARN:        "arn:aws:s3:::" + ref.ResourceID,
		BucketName: ref.ResourceID,
		Region:     "us-east-1",
		DomainName: ref.ResourceID + ".s3.amazonaws.com",
	}, nil
}

func (standaloneDeleteProbe) DeleteCount(ctx restate.ObjectSharedContext, _ restate.Void) (int, error) {
	return restate.Get[int](ctx, "delete-count")
}

func TestResourceOwner_ClaimConflictTransferAndRelease(t *testing.T) {
	env := restatetest.Start(t, restate.Reflect(ResourceEventOwnerObj{}))
	client := env.Ingress()
	ctx := t.Context()

	ownerA := eventing.ResourceEventOwner{
		ResourceKey:  "123456789012~us-east-1~shared",
		StreamKey:    "deployment-a",
		Workspace:    "prod",
		Generation:   1,
		ResourceName: "bucket",
		ResourceKind: "S3Bucket",
	}
	staleOwnerA := ownerA
	identityKey, err := eventing.ResourceIdentityKey(ownerA.ResourceKind, ownerA.ResourceKey)
	require.NoError(t, err)

	claim, err := ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, ownerA)
	require.NoError(t, err)
	assert.True(t, claim.Changed)
	assert.Nil(t, claim.Previous)

	// Re-applying the same logical owner is idempotent and may refresh metadata.
	ownerA.Generation = 2
	claim, err = ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, ownerA)
	require.NoError(t, err)
	assert.True(t, claim.Changed)
	require.NotNil(t, claim.Previous)
	assert.Equal(t, int64(1), claim.Previous.Generation)

	// The same logical owner at an older generation is still stale.
	_, err = ingress.Object[eventing.ResourceEventOwner, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Release",
	).Request(ctx, staleOwnerA)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to release")

	ownerB := ownerA
	ownerB.StreamKey = "deployment-b"
	_, err = ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, ownerB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already owned")

	// A stale owner cannot release the winning claim.
	_, err = ingress.Object[eventing.ResourceEventOwner, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Release",
	).Request(ctx, ownerB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to release")

	renamed := ownerA
	renamed.ResourceName = "renamedBucket"
	_, err = ingress.Object[eventing.ResourceOwnerTransferRequest, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Transfer",
	).Request(ctx, eventing.ResourceOwnerTransferRequest{From: ownerA, To: renamed})
	require.NoError(t, err)

	stored, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(ctx, restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, renamed, *stored)

	_, err = ingress.Object[eventing.ResourceEventOwner, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Release",
	).Request(ctx, renamed)
	require.NoError(t, err)
	stored, err = ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.Nil(t, stored)
}

func TestResourceOwner_ImportPromotionAndClaimRestore(t *testing.T) {
	env := restatetest.Start(t, restate.Reflect(ResourceEventOwnerObj{}))
	client := env.Ingress()
	ctx := t.Context()

	imported := eventing.ResourceEventOwner{
		ResourceKey:  "123456789012~us-east-1~main",
		StreamKey:    "123456789012~us-east-1~main",
		Workspace:    "prod",
		Generation:   0,
		ResourceName: "vpc-123",
		ResourceKind: "VPC",
	}
	identityKey, err := eventing.ResourceIdentityKey(imported.ResourceKind, imported.ResourceKey)
	require.NoError(t, err)
	_, err = ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, imported)
	require.NoError(t, err)

	managed := imported
	managed.StreamKey = "network-prod"
	managed.ResourceName = "mainVpc"
	managed.Generation = 1
	claim, err := ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, managed)
	require.NoError(t, err)
	require.NotNil(t, claim.Previous)
	assert.Equal(t, imported, *claim.Previous)

	_, err = ingress.Object[eventing.ResourceOwnerRestoreRequest, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Restore",
	).Request(ctx, eventing.ResourceOwnerRestoreRequest{Expected: managed, Previous: claim.Previous})
	require.NoError(t, err)

	stored, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(ctx, restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, imported, *stored)
}

func TestResourceOwner_DeleteStandaloneSerializesOwnershipAndRejectsManaged(t *testing.T) {
	providers, err := provider.NewRegistryWithAdapters(provider.NewS3AdapterWithAuth(nil))
	require.NoError(t, err)
	env := restatetest.Start(t,
		restate.Reflect(NewResourceEventOwnerObj(providers)),
		restate.Reflect(standaloneDeleteProbe{}),
	)
	client := env.Ingress()
	ctx := t.Context()
	resourceKey := "123456789012~standalone"
	identityKey, err := eventing.ResourceIdentityKey("S3Bucket", resourceKey)
	require.NoError(t, err)
	standalone := eventing.ResourceEventOwner{
		ResourceKey: resourceKey, StreamKey: resourceKey, Generation: 0,
		ResourceName: "standalone", ResourceKind: "S3Bucket",
	}
	imported, err := ingress.Object[StandaloneImportRequest, types.ImportResponse](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "ImportStandalone",
	).Request(ctx, StandaloneImportRequest{
		Owner: standalone, Account: "prod",
		Ref: types.ImportRef{ResourceID: "standalone", Account: "prod"},
	})
	require.NoError(t, err)
	assert.Equal(t, resourceKey, imported.Key)
	assert.Equal(t, types.StatusReady, imported.Status)
	assert.Equal(t, "standalone", imported.Outputs["bucketName"])

	_, err = ingress.Object[types.DeleteResourceRequest, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "DeleteStandalone",
	).Request(ctx, types.DeleteResourceRequest{Kind: "S3Bucket", Key: resourceKey})
	require.NoError(t, err)
	stored, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Get",
	).Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.Nil(t, stored)
	count, err := ingress.Object[restate.Void, int](client, "S3Bucket", resourceKey, "DeleteCount").Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	managed := standalone
	managed.StreamKey = "deployment-a"
	managed.ResourceName = "bucket"
	managed.Generation = 1
	_, err = ingress.Object[eventing.ResourceEventOwner, eventing.ResourceOwnerClaimResult](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "Claim",
	).Request(ctx, managed)
	require.NoError(t, err)
	_, err = ingress.Object[types.DeleteResourceRequest, restate.Void](
		client, eventing.ResourceEventOwnerServiceName, identityKey, "DeleteStandalone",
	).Request(ctx, types.DeleteResourceRequest{Kind: "S3Bucket", Key: resourceKey})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "managed by deployment")
	count, err = ingress.Object[restate.Void, int](client, "S3Bucket", resourceKey, "DeleteCount").Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestResourceIdentityKey_SeparatesKindsWithSameDriverKey(t *testing.T) {
	key := "123456789012~us-east-1~shared"
	bucket, err := eventing.ResourceIdentityKey("S3Bucket", key)
	require.NoError(t, err)
	vpc, err := eventing.ResourceIdentityKey("VPC", key)
	require.NoError(t, err)
	assert.NotEqual(t, bucket, vpc)
}

func TestDeploymentInit_ClaimsIdentityAcrossDeploymentsAndAccounts(t *testing.T) {
	env := restatetest.Start(t,
		restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(DeploymentStateObj{}),
	)
	client := env.Ingress()
	ctx := t.Context()

	resource := PlanResource{
		Name:          "bucket",
		Kind:          "S3Bucket",
		DriverService: "S3Bucket",
		Account:       "prod",
		AccountID:     "123456789012",
		Key:           "123456789012~shared-bucket",
		Spec: json.RawMessage(`{
			"apiVersion":"praxis.io/alpha",
			"kind":"S3Bucket",
			"metadata":{"name":"shared-bucket"},
			"spec":{"region":"us-east-1","bucketName":"shared-bucket"}
		}`),
	}
	planA := DeploymentPlan{
		Key:       "deployment-a",
		Account:   "prod",
		AccountID: "123456789012",
		Resources: []PlanResource{resource},
		CreatedAt: time.Now().UTC(),
	}
	generation, err := ingress.Object[DeploymentPlan, int64](
		client, DeploymentStateServiceName, planA.Key, "InitDeployment",
	).Request(ctx, planA)
	require.NoError(t, err)
	assert.Equal(t, int64(1), generation)

	planB := planA
	planB.Key = "deployment-b"
	_, err = ingress.Object[DeploymentPlan, int64](
		client, DeploymentStateServiceName, planB.Key, "InitDeployment",
	).Request(ctx, planB)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already owned")

	stateB, err := ingress.Object[restate.Void, *DeploymentState](
		client, DeploymentStateServiceName, planB.Key, "GetState",
	).Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.Nil(t, stateB, "a conflicting deployment must not commit state")

	// The same provider-native name in a different AWS account is independent.
	planC := planA
	planC.Key = "deployment-c"
	planC.Account = "staging"
	planC.AccountID = "210987654321"
	planC.Resources = append([]PlanResource(nil), planA.Resources...)
	planC.Resources[0].Account = "staging"
	planC.Resources[0].AccountID = "210987654321"
	planC.Resources[0].Key = "210987654321~shared-bucket"
	_, err = ingress.Object[DeploymentPlan, int64](
		client, DeploymentStateServiceName, planC.Key, "InitDeployment",
	).Request(ctx, planC)
	require.NoError(t, err)
}

func TestDeploymentInit_PreservesPendingRemovalAcrossFailedReapply(t *testing.T) {
	env := restatetest.Start(t,
		restate.Reflect(ResourceEventOwnerObj{}),
		restate.Reflect(DeploymentStateObj{}),
	)
	client := env.Ingress()
	ctx := t.Context()
	createdAt := time.Now().UTC()

	old := PlanResource{
		Name: "bucket", Kind: "S3Bucket", DriverService: "S3Bucket",
		Account: "prod", AccountID: "123456789012", Key: "123456789012~old-bucket",
		Spec: json.RawMessage(`{"apiVersion":"praxis.io/alpha","kind":"S3Bucket","metadata":{"name":"old-bucket"},"spec":{"region":"us-east-1","bucketName":"old-bucket"}}`),
	}
	current := old
	current.Key = "123456789012~current-bucket"
	current.Spec = json.RawMessage(`{"apiVersion":"praxis.io/alpha","kind":"S3Bucket","metadata":{"name":"current-bucket"},"spec":{"region":"us-east-1","bucketName":"current-bucket"}}`)

	init := func(plan DeploymentPlan) int64 {
		generation, err := ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, "removal-retry", "InitDeployment").Request(ctx, plan)
		require.NoError(t, err)
		return generation
	}
	finalizeFailed := func() {
		_, err := ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, "removal-retry", "Finalize").Request(ctx, FinalizeRequest{Status: types.DeploymentFailed, UpdatedAt: time.Now().UTC()})
		require.NoError(t, err)
	}

	require.Equal(t, int64(1), init(DeploymentPlan{Key: "removal-retry", Account: "prod", AccountID: "123456789012", Resources: []PlanResource{old}, CreatedAt: createdAt}))
	finalizeFailed()
	require.Equal(t, int64(2), init(DeploymentPlan{Key: "removal-retry", Account: "prod", AccountID: "123456789012", Resources: []PlanResource{current}, RemoveMissing: true, OrphanRemoved: true, CreatedAt: createdAt.Add(time.Second)}))

	state, err := ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, "removal-retry", "GetState").Request(ctx, restate.Void{})
	require.NoError(t, err)
	require.Len(t, state.PendingRemovals, 1)
	assert.Equal(t, old.Key, state.PendingRemovals[0].Resource.Key)
	assert.Equal(t, int64(1), state.PendingRemovals[0].Owner.Generation)
	assert.True(t, state.PendingRemovals[0].Orphan)

	oldIdentity, err := eventing.ResourceIdentityKey(old.Kind, old.Key)
	require.NoError(t, err)
	owner, err := ingress.Object[restate.Void, *eventing.ResourceEventOwner](client, eventing.ResourceEventOwnerServiceName, oldIdentity, "Get").Request(ctx, restate.Void{})
	require.NoError(t, err)
	require.NotNil(t, owner, "failed cleanup must retain the old ownership claim")

	finalizeFailed()
	require.Equal(t, int64(3), init(DeploymentPlan{Key: "removal-retry", Account: "prod", AccountID: "123456789012", Resources: []PlanResource{current}, RemoveMissing: true, CreatedAt: createdAt.Add(2 * time.Second)}))
	state, err = ingress.Object[restate.Void, *DeploymentState](client, DeploymentStateServiceName, "removal-retry", "GetState").Request(ctx, restate.Void{})
	require.NoError(t, err)
	require.Len(t, state.PendingRemovals, 1, "failed cleanup must survive a later re-apply")
	assert.Equal(t, old.Key, state.PendingRemovals[0].Resource.Key)
	assert.Equal(t, int64(1), state.PendingRemovals[0].Owner.Generation)
}

func TestDeploymentBeginDelete_ConsumesOnlyApplyCancellation(t *testing.T) {
	env := restatetest.Start(t, restate.Reflect(ResourceEventOwnerObj{}), restate.Reflect(DeploymentStateObj{}))
	client := env.Ingress()
	ctx := t.Context()
	plan := DeploymentPlan{
		Key: "delete-cancel", Account: "prod", AccountID: "123456789012", CreatedAt: time.Now().UTC(),
		Resources: []PlanResource{{
			Name: "bucket", Kind: "S3Bucket", DriverService: "S3Bucket", Account: "prod", AccountID: "123456789012", Key: "123456789012~delete-cancel",
			Spec: json.RawMessage(`{"apiVersion":"praxis.io/alpha","kind":"S3Bucket","metadata":{"name":"delete-cancel"},"spec":{"region":"us-east-1","bucketName":"delete-cancel"}}`),
		}},
	}
	_, err := ingress.Object[DeploymentPlan, int64](client, DeploymentStateServiceName, "delete-cancel", "InitDeployment").Request(ctx, plan)
	require.NoError(t, err)
	_, err = ingress.Object[restate.Void, restate.Void](client, DeploymentStateServiceName, "delete-cancel", "RequestCancel").Request(ctx, restate.Void{})
	require.NoError(t, err)
	_, err = ingress.Object[FinalizeRequest, restate.Void](client, DeploymentStateServiceName, "delete-cancel", "Finalize").Request(ctx, FinalizeRequest{Status: types.DeploymentCancelled, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)

	state, err := ingress.Object[BeginDeleteRequest, *DeploymentState](client, DeploymentStateServiceName, "delete-cancel", "BeginDelete").Request(ctx, BeginDeleteRequest{Generation: 1, UpdatedAt: time.Now().UTC()})
	require.NoError(t, err)
	assert.Equal(t, types.DeploymentDeleting, state.Status)
	assert.False(t, state.Cancelled)

	_, err = ingress.Object[restate.Void, restate.Void](client, DeploymentStateServiceName, "delete-cancel", "RequestCancel").Request(ctx, restate.Void{})
	require.NoError(t, err)
	cancelled, err := ingress.Object[restate.Void, bool](client, DeploymentStateServiceName, "delete-cancel", "IsCancelled").Request(ctx, restate.Void{})
	require.NoError(t, err)
	assert.True(t, cancelled, "a cancellation after BeginDelete must still cancel the delete operation")
}
