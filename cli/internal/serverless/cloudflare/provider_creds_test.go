package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/credstore"
)

const providerTestRealAccountID = "0123456789abcdef0123456789abcdef"

// providerClearCredEnv isolates credential resolution from the developer's
// machine: no env creds, and an empty HOME so the credstore is empty.
func providerClearCredEnv(t *testing.T) {
	t.Helper()

	t.Setenv("HOME", t.TempDir())

	for _, name := range []string{
		"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID", "R2_ACCESS_KEY_ID",
		"R2_SECRET_ACCESS_KEY", "R2_PARENT_ACCESS_KEY_ID", "CLOUDFLARE_BASE_URL",
		"CLOUDFLARE_API_KEY", "CLOUDFLARE_EMAIL", "CLOUDFLARE_API_USER_SERVICE_KEY",
	} {
		t.Setenv(name, "")
	}
}

func TestProviderLoadCloudflareCreds_EnvWinsOverYAML(t *testing.T) {
	providerClearCredEnv(t)
	t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "env-account")
	t.Setenv("R2_ACCESS_KEY_ID", "env-akid")
	t.Setenv("R2_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("R2_PARENT_ACCESS_KEY_ID", "env-parent")

	cfg := newProviderTestConfig("")
	cfg.CloudProvider = &config.CloudProviderStruct{
		Name: "cloudflare", Region: "", AccessKey: "yaml-token", SecretKey: "", Profile: "", AccountID: "yaml-account",
	}

	provider, logs := newProviderTestProvider(t, nil)
	got := loadCloudflareCreds(cfg, provider.log)

	want := cloudflareCreds{
		apiToken: "env-token", accountID: "env-account", r2AccessKey: "env-akid",
		r2SecretKey: "env-secret", r2ParentKeyID: "env-parent",
	}
	if got != want {
		t.Fatalf("creds = %+v, want %+v", got, want)
	}

	if strings.Contains(logs.String(), "nextdeploy.yml") {
		t.Fatalf("env token must not trigger the yaml warning; logs:\n%s", logs.String())
	}
}

func TestProviderLoadCloudflareCreds_CredstoreFillsGaps(t *testing.T) {
	providerClearCredEnv(t)
	t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")

	err := credstore.Save(cfCredstoreProvider, map[string]string{
		"api_token":               "stored-token",
		"account_id":              "stored-account",
		"r2_access_key_id":        "stored-akid",
		"r2_secret_key":           "stored-secret",
		"r2_parent_access_key_id": "stored-parent",
	})
	if err != nil {
		t.Fatalf("seed credstore: %v", err)
	}

	provider, _ := newProviderTestProvider(t, nil)
	got := loadCloudflareCreds(newProviderTestConfig(""), provider.log)

	want := cloudflareCreds{
		apiToken: "env-token", accountID: "stored-account", r2AccessKey: "stored-akid",
		r2SecretKey: "stored-secret", r2ParentKeyID: "stored-parent",
	}
	if got != want {
		t.Fatalf("creds = %+v, want %+v", got, want)
	}
}

func TestProviderLoadCloudflareCreds_YAMLFallbackWarns(t *testing.T) {
	providerClearCredEnv(t)

	cfg := newProviderTestConfig("")
	cfg.CloudProvider = &config.CloudProviderStruct{
		Name: "cloudflare", Region: "", AccessKey: "yaml-token", SecretKey: "", Profile: "", AccountID: "yaml-account",
	}

	provider, logs := newProviderTestProvider(t, nil)
	got := loadCloudflareCreds(cfg, provider.log)

	if got.apiToken != "yaml-token" || got.accountID != "yaml-account" {
		t.Fatalf("creds = %+v, want yaml token and account", got)
	}

	if !strings.Contains(logs.String(), "loaded from nextdeploy.yml") {
		t.Fatalf("yaml token must warn; logs:\n%s", logs.String())
	}
}

