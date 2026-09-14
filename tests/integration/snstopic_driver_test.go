//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	snssdk "github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	restate "github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"

	"github.com/shirvan/praxis/internal/drivers/snstopic"
	"github.com/shirvan/praxis/pkg/types"
)

func TestSNSTopic_Provision(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)

	outputs, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, snstopic.SNSTopicSpec{
		Account:     integrationAccountName,
		Region:      "us-east-1",
		TopicName:   topicName,
		DisplayName: "Test Topic",
		Tags:        map[string]string{"env": "test"},
	}))
	require.NoError(t, err)
	assert.Equal(t, topicName, outputs.TopicName)
	assert.NotEmpty(t, outputs.TopicArn)
	assert.Contains(t, outputs.TopicArn, topicName)

	// Verify topic exists in Moto
	attrs, err := snsClient.GetTopicAttributes(context.Background(), &snssdk.GetTopicAttributesInput{
		TopicArn: aws.String(outputs.TopicArn),
	})
	require.NoError(t, err)
	assert.Equal(t, "Test Topic", attrs.Attributes["DisplayName"])
}

func TestSNSTopic_Provision_Idempotent(t *testing.T) {
	client, _ := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)
	spec := snstopic.SNSTopicSpec{
		Account:     integrationAccountName,
		Region:      "us-east-1",
		TopicName:   topicName,
		DisplayName: "Test Topic",
	}

	out1, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.NoError(t, err)

	out2, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.NoError(t, err)

	assert.Equal(t, out1.TopicArn, out2.TopicArn)
	assert.Equal(t, out1.TopicName, out2.TopicName)
}

func TestSNSTopic_ProvisionFIFOAndRejectsImmutableTypeChange(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t) + ".fifo"
	key := fmt.Sprintf("us-east-1~%s", topicName)
	spec := snstopic.SNSTopicSpec{
		Account: integrationAccountName, Region: "us-east-1", TopicName: topicName,
		FifoTopic: true, ContentBasedDeduplication: true,
	}
	outputs, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.NoError(t, err)

	attributes, err := snsClient.GetTopicAttributes(context.Background(), &snssdk.GetTopicAttributesInput{
		TopicArn: aws.String(outputs.TopicArn),
	})
	require.NoError(t, err)
	assert.Equal(t, "true", attributes.Attributes["FifoTopic"])
	assert.Equal(t, "true", attributes.Attributes["ContentBasedDeduplication"])

	spec.FifoTopic = false
	spec.ContentBasedDeduplication = false
	_, err = ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, spec))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "fifoTopic is immutable")
}

func TestSNSTopic_Import(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)

	// Create topic directly in Moto
	created, err := snsClient.CreateTopic(context.Background(), &snssdk.CreateTopicInput{
		Name: aws.String(topicName),
	})
	require.NoError(t, err)

	key := fmt.Sprintf("us-east-1~%s", topicName)
	outputs, err := ingress.Object[types.ImportRef, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Import",
	).Request(t.Context(), types.ImportRef{
		ResourceID: aws.ToString(created.TopicArn),
		Mode:       types.ModeObserved,
		Account:    integrationAccountName,
	})
	require.NoError(t, err)
	assert.Equal(t, topicName, outputs.TopicName)
	assert.Equal(t, aws.ToString(created.TopicArn), outputs.TopicArn)

	// Verify status is observed after import
	status, err := ingress.Object[restate.Void, types.StatusResponse](
		client, snstopic.ServiceName, key, "GetStatus",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.ModeObserved, status.Mode)
}

func TestSNSTopic_Delete(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)

	outputs, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, snstopic.SNSTopicSpec{
		Account:   integrationAccountName,
		Region:    "us-east-1",
		TopicName: topicName,
	}))
	require.NoError(t, err)

	_, err = ingress.Object[restate.Void, restate.Void](
		client, snstopic.ServiceName, key, "Delete",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)

	// Verify topic is gone
	_, err = snsClient.GetTopicAttributes(context.Background(), &snssdk.GetTopicAttributesInput{
		TopicArn: aws.String(outputs.TopicArn),
	})
	require.Error(t, err, "topic should be deleted from Moto")
}

