package cloudflare

import (
	"bytes"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

func TestProviderNewCloudflareProviderIsUninitialized(t *testing.T) {
	provider := NewCloudflareProvider()
	if provider.log == nil || provider.cf != nil || provider.accountID != "" || !provider.isProductionEnv() {
		t.Fatalf("provider = %+v", provider)
	}
}

func TestProviderSanitizeCFNameAndNames(t *testing.T) {
	long := strings.Repeat("a", cfResourceNameMaxLen) + "-tail"
	if got := sanitizeCFName(long); len(got) != cfResourceNameMaxLen {
		t.Fatalf("len = %d", len(got))
	}

	if got := sanitizeCFName("--My App!!v2--"); got != "my-app-v2" {
		t.Fatalf("got %q", got)
	}

	if CloudflareWorkerName("App", "") != "app-production" || CloudflareWorkerName("App", "pr-4") != "app-pr-4" {
		t.Fatal("worker names")
	}

	if CloudflareAssetBucketName("App", "") != "nextdeploy-app-production-assets" {
		t.Fatal("bucket name")
	}
}

func TestProviderUpdateSecrets(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)
	input := map[string]string{"A": "1"}

	err := provider.UpdateSecrets(t.Context(), "app", input)
	if err != nil || !maps.Equal(provider.pendingSecrets, input) {
		t.Fatalf("err=%v pending=%v", err, provider.pendingSecrets)
	}

	input["A"] = "mutated"

	if provider.pendingSecrets["A"] != "1" {
		t.Fatal("staged secrets must be a copy")
	}

	err = provider.UpdateSecrets(t.Context(), "app", nil)
	if err != nil || provider.pendingSecrets != nil {
		t.Fatalf("empty map must clear: err=%v pending=%v", err, provider.pendingSecrets)
	}
}

// A secret holding the deploy token is pushed (the guard is a warning, not a
// refusal) but named in a warning, whatever it is called.
func TestProviderUpdateSecretsWarnsOnDeployCredential(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)

	var logged bytes.Buffer

	provider.log = shared.New(&logged, "", 0, shared.LevelDebug)
	provider.apiToken = "deploy-token-value"
	provider.r2SecretKey = "r2-secret-value"

	err := provider.UpdateSecrets(t.Context(), "app", map[string]string{
		"MY_CF_COPY":  "deploy-token-value",
		"R2_KEY_COPY": "r2-secret-value",
		"API_KEY":     "app-value",
		"EMPTY":       "",
	})
	if err != nil || len(provider.pendingSecrets) != 4 {
		t.Fatalf("err=%v pending=%v", err, provider.pendingSecrets)
	}

	out := logged.String()
	for _, want := range []string{
		"Worker secret MY_CF_COPY holds", "Worker secret R2_KEY_COPY holds",
		"nextdeploy creds set --provider cloudflare", "narrower runtime token",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "deploy-token-value") || strings.Contains(out, "r2-secret-value") {
		t.Errorf("logged a credential value:\n%s", out)
	}

	if strings.Contains(out, "API_KEY holds") || strings.Contains(out, "EMPTY holds") {
		t.Errorf("warned about an app secret:\n%s", out)
	}
}

func TestProviderGetSecrets(t *testing.T) {
	secretsKey := "GET " + providerScriptPath("/secrets")

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		secretsKey: providerStatic(providerCFOK([]any{
			map[string]any{"name": "A", "type": "secret_text"},
			map[string]any{"name": "B", "type": "secret_text"},
		})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	got, err := provider.GetSecrets(t.Context(), "app")
	if err != nil || !maps.Equal(got, map[string]string{"A": "[secret]", "B": "[secret]"}) {
		t.Fatalf("got %v, %v", got, err)
	}

	_, failing := newProviderFakeCF(t, map[string]providerFakeRoute{
		secretsKey: providerStatic(providerCFError(http.StatusForbidden, 10000, "denied")),
	})
	provider, _ = newProviderTestProvider(t, failing)

	_, err = provider.GetSecrets(t.Context(), "app")
	if err == nil || !strings.Contains(err.Error(), "list secrets for app-production") {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderWorkersDevURL(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)
	if provider.WorkersDevURL("w") != "" {
		t.Fatal("unresolved subdomain must yield empty URL")
	}

	provider.workersSubdomain = "team"
	if provider.WorkersDevURL("") != "" || provider.WorkersDevURL("w") != "https://w.team.workers.dev" {
		t.Fatal("workers.dev URL")
	}
}

func TestProviderResolveSmokeURL(t *testing.T) {
	tests := []struct {
		name          string
		environment   string
		appDomain     string
		customDomains []string
		want          string
	}{
		{name: "production app domain", environment: "", appDomain: " example.com ", customDomains: nil, want: "example.com"},
		{
			name: "production custom domain", environment: "production", appDomain: "",
			customDomains: []string{" cdn.example.com "}, want: "cdn.example.com",
		},
		{
			name: "production empty custom domain", environment: "", appDomain: "",
			customDomains: []string{""}, want: "",
		},
		{name: "production workers.dev", environment: "", appDomain: "", customDomains: nil, want: "https://app-production.team.workers.dev"},
		{
			name: "preview ignores app domain", environment: "pr-2", appDomain: "example.com",
			customDomains: nil, want: "https://app-pr-2.team.workers.dev",
		},
		{
			name: "preview custom domain", environment: "pr-2", appDomain: "example.com",
			customDomains: []string{"pr-2.example.com"}, want: "pr-2.example.com",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			provider, _ := newProviderTestProvider(t, nil)
			provider.environment = testCase.environment
			provider.workersSubdomain = "team"

			cfg := newProviderTestConfig(testCase.environment)
			cfg.App.Domain.Name = testCase.appDomain

			if testCase.customDomains != nil {
				cfBlock := newProviderTestCloudflareConfig(cfg)
				for _, host := range testCase.customDomains {
					cfBlock.CustomDomains = append(cfBlock.CustomDomains,
						config.CFCustomDomain{Hostname: host, ZoneID: "", ZoneName: ""})
				}
			}

			if got := provider.ResolveSmokeURL(cfg); got != testCase.want {
				t.Fatalf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

// The preflight names a secret holding the deploy token before the build, and
// the later UpdateSecrets of the same set doesn't repeat it.
func TestProviderCheckSecretSetWarnsOnDeployCredentialOnce(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET " + providerScriptPath("/secrets"): providerStatic(providerCFOK([]any{})),
	})
	provider, logs := newProviderTestProvider(t, srv)
	provider.apiToken = "deploy-token-value"
	secrets := map[string]string{"CLOUDFLARE_API_TOKEN": "deploy-token-value", "API_KEY": "app-value"}

	err := provider.CheckSecretSet(t.Context(), newProviderTestConfig(""), secrets)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(logs.String(), "Worker secret CLOUDFLARE_API_TOKEN holds") {
		t.Fatalf("no warning before the build:\n%s", logs)
	}

	err = provider.UpdateSecrets(t.Context(), "app", secrets)
	if err != nil {
		t.Fatal(err)
	}

	if got := strings.Count(logs.String(), "Worker secret CLOUDFLARE_API_TOKEN holds"); got != 1 {
		t.Fatalf("warned %d times, want once:\n%s", got, logs)
	}
}
