package aws

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

const testSecretsAppName = "shop"

var (
	errTestPlainDeletion = errors.New("marked for deletion")
	errTestMutateFailed  = errors.New("mutate failed")
)

func TestSecretsEqual(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a, b map[string]string
		want bool
	}{
		{"both nil", nil, nil, true},
		{"nil and empty", nil, map[string]string{}, true},
		{"empty equal", map[string]string{}, map[string]string{}, true},
		{"same content", map[string]string{"k": "v"}, map[string]string{"k": "v"}, true},
		{"len differs", map[string]string{"k": "v"}, map[string]string{"k": "v", "x": "y"}, false},
		{"value differs", map[string]string{"k": "v"}, map[string]string{"k": "w"}, false},
		{"key missing", map[string]string{"k": "v"}, map[string]string{"x": "v"}, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := secretsEqual(testCase.a, testCase.b); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestSanitizeTagValue(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", secretsManagerTagValueMaxLen+10)

	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"empty becomes unknown", "", "unknown"},
		{"short kept", "arn:aws:iam::1:user/me", "arn:aws:iam::1:user/me"},
		{"exact limit kept", long[:secretsManagerTagValueMaxLen], long[:secretsManagerTagValueMaxLen]},
		{"long truncated", long, long[:secretsManagerTagValueMaxLen]},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := sanitizeTagValue(testCase.value); got != testCase.want {
				t.Errorf("sanitizeTagValue = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestIsSecretMarkedForDeletion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errTestPlainDeletion, false},
		{"invalid request other reason", &smtypes.InvalidRequestException{Message: new("bad version")}, false},
		{
			"invalid request deletion",
			&smtypes.InvalidRequestException{Message: new("secret is marked for deletion")},
			true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isSecretMarkedForDeletion(testCase.err); got != testCase.want {
				t.Errorf("isSecretMarkedForDeletion = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestSecretUpdateInputKMSKey(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)

	updateIn := prov.secretUpdateInput("name", "{}")
	if updateIn.KmsKeyId != nil {
		t.Errorf("KmsKeyId = %v, want nil without configured key", *updateIn.KmsKeyId)
	}

	prov.secretsKmsKeyID = "alias/nd"

	updateIn = prov.secretUpdateInput("name", "{}")
	if updateIn.KmsKeyId == nil || *updateIn.KmsKeyId != "alias/nd" {
		t.Errorf("KmsKeyId = %v, want alias/nd", updateIn.KmsKeyId)
	}

	if *updateIn.SecretId != "name" || *updateIn.SecretString != "{}" {
		t.Errorf("unexpected input %+v", updateIn)
	}
}

func TestAuditTags(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)
	prov.callerArn = "arn:aws:iam::1:user/dev"

	tags := map[string]string{}
	for _, tag := range prov.auditTags() {
		tags[*tag.Key] = *tag.Value
	}

	if tags["LastDeployedBy"] != "arn:aws:iam::1:user/dev" {
		t.Errorf("LastDeployedBy = %q", tags["LastDeployedBy"])
	}

	if tags["ManagedBy"] != "nextdeploy" {
		t.Errorf("ManagedBy = %q", tags["ManagedBy"])
	}

	if tags["LastGitCommit"] == "" || tags["LastDeployedAt"] == "" {
		t.Errorf("missing tags: %v", tags)
	}
}

// secretValueResponse is a GetSecretValue success body.
func secretValueResponse(t *testing.T, version string, secrets map[string]string) fakeAWSResponse {
	t.Helper()

	body := map[string]any{"Name": "n", "VersionId": version}

	if secrets != nil {
		encoded, err := json.Marshal(secrets)
		if err != nil {
			t.Fatalf("marshal secrets: %v", err)
		}

		body["SecretString"] = string(encoded)
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
		Body:    string(encoded),
	}
}

func jsonOK() fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
		Body:    "{}",
	}
}

// writtenSecret decodes the SecretString of an UpdateSecret/CreateSecret call.
func writtenSecret(t *testing.T, req *fakeAWSRequest) map[string]string {
	t.Helper()

	var payload struct {
		SecretString string `json:"SecretString"`
	}

	err := json.Unmarshal([]byte(req.Body), &payload)
	if err != nil {
		t.Fatalf("decode request body %q: %v", req.Body, err)
	}

	out := map[string]string{}

	err = json.Unmarshal([]byte(payload.SecretString), &out)
	if err != nil {
		t.Fatalf("decode secret string %q: %v", payload.SecretString, err)
	}

	return out
}

func TestGetSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		resp    fakeAWSResponse
		want    map[string]string
		wantErr string
	}{
		{
			name:    "missing secret is empty",
			resp:    jsonAWSError("ResourceNotFoundException", "nope"),
			want:    map[string]string{},
			wantErr: "",
		},
		{
			name: "values decoded",
			resp: fakeAWSResponse{
				Status:  http.StatusOK,
				Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
				Body:    `{"VersionId":"v1","SecretString":"{\"A\":\"1\"}"}`,
			},
			want:    map[string]string{"A": "1"},
			wantErr: "",
		},
		{
			name:    "no secret string",
			resp:    fakeAWSResponse{Status: http.StatusOK, Headers: nil, Body: `{"VersionId":"v1"}`},
			want:    map[string]string{},
			wantErr: "",
		},
		{
			name:    "json null",
			resp:    fakeAWSResponse{Status: http.StatusOK, Headers: nil, Body: `{"VersionId":"v1","SecretString":"null"}`},
			want:    map[string]string{},
			wantErr: "",
		},
		{
			name:    "invalid json",
			resp:    fakeAWSResponse{Status: http.StatusOK, Headers: nil, Body: `{"VersionId":"v1","SecretString":"{"}`},
			want:    nil,
			wantErr: "unmarshal secret nextdeploy/apps/shop/production",
		},
		{
			name:    "service error",
			resp:    jsonAWSError("AccessDeniedException", "denied"),
			want:    nil,
			wantErr: "fetch secret nextdeploy/apps/shop/production",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GetSecretValue", testCase.resp)

			got, err := endpoint.provider().GetSecrets(t.Context(), testSecretsAppName)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
				}

				if got != nil {
					t.Errorf("got %v with error, want nil map", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("GetSecrets: %v", err)
			}

			if !secretsEqual(got, testCase.want) || got == nil {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestSetSecretWritesMergedMap(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{"OLD": "x"}))
	endpoint.sequence("UpdateSecret", jsonOK())
	endpoint.sequence("TagResource", jsonOK())

	prov := endpoint.provider()
	prov.environment = "staging"

	err := prov.SetSecret(t.Context(), testSecretsAppName, "NEW", "y")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	updates := endpoint.calls("UpdateSecret")
	if len(updates) != 1 {
		t.Fatalf("UpdateSecret calls = %d, want 1", len(updates))
	}

	if !strings.Contains(updates[0].Body, `"SecretId":"nextdeploy/apps/shop/staging"`) {
		t.Errorf("UpdateSecret body %s does not target the staging secret", updates[0].Body)
	}

	got := writtenSecret(t, &updates[0])
	if !secretsEqual(got, map[string]string{"OLD": "x", "NEW": "y"}) {
		t.Errorf("written secret = %v", got)
	}

	if len(endpoint.calls("GetSecretValue")) != 2 {
		t.Errorf("GetSecretValue calls = %d, want 2 (read + CAS re-check)", len(endpoint.calls("GetSecretValue")))
	}

	if len(endpoint.calls("TagResource")) != 1 {
		t.Errorf("TagResource calls = %d, want 1", len(endpoint.calls("TagResource")))
	}
}

func TestSetSecretGivesUpUnderContention(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)

	version := 0

	endpoint.handle("GetSecretValue", func(fakeAWSRequest) fakeAWSResponse {
		version++

		return secretValueResponse(t, "v"+strings.Repeat("x", version), map[string]string{})
	})

	err := endpoint.provider().SetSecret(t.Context(), testSecretsAppName, "K", "V")
	if !errors.Is(err, errSecretsConcurrentWriters) {
		t.Fatalf("err = %v, want errSecretsConcurrentWriters", err)
	}

	if got := len(endpoint.calls("GetSecretValue")); got != 2*secretsMutateMaxAttempts {
		t.Errorf("GetSecretValue calls = %d, want %d", got, 2*secretsMutateMaxAttempts)
	}

	if len(endpoint.calls("UpdateSecret")) != 0 {
		t.Error("UpdateSecret must not be called when every CAS check fails")
	}
}

func TestSetSecretFetchErrors(t *testing.T) {
	t.Parallel()

	t.Run("first fetch", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GetSecretValue", jsonAWSError("AccessDeniedException", "denied"))

		err := endpoint.provider().SetSecret(t.Context(), testSecretsAppName, "K", "V")
		if err == nil || !strings.Contains(err.Error(), "fetch secret") {
			t.Fatalf("err = %v, want fetch error", err)
		}
	})

	t.Run("cas re-check", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GetSecretValue",
			secretValueResponse(t, "v1", map[string]string{}),
			jsonAWSError("AccessDeniedException", "denied"),
		)

		err := endpoint.provider().SetSecret(t.Context(), testSecretsAppName, "K", "V")
		if err == nil || !strings.Contains(err.Error(), "fetch secret") {
			t.Fatalf("err = %v, want fetch error", err)
		}
	})
}

