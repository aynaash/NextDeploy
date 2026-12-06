package cmd

import (
	"strings"
	"testing"
)

func TestRunPromote(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		environment string
		initErr     error
		promoteErr  error
		wantCode    int
		wantLog     string
	}{
		{
			name: "no nextdeploy.yml", yaml: "", environment: "", initErr: nil, promoteErr: nil,
			wantCode: 1, wantLog: "Failed to load config",
		},
		{
			name: "invalid environment", yaml: remoteTestCloudflareYAML, environment: "UPPER", initErr: nil,
			promoteErr: nil, wantCode: 1, wantLog: "invalid",
		},
		{
			name: "not cloudflare", yaml: remoteTestAWSYAML, environment: "", initErr: nil, promoteErr: nil,
			wantCode: 1, wantLog: "requires `serverless.provider: cloudflare`",
		},
		{
			name: "initialize fails", yaml: remoteTestCloudflareYAML, environment: "", initErr: errRemoteTestProvider,
			promoteErr: nil, wantCode: 1, wantLog: "Cloudflare initialization failed: provider failed",
		},
		{
			name: "promote fails", yaml: remoteTestCloudflareYAML, environment: "", initErr: nil,
			promoteErr: errRemoteTestProvider, wantCode: 1, wantLog: "Promote failed: provider failed",
		},
		{
			name: "promoted", yaml: remoteTestCloudflareYAML, environment: "staging", initErr: nil, promoteErr: nil,
			wantCode: 0, wantLog: "to 100% traffic (version v-123)",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			plane := newFakeCloudflarePlane()
			plane.initErr = testCase.initErr
			plane.promoteErr = testCase.promoteErr
			plane.versionID = "v-123"

			deps := failingRemoteDeps(t)
			deps.newCloudflare = func() cloudflareControlPlane { return plane }

			var err error

			_, stderr := captureCmdStreams(t, func() {
				err = runPromote(testCase.environment, deps)
			})

			wantExitCode(t, err, testCase.wantCode)

			if !strings.Contains(stderr, testCase.wantLog) {
				t.Errorf("log missing %q:\n%s", testCase.wantLog, stderr)
			}
		})
	}
}

func TestNewPromoteCmdFlags(t *testing.T) {
	cmd := newPromoteCmd()
	if cmd.Use != "promote" || cmd.Flags().Lookup("environment") == nil {
		t.Error("promote command is missing its name or --environment")
	}
}