func TestProviderCloudflareCredsFillMissing(t *testing.T) {
	creds := cloudflareCreds{apiToken: "kept", accountID: "", r2AccessKey: "", r2SecretKey: "", r2ParentKeyID: ""}
	creds.fillMissing(map[string]string{
		"api_token": "ignored", "account_id": "acct", "r2_access_key_id": "akid",
		"r2_secret_key": "secret", "r2_parent_access_key_id": "parent",
	})

	want := cloudflareCreds{
		apiToken: "kept", accountID: "acct", r2AccessKey: "akid", r2SecretKey: "secret", r2ParentKeyID: "parent",
	}
	if creds != want {
		t.Fatalf("fillMissing = %+v, want %+v", creds, want)
	}

	if !creds.complete() {
		t.Fatal("all fields set: complete() must be true")
	}

	creds.r2ParentKeyID = ""
	if creds.complete() {
		t.Fatal("missing parent key: complete() must be false")
	}
}

func TestProviderFillFromYAML_NoCloudProviderIsNoop(t *testing.T) {
	provider, logs := newProviderTestProvider(t, nil)

	var creds cloudflareCreds

	creds.fillFromYAML(newProviderTestConfig(""), provider.log)

	if creds.apiToken != "" || creds.accountID != "" || logs.Len() != 0 {
		t.Fatalf("no cloudprovider block: creds=%+v logs=%q", creds, logs.String())
	}
}

func TestProviderSetIfEmptyCred(t *testing.T) {
	tests := []struct {
		name, start, value, want string
	}{
		{name: "empty takes value", start: "", value: "new", want: "new"},
		{name: "set keeps value", start: "old", value: "new", want: "old"},
		{name: "empty stays empty", start: "", value: "", want: ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := testCase.start
			setIfEmptyCred(&got, testCase.value)

			if got != testCase.want {
				t.Fatalf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestProviderNewCloudflareClients(t *testing.T) {
	mgmt, upload := NewCloudflareProvider().newCloudflareClients("token")
	if mgmt == nil || upload == nil || mgmt == upload {
		t.Fatalf("want two distinct clients, got mgmt=%p upload=%p", mgmt, upload)
	}
}

func providerVerifyRoute(reply providerFakeReply) map[string]providerFakeRoute {
	return map[string]providerFakeRoute{"GET /user/tokens/verify": providerStatic(reply)}
}

func TestProviderVerifyToken(t *testing.T) {
	tests := []struct {
		name      string
		reply     providerFakeReply
		wantErr   error
		wantInMsg string
		wantID    string
	}{
		{
			name:      "active token records id",
			reply:     providerCFOK(map[string]any{"id": "tok-1", "status": "active"}),
			wantErr:   nil,
			wantInMsg: "",
			wantID:    "tok-1",
		},
		{
			name: "invalid token with error detail",
			reply: providerFakeReply{status: http.StatusOK, body: map[string]any{
				"success": false, "errors": []any{map[string]any{"code": 1000, "message": "Invalid API Token"}},
				"messages": []any{}, "result": nil,
			}},
			wantErr:   errCFTokenInvalid,
			wantInMsg: "Invalid API Token (code 1000)",
			wantID:    "",
		},
		{
			name: "invalid token without detail",
			reply: providerFakeReply{status: http.StatusOK, body: map[string]any{
				"success": false, "errors": []any{}, "messages": []any{}, "result": nil,
			}},
			wantErr:   errCFTokenInvalid,
			wantInMsg: "Required token scopes",
			wantID:    "",
		},
		{
			name:      "expired token",
			reply:     providerCFOK(map[string]any{"id": "tok-2", "status": "expired"}),
			wantErr:   errCFTokenInactive,
			wantInMsg: `"expired"`,
			wantID:    "",
		},
		{
			name:      "transport failure",
			reply:     providerCFError(http.StatusInternalServerError, 10000, "boom"),
			wantErr:   nil,
			wantInMsg: "cloudflare token verification failed",
			wantID:    "",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, srv := newProviderFakeCF(t, providerVerifyRoute(testCase.reply))
			provider, _ := newProviderTestProvider(t, srv)

			err := provider.verifyToken(t.Context())
			if testCase.wantInMsg == "" {
				if err != nil {
					t.Fatalf("verifyToken: %v", err)
				}

				if provider.apiTokenID != testCase.wantID {
					t.Fatalf("apiTokenID = %q, want %q", provider.apiTokenID, testCase.wantID)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), testCase.wantInMsg) {
				t.Fatalf("err = %v, want it to contain %q", err, testCase.wantInMsg)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want errors.Is %v", err, testCase.wantErr)
			}
		})
	}
}

func providerAccountsRoute(accounts ...map[string]any) map[string]providerFakeRoute {
	return map[string]providerFakeRoute{"GET /accounts": providerStatic(providerCFOK(accounts))}
}

func TestProviderDiscoverAccountID(t *testing.T) {
	t.Run("single account", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerAccountsRoute(map[string]any{"id": "only", "name": "Mine"}))
		provider, _ := newProviderTestProvider(t, srv)

		got, err := provider.discoverAccountID(t.Context())
		if err != nil || got != "only" {
			t.Fatalf("discoverAccountID = %q, %v; want only", got, err)
		}
	})

	t.Run("no accounts", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerAccountsRoute())
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.discoverAccountID(t.Context())
		if !errors.Is(err, errCFNoAccountsVisible) {
			t.Fatalf("err = %v, want errCFNoAccountsVisible", err)
		}
	})

	t.Run("several accounts are listed", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerAccountsRoute(
			map[string]any{"id": "a1", "name": "One"},
			map[string]any{"id": "a2", "name": "Two"},
		))
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.discoverAccountID(t.Context())
		if !errors.Is(err, errCFAmbiguousAccount) || !strings.Contains(err.Error(), "a2  (Two)") {
			t.Fatalf("err = %v, want ambiguous-account error listing a2", err)
		}

		if !strings.HasPrefix(err.Error(), "token sees 2 accounts, cannot pick one") {
			t.Fatalf("error text changed: %q", err.Error())
		}
	})

	t.Run("api failure is wrapped", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.discoverAccountID(t.Context())
		if err == nil || !strings.Contains(err.Error(), "list accounts") {
			t.Fatalf("err = %v, want wrapped list error", err)
		}
	})
}