func TestMutateSecretsPropagatesMutatorError(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{}))

	err := endpoint.provider().mutateSecrets(t.Context(), testSecretsAppName, func(map[string]string) (bool, error) {
		return false, errTestMutateFailed
	})
	if !errors.Is(err, errTestMutateFailed) {
		t.Fatalf("err = %v, want mutator error", err)
	}
}

func TestUnsetSecret(t *testing.T) {
	t.Parallel()

	t.Run("absent key is a no-op", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{"A": "1"}))

		err := endpoint.provider().UnsetSecret(t.Context(), testSecretsAppName, "MISSING")
		if err != nil {
			t.Fatalf("UnsetSecret: %v", err)
		}

		if len(endpoint.calls("UpdateSecret")) != 0 || len(endpoint.calls("GetSecretValue")) != 1 {
			t.Errorf("unexpected calls: %v", endpoint.keys())
		}
	})

	t.Run("present key removed", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{"A": "1", "B": "2"}))
		endpoint.sequence("UpdateSecret", jsonOK())
		endpoint.sequence("TagResource", jsonOK())

		err := endpoint.provider().UnsetSecret(t.Context(), testSecretsAppName, "A")
		if err != nil {
			t.Fatalf("UnsetSecret: %v", err)
		}

		updates := endpoint.calls("UpdateSecret")
		if len(updates) != 1 {
			t.Fatalf("UpdateSecret calls = %d, want 1", len(updates))
		}

		if got := writtenSecret(t, &updates[0]); !secretsEqual(got, map[string]string{"B": "2"}) {
			t.Errorf("written secret = %v", got)
		}
	})
}

