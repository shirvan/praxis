package lambdalayer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	lambdasdk "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLayerErrorClassifiers(t *testing.T) {
	assert.True(t, IsInvalidParameter(&smithy.GenericAPIError{Code: "InvalidParameterValueException"}))
	assert.True(t, IsPolicyNotFound(&smithy.GenericAPIError{Code: "ResourceNotFoundException", Message: "Layer policy missing"}))
	assert.False(t, IsInvalidParameter(nil))
	assert.False(t, IsPolicyNotFound(nil))
}

func TestLayerContent_InvalidBase64(t *testing.T) {
	_, err := layerContent(CodeSpec{ZipFile: "not-valid-base64!!!"})
	assert.ErrorContains(t, err, "decode zipFile")
}

func TestLayerContent_ValidBase64(t *testing.T) {
	content, err := layerContent(CodeSpec{ZipFile: "aGVsbG8="})
	assert.NoError(t, err)
	assert.Equal(t, []byte("hello"), content.ZipFile)
}

func TestRealLayerAPIFindPublishedVersionScansAllPagesWithoutPolicyRead(t *testing.T) {
	marker := newPublicationMarker("us-east-1~shared", "invocation-1")
	description, err := descriptionWithPublicationMarker("managed layer", marker)
	require.NoError(t, err)

	var requests []string
	httpClient := smithyhttp.ClientDoFunc(func(request *http.Request) (*http.Response, error) {
		requests = append(requests, request.URL.RequestURI())
		body := ""
		switch request.URL.Path {
		case "/2018-10-31/layers/shared/versions":
			if request.URL.Query().Get("Marker") == "" {
				body = `{"LayerVersions":[{"Version":1,"Description":"unmarked"}],"NextMarker":"page-2"}`
			} else {
				require.Equal(t, "page-2", request.URL.Query().Get("Marker"))
				encoded, marshalErr := json.Marshal(description)
				require.NoError(t, marshalErr)
				body = `{"LayerVersions":[{"Version":7,"Description":` + string(encoded) + `}]}`
			}
		case "/2018-10-31/layers/shared/versions/7":
			body = `{"LayerArn":"arn:aws:lambda:us-east-1:123456789012:layer:shared","LayerVersionArn":"arn:aws:lambda:us-east-1:123456789012:layer:shared:7","Version":7,"Content":{"CodeSize":42,"CodeSha256":"abc"},"CreatedDate":"2026-01-01T00:00:00.000+0000"}`
		default:
			t.Errorf("unexpected Lambda request %s", request.URL.RequestURI())
			return &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(http.NoBody), Request: request}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})

	client := lambdasdk.NewFromConfig(aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:  httpClient,
	}, func(options *lambdasdk.Options) {
		options.BaseEndpoint = aws.String("https://lambda.test")
		options.RetryMaxAttempts = 1
	})
	outputs, found, err := NewLayerAPI(client).FindPublishedLayerVersion(context.Background(), "shared", marker)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, int64(7), outputs.Version)
	assert.Equal(t, []string{
		"/2018-10-31/layers/shared/versions",
		"/2018-10-31/layers/shared/versions?Marker=page-2",
		"/2018-10-31/layers/shared/versions/7",
	}, requests)
}