func TestProviderResolveAccountID(t *testing.T) {
	t.Run("real id is used as-is", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		got, err := provider.resolveAccountID(t.Context(), providerTestRealAccountID)
		if err != nil || got != providerTestRealAccountID {
			t.Fatalf("got %q, %v", got, err)
		}

		if fake.called("GET /accounts") {
			t.Fatal("a valid account id must not trigger discovery")
		}
	})

	t.Run("placeholder is ignored and discovered", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerAccountsRoute(map[string]any{"id": "found", "name": "Mine"}))
		provider, logs := newProviderTestProvider(t, srv)

		got, err := provider.resolveAccountID(t.Context(), "YOUR_CLOUDFLARE_ACCOUNT_ID")
		if err != nil || got != "found" {
			t.Fatalf("got %q, %v", got, err)
		}

		if !strings.Contains(logs.String(), "Ignoring CLOUDFLARE_ACCOUNT_ID") {
			t.Fatalf("placeholder must be reported; logs:\n%s", logs.String())
		}
	})

	t.Run("discovery failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerAccountsRoute())
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.resolveAccountID(t.Context(), "")
		if !errors.Is(err, errCFAccountDiscoveryFailed) || !errors.Is(err, errCFNoAccountsVisible) {
			t.Fatalf("err = %v, want discovery-failed wrapping no-accounts", err)
		}
	})
}

func TestProviderDeriveR2CredsFromAPIToken(t *testing.T) {
	sum := sha256.Sum256([]byte("secret-token"))

	akid, secret, ok := deriveR2CredsFromAPIToken("tok-id", "secret-token")
	if !ok || akid != "tok-id" || secret != hex.EncodeToString(sum[:]) {
		t.Fatalf("got (%q, %q, %v)", akid, secret, ok)
	}

	for _, pair := range [][2]string{{"", "v"}, {"id", ""}} {
		_, _, derived := deriveR2CredsFromAPIToken(pair[0], pair[1])
		if derived {
			t.Fatalf("missing half %q must not derive creds", pair)
		}
	}
}

func TestProviderRequiredScopesHint(t *testing.T) {
	hint := requiredScopesHint()
	for _, scope := range []string{"Workers Scripts: Edit", "Workers R2 Storage: Edit", "Cache Purge: Purge"} {
		if !strings.Contains(hint, scope) {
			t.Fatalf("hint missing %q", scope)
		}
	}
}

func TestProviderNewR2S3Client(t *testing.T) {
	if newR2S3Client("acct", "", "secret", "") != nil {
		t.Fatal("missing akid must yield nil")
	}

	if newR2S3Client("acct", "akid", "", "") != nil {
		t.Fatal("missing secret must yield nil")
	}

	if newR2S3Client("acct", "akid", "secret", "session") == nil {
		t.Fatal("full creds must yield a client")
	}
}