func TestUpdateSecretsSkipsUnchanged(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{"A": "1"}))

	err := endpoint.provider().UpdateSecrets(t.Context(), testSecretsAppName, map[string]string{"A": "1"})
	if err != nil {
		t.Fatalf("UpdateSecrets: %v", err)
	}

	if len(endpoint.calls("UpdateSecret")) != 0 {
		t.Errorf("UpdateSecret called for an unchanged map: %v", endpoint.keys())
	}
}

func TestUpdateSecretsWritePaths(t *testing.T) {
	t.Parallel()

	notFound := jsonAWSError("ResourceNotFoundException", "missing")
	deleting := jsonAWSError("InvalidRequestException",
		"You can't perform this operation on the secret because it was marked for deletion.")
	denied := jsonAWSError("AccessDeniedException", "denied")
	none := unusedAWSResponse()

	cases := []struct {
		name      string
		update    []fakeAWSResponse
		create    fakeAWSResponse
		restore   fakeAWSResponse
		tag       fakeAWSResponse
		kmsKey    string
		wantErr   string
		wantCalls []string
	}{
		{
			name:      "update succeeds even if tagging fails",
			update:    []fakeAWSResponse{jsonOK()},
			create:    none,
			restore:   none,
			tag:       denied,
			kmsKey:    "",
			wantErr:   "",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "TagResource"},
		},
		{
			name:      "missing secret is created",
			update:    []fakeAWSResponse{notFound},
			create:    jsonOK(),
			restore:   none,
			tag:       none,
			kmsKey:    "alias/nd",
			wantErr:   "",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "CreateSecret"},
		},
		{
			name:      "create failure",
			update:    []fakeAWSResponse{notFound},
			create:    denied,
			restore:   none,
			tag:       none,
			kmsKey:    "",
			wantErr:   "failed to create secret",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "CreateSecret"},
		},
		{
			name:      "secret pending deletion is restored",
			update:    []fakeAWSResponse{deleting, jsonOK()},
			create:    none,
			restore:   jsonOK(),
			tag:       jsonOK(),
			kmsKey:    "",
			wantErr:   "",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "RestoreSecret", "UpdateSecret", "TagResource"},
		},
		{
			name:      "restore failure",
			update:    []fakeAWSResponse{deleting},
			create:    none,
			restore:   denied,
			tag:       none,
			kmsKey:    "",
			wantErr:   "failed to restore secret",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "RestoreSecret"},
		},
		{
			name:      "update after restore fails",
			update:    []fakeAWSResponse{deleting, denied},
			create:    none,
			restore:   jsonOK(),
			tag:       none,
			kmsKey:    "",
			wantErr:   "failed to update secret after restoration",
			wantCalls: []string{"GetSecretValue", "UpdateSecret", "RestoreSecret", "UpdateSecret"},
		},
		{
			name:      "other update error",
			update:    []fakeAWSResponse{denied},
			create:    none,
			restore:   none,
			tag:       none,
			kmsKey:    "",
			wantErr:   "failed to update secret nextdeploy/apps/shop/production",
			wantCalls: []string{"GetSecretValue", "UpdateSecret"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GetSecretValue", notFound)
			endpoint.sequence("UpdateSecret", testCase.update...)
			endpoint.sequence("CreateSecret", testCase.create)
			endpoint.sequence("RestoreSecret", testCase.restore)
			endpoint.sequence("TagResource", testCase.tag)

			prov := endpoint.provider()
			prov.secretsKmsKeyID = testCase.kmsKey

			err := prov.UpdateSecrets(t.Context(), testSecretsAppName, map[string]string{"A": "1"})
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("UpdateSecrets: %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if got := endpoint.keys(); strings.Join(got, ",") != strings.Join(testCase.wantCalls, ",") {
				t.Errorf("calls = %v, want %v", got, testCase.wantCalls)
			}

			if testCase.kmsKey != "" {
				create := endpoint.calls("CreateSecret")[0]
				if !strings.Contains(create.Body, `"KmsKeyId":"alias/nd"`) || !strings.Contains(create.Body, "ManagedBy") {
					t.Errorf("CreateSecret body missing KMS key or tags: %s", create.Body)
				}
			}
		})
	}
}

