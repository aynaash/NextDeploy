package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// statusTestConfig builds a config with only the fields target resolution
// reads. provider "" leaves the serverless block out.
func statusTestConfig(targetType, target, provider, appName string) config.NextDeployConfig {
	var cfg config.NextDeployConfig

	cfg.TargetType = targetType
	cfg.Target = target
	cfg.App.Name = appName

	if provider != "" {
		cfg.Serverless = new(config.ServerlessConfig)
		cfg.Serverless.Provider = provider
	}

	return cfg
}

func TestStatusTargetResolution(t *testing.T) {
	tests := []struct {
		name       string
		cfg        config.NextDeployConfig
		metaTarget string
		want       string
	}{
		{
			name:       "explicit target_type serverless",
			cfg:        statusTestConfig("serverless", "", "", ""),
			metaTarget: "",
			want:       "serverless",
		},
		{
			name:       "explicit target serverless alias",
			cfg:        statusTestConfig("", "serverless", "", ""),
			metaTarget: "",
			want:       "serverless",
		},
		{
			name:       "inferred from serverless block",
			cfg:        statusTestConfig("", "", "cloudflare", ""),
			metaTarget: "",
			want:       "serverless",
		},
		{
			name:       "default to vps when empty",
			cfg:        statusTestConfig("", "", "", "test-app"),
			metaTarget: "",
			want:       "vps",
		},
		{
			name:       "explicit vps target_type",
			cfg:        statusTestConfig("vps", "", "", ""),
			metaTarget: "",
			want:       "vps",
		},
		{
			name:       "fallback to metaTarget",
			cfg:        statusTestConfig("", "", "", ""),
			metaTarget: "serverless",
			want:       "serverless",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.cfg.ResolveTargetType(tc.metaTarget)
			if got != tc.want {
				t.Errorf("ResolveTargetType() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeEndpoint(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)

		_, err := w.Write([]byte("OK"))
		if err != nil {
			t.Errorf("write probe response: %v", err)
		}
	}))
	defer testServer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res := probeEndpoint(ctx, testServer.URL)
	if res.err != nil {
		t.Fatalf("probeEndpoint returned error: %v", res.err)
	}

	if res.statusCode != http.StatusOK {
		t.Errorf("probeEndpoint statusCode = %d, want %d", res.statusCode, http.StatusOK)
	}
}

func TestProbeEndpointError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	// Probe non-routable address.
	res := probeEndpoint(ctx, "http://192.0.2.1:1")
	if res.err == nil && res.statusCode < 400 {
		t.Errorf("expected error or failure probing unreachable endpoint, got: %v", res)
	}
}