func providerMintRoute(reply providerFakeReply) map[string]providerFakeRoute {
	return map[string]providerFakeRoute{
		"POST /accounts/" + providerTestAccountID + "/r2/temp-access-credentials": providerStatic(reply),
	}
}

func TestProviderMintR2TempCreds(t *testing.T) {
	t.Run("parent key required", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)

		_, err := provider.mintR2TempCreds(t.Context(), "bucket")
		if !errors.Is(err, errCFR2ParentKeyMissing) {
			t.Fatalf("err = %v", err)
		}
	})

	tests := []struct {
		name    string
		reply   providerFakeReply
		wantErr error
		wantMsg string
	}{
		{
			name: "success",
			reply: providerCFOK(map[string]any{
				"accessKeyId": "tmp-akid", "secretAccessKey": "tmp-secret", "sessionToken": "tmp-session",
			}),
			wantErr: nil,
			wantMsg: "",
		},
		{
			name: "rejected with detail",
			reply: providerFakeReply{status: http.StatusOK, body: map[string]any{
				"success": false, "errors": []any{map[string]any{"code": 10001, "message": "nope"}},
				"messages": []any{}, "result": nil,
			}},
			wantErr: errCFR2MintRejected,
			wantMsg: "(nope, code 10001)",
		},
		{
			name: "rejected without detail",
			reply: providerFakeReply{status: http.StatusOK, body: map[string]any{
				"success": false, "errors": []any{}, "messages": []any{}, "result": nil,
			}},
			wantErr: errCFR2MintRejected,
			wantMsg: "",
		},
		{
			name:    "empty creds",
			reply:   providerCFOK(map[string]any{"accessKeyId": "", "secretAccessKey": ""}),
			wantErr: errCFR2MintEmpty,
			wantMsg: "",
		},
		{
			name:    "http failure",
			reply:   providerCFError(http.StatusForbidden, 10000, "forbidden"),
			wantErr: nil,
			wantMsg: "mint r2 temp creds",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fake, srv := newProviderFakeCF(t, providerMintRoute(testCase.reply))
			provider, _ := newProviderTestProvider(t, srv)
			provider.r2ParentKeyID = "parent-key"

			creds, err := provider.mintR2TempCreds(t.Context(), "bucket")
			if testCase.wantErr == nil && testCase.wantMsg == "" {
				if err != nil || creds.AccessKeyID != "tmp-akid" || creds.SessionToken != "tmp-session" {
					t.Fatalf("creds = %+v, err = %v", creds, err)
				}

				var sent map[string]any

				unmarshalErr := json.Unmarshal(
					fake.bodyOf("POST /accounts/"+providerTestAccountID+"/r2/temp-access-credentials"), &sent)
				if unmarshalErr != nil {
					t.Fatalf("decode request: %v", unmarshalErr)
				}

				if sent["ttlSeconds"] != float64(r2TempCredsTTLSeconds) || sent["permission"] != "object-read-write" {
					t.Fatalf("request body = %v", sent)
				}

				return
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if err == nil || !strings.Contains(err.Error(), testCase.wantMsg) {
				t.Fatalf("err = %v, want it to contain %q", err, testCase.wantMsg)
			}
		})
	}
}

func TestProviderUploadClientFallsBackToManagementClient(t *testing.T) {
	_, srv := newProviderFakeCF(t, nil)
	provider, _ := newProviderTestProvider(t, srv)

	if provider.uploadClient() != provider.cfUpload {
		t.Fatal("uploadClient must prefer cfUpload")
	}

	provider.cfUpload = nil
	if provider.uploadClient() != provider.cf {
		t.Fatal("uploadClient must fall back to cf")
	}
}

