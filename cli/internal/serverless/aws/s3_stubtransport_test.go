package aws

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// stubbedAWSRoundTripper answers every AWS SDK request in-process with the
// given handler, so tests that build real SDK clients from AWSProvider.cfg
// never touch the network.
type stubbedAWSRoundTripper struct {
	handler http.Handler
}

func (s stubbedAWSRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	s.handler.ServeHTTP(recorder, req)

	return recorder.Result(), nil
}

// newProviderWithStubbedAWSHTTP returns a provider whose aws.Config sends
// every request to handler. Retries are off so a failing stub fails fast.
func newProviderWithStubbedAWSHTTP(t *testing.T, handler http.HandlerFunc) *AWSProvider {
	t.Helper()

	provider := NewAWSProvider(false)
	provider.accountID = "123456789012"
	provider.cfg = aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIDSTUBBED", "stubbed-secret", ""),
		HTTPClient:  &http.Client{Transport: stubbedAWSRoundTripper{handler: handler}},
		Retryer: func() aws.Retryer {
			return aws.NopRetryer{}
		},
	}

	return provider
}

// failEveryAWSRequest is a stub handler that answers every call with a 500.
func failEveryAWSRequest(writer http.ResponseWriter, _ *http.Request) {
	writer.WriteHeader(http.StatusInternalServerError)
}