func TestSNSTopic_DeleteRejectsExistingSubscription(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)
	outputs, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, snstopic.SNSTopicSpec{
		Account: integrationAccountName, Region: "us-east-1", TopicName: topicName,
	}))
	require.NoError(t, err)

	queueSuffix := topicName
	if len(queueSuffix) > 30 {
		queueSuffix = queueSuffix[len(queueSuffix)-30:]
	}
	queueARN := createSQSQueueARNDirect(t, "topic-delete-boundary-"+queueSuffix)
	subscription, err := snsClient.Subscribe(context.Background(), &snssdk.SubscribeInput{
		TopicArn: aws.String(outputs.TopicArn), Protocol: aws.String("sqs"), Endpoint: aws.String(queueARN),
		ReturnSubscriptionArn: true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, aws.ToString(subscription.SubscriptionArn))

	_, err = ingress.Object[restate.Void, restate.Void](
		client, snstopic.ServiceName, key, "Delete",
	).Request(t.Context(), restate.Void{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "subscriptions exist")

	_, err = snsClient.GetTopicAttributes(context.Background(), &snssdk.GetTopicAttributesInput{
		TopicArn: aws.String(outputs.TopicArn),
	})
	require.NoError(t, err, "a rejected delete must leave the topic intact")
	_, err = snsClient.GetSubscriptionAttributes(context.Background(), &snssdk.GetSubscriptionAttributesInput{
		SubscriptionArn: subscription.SubscriptionArn,
	})
	require.NoError(t, err, "a rejected topic delete must not cascade-delete the subscription")
}

func TestSNSTopicDelete_ObservedModeBlocked(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)

	// Create topic directly in Moto
	created, err := snsClient.CreateTopic(context.Background(), &snssdk.CreateTopicInput{
		Name: aws.String(topicName),
	})
	require.NoError(t, err)

	key := fmt.Sprintf("us-east-1~%s", topicName)
	_, err = ingress.Object[types.ImportRef, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Import",
	).Request(t.Context(), types.ImportRef{ResourceID: aws.ToString(created.TopicArn), Account: integrationAccountName})
	require.NoError(t, err)

	_, err = ingress.Object[restate.Void, restate.Void](
		client, snstopic.ServiceName, key, "Delete",
	).Request(t.Context(), restate.Void{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Observed mode")
}

func TestSNSTopic_Reconcile_DetectsDisplayNameDrift(t *testing.T) {
	client, snsClient := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)

	// Provision with DisplayName
	outputs, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, snstopic.SNSTopicSpec{
		Account:     integrationAccountName,
		Region:      "us-east-1",
		TopicName:   topicName,
		DisplayName: "Original Name",
	}))
	require.NoError(t, err)

	// Introduce drift: change display name directly via SNS API
	_, err = snsClient.SetTopicAttributes(context.Background(), &snssdk.SetTopicAttributesInput{
		TopicArn:       aws.String(outputs.TopicArn),
		AttributeName:  aws.String("DisplayName"),
		AttributeValue: aws.String("Drifted Name"),
	})
	require.NoError(t, err)

	// Trigger reconcile
	result, err := ingress.Object[types.ReconcileRequest, types.ReconcileResult](
		client, snstopic.ServiceName, key, "Reconcile",
	).Request(t.Context(), types.ReconcileRequest{})
	require.NoError(t, err)
	assert.True(t, result.Drift, "drift should be detected")
	assert.True(t, result.Correcting, "managed mode should correct drift")

	// Verify the display name was restored to the desired value
	attrs, err := snsClient.GetTopicAttributes(context.Background(), &snssdk.GetTopicAttributesInput{
		TopicArn: aws.String(outputs.TopicArn),
	})
	require.NoError(t, err)
	assert.Equal(t, "Original Name", attrs.Attributes["DisplayName"], "display name should be restored to desired value")
}

func TestSNSTopic_GetStatus(t *testing.T) {
	client, _ := setupSNSTopicDriver(t)
	topicName := uniqueTopicName(t)
	key := fmt.Sprintf("us-east-1~%s", topicName)

	_, err := ingress.Object[types.ProvisionRequest, snstopic.SNSTopicOutputs](
		client, snstopic.ServiceName, key, "Provision",
	).Request(t.Context(), provisionRequest(t, snstopic.SNSTopicSpec{
		Account:   integrationAccountName,
		Region:    "us-east-1",
		TopicName: topicName,
	}))
	require.NoError(t, err)

	status, err := ingress.Object[restate.Void, types.StatusResponse](
		client, snstopic.ServiceName, key, "GetStatus",
	).Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	assert.Equal(t, types.StatusReady, status.Status)
	assert.Equal(t, types.ModeManaged, status.Mode)
	assert.Greater(t, status.Generation, int64(0))
}