func TestProviderResolveWorkersSubdomain(t *testing.T) {
	subdomainKey := "GET /accounts/" + providerTestAccountID + "/workers/subdomain"

	t.Run("no client", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)
		if got := provider.resolveWorkersSubdomain(t.Context()); got != "" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("resolved and trimmed", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			subdomainKey: providerStatic(providerCFOK(map[string]any{"subdomain": " team \n"})),
		})
		provider, _ := newProviderTestProvider(t, srv)

		if got := provider.resolveWorkersSubdomain(t.Context()); got != "team" {
			t.Fatalf("got %q, want team", got)
		}
	})

	t.Run("lookup failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		if got := provider.resolveWorkersSubdomain(t.Context()); got != "" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestProviderInitialize(t *testing.T) {
	routes := map[string]providerFakeRoute{
		"GET /user/tokens/verify": providerStatic(providerCFOK(map[string]any{"id": "tok-1", "status": "active"})),
		"GET /accounts":           providerStatic(providerCFOK([]any{map[string]any{"id": "disc-acct", "name": "Me"}})),
		"GET /accounts/disc-acct/workers/subdomain": providerStatic(
			providerCFOK(map[string]any{"subdomain": "team"})),
	}

	t.Run("missing token", func(t *testing.T) {
		providerClearCredEnv(t)

		provider := NewCloudflareProvider()
		provider.log = shared.New(&strings.Builder{}, "", 0, shared.LevelDebug)

		err := provider.Initialize(t.Context(), newProviderTestConfig(""))
		if !errors.Is(err, errCFProviderTokenMissing) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("discovers account and builds R2 client", func(t *testing.T) {
		providerClearCredEnv(t)

		_, srv := newProviderFakeCF(t, routes)
		t.Setenv("CLOUDFLARE_BASE_URL", srv.URL+"/")
		t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")
		t.Setenv("R2_ACCESS_KEY_ID", "akid")
		t.Setenv("R2_SECRET_ACCESS_KEY", "secret")

		provider := NewCloudflareProvider()
		provider.log = shared.New(&strings.Builder{}, "", 0, shared.LevelDebug)

		err := provider.Initialize(t.Context(), newProviderTestConfig("staging"))
		if err != nil {
			t.Fatalf("Initialize: %v", err)
		}

		if provider.accountID != "disc-acct" || provider.apiTokenID != "tok-1" ||
			provider.workersSubdomain != "team" || provider.environment != "staging" {
			t.Fatalf("provider state = account %q token %q subdomain %q env %q",
				provider.accountID, provider.apiTokenID, provider.workersSubdomain, provider.environment)
		}

		if provider.r2s3 == nil || provider.cf == nil || provider.cfUpload == nil {
			t.Fatal("clients must be initialized")
		}
	})

	t.Run("verify failure stops initialization", func(t *testing.T) {
		providerClearCredEnv(t)

		_, srv := newProviderFakeCF(t, nil)
		t.Setenv("CLOUDFLARE_BASE_URL", srv.URL+"/")
		t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")

		provider := NewCloudflareProvider()
		provider.log = shared.New(&strings.Builder{}, "", 0, shared.LevelDebug)

		err := provider.Initialize(t.Context(), newProviderTestConfig(""))
		if err == nil || provider.accountID != "" {
			t.Fatalf("err = %v, accountID = %q", err, provider.accountID)
		}
	})

	t.Run("discovery failure stops initialization", func(t *testing.T) {
		providerClearCredEnv(t)

		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			"GET /user/tokens/verify": routes["GET /user/tokens/verify"],
		})
		t.Setenv("CLOUDFLARE_BASE_URL", srv.URL+"/")
		t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")

		provider := NewCloudflareProvider()
		provider.log = shared.New(&strings.Builder{}, "", 0, shared.LevelDebug)

		err := provider.Initialize(t.Context(), newProviderTestConfig(""))
		if !errors.Is(err, errCFAccountDiscoveryFailed) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestNewR2S3Client_DisablesDefaultChecksums(t *testing.T) {
	client := newR2S3Client(providerTestRealAccountID, "akid", "secret", "")
	if client == nil {
		t.Fatal("expected non-nil S3 client")
	}

	opts := client.Options()
	if opts.RequestChecksumCalculation != awsv2.RequestChecksumCalculationWhenRequired {
		t.Fatalf("RequestChecksumCalculation = %v, want WhenRequired", opts.RequestChecksumCalculation)
	}

	if opts.ResponseChecksumValidation != awsv2.ResponseChecksumValidationWhenRequired {
		t.Fatalf("ResponseChecksumValidation = %v, want WhenRequired", opts.ResponseChecksumValidation)
	}

	if !opts.UsePathStyle {
		t.Fatal("UsePathStyle must remain true for R2")
	}
}
