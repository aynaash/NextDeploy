package cmd

import (
	"testing"
)

func TestResolveCredsTarget(t *testing.T) {
	tests := []struct {
		name         string
		providerFlag string
		serverFlag   string
		args         []string
		wantProvider string
		wantKey      string
		wantErr      bool
	}{
		{
			name:         "vps positional shorthand",
			providerFlag: "",
			serverFlag:   "",
			args:         []string{"vps"},
			wantProvider: "vps",
			wantKey:      "vps",
			wantErr:      false,
		},
		{
			name:         "vps via --provider flag",
			providerFlag: "vps",
			serverFlag:   "",
			args:         nil,
			wantProvider: "vps",
			wantKey:      "vps",
			wantErr:      false,
		},
		{
			name:         "vps with --server scopes storeKey",
			providerFlag: "",
			serverFlag:   "Staging-01",
			args:         []string{"vps"},
			wantProvider: "vps",
			wantKey:      "vps-staging-01",
			wantErr:      false,
		},
		{
			name:         "cloudflare positional",
			providerFlag: "",
			serverFlag:   "",
			args:         []string{"cloudflare"},
			wantProvider: "cloudflare",
			wantKey:      "cloudflare",
			wantErr:      false,
		},
		{
			name:         "aws flag",
			providerFlag: "aws",
			serverFlag:   "",
			args:         nil,
			wantProvider: "aws",
			wantKey:      "aws",
			wantErr:      false,
		},
		{
			name:         "missing provider",
			providerFlag: "",
			serverFlag:   "",
			args:         nil,
			wantProvider: "",
			wantKey:      "",
			wantErr:      true,
		},
		{
			name:         "unknown provider",
			providerFlag: "",
			serverFlag:   "",
			args:         []string{"gcp"},
			wantProvider: "",
			wantKey:      "",
			wantErr:      true,
		},
		{
			name:         "conflicting arg and flag",
			providerFlag: "aws",
			serverFlag:   "",
			args:         []string{"vps"},
			wantProvider: "",
			wantKey:      "",
			wantErr:      true,
		},
		{
			name:         "--server rejected for non-vps provider",
			providerFlag: "",
			serverFlag:   "prod",
			args:         []string{"cloudflare"},
			wantProvider: "",
			wantKey:      "",
			wantErr:      true,
		},
		{
			name:         "invalid server path traversal rejected",
			providerFlag: "",
			serverFlag:   "../evil",
			args:         []string{"vps"},
			wantProvider: "",
			wantKey:      "",
			wantErr:      true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			gotProvider, gotKey, err := resolveCredsTarget(testCase.providerFlag, testCase.serverFlag, testCase.args)
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("resolveCredsTarget(%q, %q, %v) = (%q, %q), want error",
						testCase.providerFlag, testCase.serverFlag, testCase.args, gotProvider, gotKey)
				}

				return
			}

			if err != nil {
				t.Fatalf("resolveCredsTarget(%q, %q, %v) unexpected error: %v",
					testCase.providerFlag, testCase.serverFlag, testCase.args, err)
			}

			if gotProvider != testCase.wantProvider || gotKey != testCase.wantKey {
				t.Fatalf("resolveCredsTarget = (%q, %q), want (%q, %q)",
					gotProvider, gotKey, testCase.wantProvider, testCase.wantKey)
			}
		})
	}
}

func TestVPSCredsSchema(t *testing.T) {
	schema := credsSchema(targetVPS)
	if schema == nil {
		t.Fatal("credsSchema missing \"vps\"")
	}

	wantKeys := map[string]bool{
		"host":           true,
		"username":       false,
		"key_path":       false,
		"key_passphrase": false,
	}
	seen := make(map[string]bool)

	for _, field := range schema {
		req, expected := wantKeys[field.Key]
		if !expected {
			t.Errorf("unexpected vps field %q", field.Key)

			continue
		}

		if field.Required != req {
			t.Errorf("vps field %q Required = %v, want %v", field.Key, field.Required, req)
		}

		seen[field.Key] = true
	}

	for k := range wantKeys {
		if !seen[k] {
			t.Errorf("vps schema missing field %q", k)
		}
	}
}