func TestUpdateSecretsWarnsAboutRemoteOnlyKeys(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetSecretValue",
		secretValueResponse(t, "v1", map[string]string{"KEEP": "1", "ZED": "secret-z", "ALPHA": "secret-a"}))
	endpoint.sequence("UpdateSecret", jsonOK())
	endpoint.sequence("TagResource", jsonOK())

	prov, logs := loggedProvider(endpoint)

	err := prov.UpdateSecrets(t.Context(), testSecretsAppName, map[string]string{"KEEP": "2"})
	if err != nil {
		t.Fatalf("UpdateSecrets: %v", err)
	}

	// The names are listed sorted; the values never reach the log.
	if !strings.Contains(logs.String(), "Removing 2 secret(s) that exist only in Secrets Manager: ALPHA, ZED.") {
		t.Errorf("logs do not name the remote-only keys:\n%s", logs.String())
	}

	if strings.Contains(logs.String(), "secret-a") || strings.Contains(logs.String(), "secret-z") {
		t.Errorf("logs leak a secret value:\n%s", logs.String())
	}

	updates := endpoint.calls("UpdateSecret")
	if len(updates) != 1 || !secretsEqual(writtenSecret(t, &updates[0]), map[string]string{"KEEP": "2"}) {
		t.Fatalf("UpdateSecret calls = %+v, want the local set written", updates)
	}
}

func TestWarnRemoteOnlySecretsQuietWhenNothingIsRemoved(t *testing.T) {
	t.Parallel()

	prov, logs := loggedProvider(newFakeAWSEndpoint(t))
	prov.warnRemoteOnlySecrets(map[string]string{"A": "1"}, map[string]string{"A": "2", "B": "3"})

	if logs.Len() != 0 {
		t.Errorf("logs = %q, want nothing when every remote key is still local", logs.String())
	}
}
