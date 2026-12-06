package cloudflare

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const aiGatewayTestPath = "/accounts/acc123/ai-gateway/gateways"

func aiGatewayDecl(slug string) config.CFAIGatewayResource {
	return config.CFAIGatewayResource{
		Slug:                  slug,
		CacheTTL:              60,
		CollectLogs:           nil,
		RateLimitingInterval:  10,
		RateLimitingLimit:     100,
		RateLimitingTechnique: "",
		Authentication:        false,
		Shared:                false,
	}
}

func TestEnsureAIGateway(t *testing.T) {
	cases := []struct {
		name       string
		slug       string
		setup      func(stub *cfRouteStub)
		want       string
		wantErr    string
		wantCreate int
	}{
		{
			name:       "slug required",
			slug:       "",
			setup:      func(*cfRouteStub) {},
			want:       "",
			wantErr:    "ai_gateway: slug is required",
			wantCreate: 0,
		},
		{
			name: "existing gateway is left alone",
			slug: "gw",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, aiGatewayTestPath+"/gw", 0, `{"id":"gw"}`)
			},
			want:       "gw",
			wantErr:    "",
			wantCreate: 0,
		},
		{
			name: "missing gateway is created",
			slug: "gw",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodPost, aiGatewayTestPath, 0, `{"id":"gw-created"}`)
			},
			want:       "gw-created",
			wantErr:    "",
			wantCreate: 1,
		},
		{
			name: "get failure other than 404",
			slug: "gw",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, aiGatewayTestPath+"/gw", http.StatusInternalServerError, "")
			},
			want:       "",
			wantErr:    `ai_gateway "gw": get:`,
			wantCreate: 0,
		},
		{
			name:       "create failure",
			slug:       "gw",
			setup:      func(*cfRouteStub) {},
			want:       "",
			wantErr:    `ai_gateway "gw": create:`,
			wantCreate: 1,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			testCase.setup(stub)

			provider := newCFRouteStubProvider(t, stub)

			got, err := provider.ensureAIGateway(t.Context(), aiGatewayDecl(testCase.slug))
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}

			if creates := stub.calls(http.MethodPost, aiGatewayTestPath); creates != testCase.wantCreate {
				t.Errorf("creates = %d, want %d", creates, testCase.wantCreate)
			}
		})
	}
}

func TestEnsureAIGateway_SlugSentinel(t *testing.T) {
	provider := newCFRouteStubProvider(t, newCFRouteStub(t))

	_, err := provider.ensureAIGateway(t.Context(), aiGatewayDecl(""))
	if !errors.Is(err, errAIGatewaySlugRequired) {
		t.Errorf("want errAIGatewaySlugRequired, got %v", err)
	}
}

func TestBuildAIGatewayNewParams(t *testing.T) {
	collectOff := false

	cases := []struct {
		name    string
		mutate  func(decl *config.CFAIGatewayResource)
		want    []string
		notWant []string
	}{
		{
			name:    "defaults collect logs and omit optional fields",
			mutate:  func(*config.CFAIGatewayResource) {},
			want:    []string{`"id":"gw"`, `"collect_logs":true`, `"cache_ttl":60`, `"cache_invalidate_on_update":false`},
			notWant: []string{`"rate_limiting_technique"`, `"authentication"`},
		},
		{
			name: "explicit options are sent",
			mutate: func(decl *config.CFAIGatewayResource) {
				decl.CollectLogs = &collectOff
				decl.RateLimitingTechnique = "sliding"
				decl.Authentication = true
			},
			want:    []string{`"collect_logs":false`, `"rate_limiting_technique":"sliding"`, `"authentication":true`},
			notWant: nil,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			decl := aiGatewayDecl("gw")
			testCase.mutate(&decl)

			params := buildAIGatewayNewParams("acc123", &decl)
			if params.AccountID.Value != "acc123" {
				t.Errorf("account id = %q", params.AccountID.Value)
			}

			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			for _, frag := range testCase.want {
				if !strings.Contains(string(raw), frag) {
					t.Errorf("params %s missing %s", raw, frag)
				}
			}

			for _, frag := range testCase.notWant {
				if strings.Contains(string(raw), frag) {
					t.Errorf("params %s should not contain %s", raw, frag)
				}
			}
		})
	}
}
