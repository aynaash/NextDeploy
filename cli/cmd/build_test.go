package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
)

// buildTestResult is a build result with only the fields buildLogResult reads.
func buildTestResult(skipped bool, tarball, standalone string) *buildflow.Result {
	result := new(buildflow.Result)
	result.Skipped = skipped
	result.TarballPath = tarball
	result.StandaloneDir = standalone

	return result
}

func TestBuildLogResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		result *buildflow.Result
		want   string
	}{
		{
			name: "fresh tarball", result: buildTestResult(false, "app.tar.gz", ""),
			want: "Build complete. Artifact: app.tar.gz",
		},
		{
			name: "reused standalone", result: buildTestResult(true, "", ".next/standalone"),
			want: "Build reused (inputs unchanged). Standalone tree at .next/standalone",
		},
	}

	for _, tcase := range tests {
		var buf bytes.Buffer

		buildLogResult(rootTestLogger(&buf), tcase.result)

		if !strings.Contains(buf.String(), tcase.want) {
			t.Errorf("%s: log = %q, want %q", tcase.name, buf.String(), tcase.want)
		}
	}
}

func TestBuildWithoutConfig(t *testing.T) {
	rootTestProject(t, "")

	cmd := newBuildCmd()
	cmd.SetArgs([]string{"--force"})
	cmd.SetContext(context.Background())

	var err error

	_, _ = rootTestCaptureOutput(t, func() { err = cmd.Execute() })
	if err == nil || !strings.Contains(err.Error(), "load config") {
		t.Errorf("err = %v, want a load config error", err)
	}
}
