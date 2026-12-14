package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"

	"github.com/aynaash/nextdeploy/v3/shared"
)

// applySliceTestAccountID is the account every provider built by the helpers in
// this file talks to.
const applySliceTestAccountID = "acc123"

// newApplySliceProvider builds a CloudflareProvider with every field spelled
// out, so a new field on the struct shows up here instead of silently
// defaulting in tests. client may be nil for tests that never reach the API.
func newApplySliceProvider(client *cloudflare.Client, apiToken string) *CloudflareProvider {
	return &CloudflareProvider{
		log:                 shared.PackageLogger("test", ""),
		cf:                  client,
		cfUpload:            nil,
		r2s3:                nil,
		accountID:           applySliceTestAccountID,
		workersSubdomain:    "",
		apiToken:            apiToken,
		apiTokenID:          "",
		r2AccessKey:         "",
		r2SecretKey:         "",
		r2ParentKeyID:       "",
		environment:         "",
		provisioned:         nil,
		consumersWired:      false,
		bundleSizeKB:        0,
		bundleGzipKB:        0,
		assetsCompletionJWT: "",
		assetsBasePath:      "",
		canaryPercent:       0,
		pendingRelease:      nil,
		fullAssetSync:       false,
		stubSmokePaths:      nil,
		pendingSecrets:      nil,

		staleSecretsChecked:  false,
		staleSecretsToDelete: nil,
		readOnly:             nil,
	}
}

// newApplySliceServerProvider starts an httptest server for handler and returns
// a provider whose SDK client points at it (no retries, so failures surface
// immediately). The API token is left empty so state sync stays off; set
// p.apiToken in tests that exercise the cfstate manifest.
func newApplySliceServerProvider(t *testing.T, handler http.Handler) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	client := cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)

	return newApplySliceProvider(client, "")
}

// writeApplySliceJSON writes body as JSON, turning an encode failure into a 500
// so the client under test sees a broken response instead of a silent one.
func writeApplySliceJSON(writer http.ResponseWriter, status int, body any) {
	writer.Header().Set("Content-Type", "application/json")

	payload, err := json.Marshal(body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)

		return
	}

	writer.WriteHeader(status)

	_, err = writer.Write(payload)
	if err != nil {
		return
	}
}

// applySliceErrorEnvelope is a Cloudflare v4 error body with a single error entry.
func applySliceErrorEnvelope(code int, message string) map[string]any {
	return map[string]any{
		"success":  false,
		"errors":   []map[string]any{{"code": code, "message": message}},
		"messages": []any{},
		"result":   nil,
	}
}

// applySliceSuccessEnvelope is a Cloudflare v4 success body wrapping result.
func applySliceSuccessEnvelope(result any) map[string]any {
	return map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result}
}
