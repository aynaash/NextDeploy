package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestSetSharedCacheRedis(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		in   string
		want string
		err  error
	}{
		{
			name: "no deployment block",
			in:   "app:\n  name: shop\n",
			want: "app:\n  name: shop\ndeployment:\n  shared_cache: redis\n",
			err:  nil,
		},
		{
			name: "no trailing newline",
			in:   "app:\n  name: shop",
			want: "app:\n  name: shop\ndeployment:\n  shared_cache: redis\n",
			err:  nil,
		},
		{
			name: "block mapping keeps comments and indent",
			in:   "deployment:   # rollout\n    batch_size: 2 # two at a time\napp:\n  name: shop\n",
			want: "deployment:   # rollout\n    shared_cache: redis\n    batch_size: 2 # two at a time\napp:\n  name: shop\n",
			err:  nil,
		},
		{
			name: "empty deployment",
			in:   "deployment:\napp:\n  name: shop\n",
			want: "deployment:\n  shared_cache: redis\napp:\n  name: shop\n",
			err:  nil,
		},
		{name: "flow style", in: "deployment: {batch_size: 2}\n", want: "", err: errCacheFlowStyle},
		{name: "not a mapping", in: "deployment: [1]\n", want: "", err: errCacheNotMapping},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := setSharedCacheRedis([]byte(test.in))
			if !errors.Is(err, test.err) || string(got) != test.want {
				t.Errorf("got %q, %v\nwant %q, %v", got, err, test.want, test.err)
			}
		})
	}
}

func runCacheInitForTest(t *testing.T, opts cacheInitOptions) (stdout, stderr string, err error) {
	t.Helper()

	var out, errOut bytes.Buffer

	captureCmdStreams(t, func() { err = runCacheInit(&out, &errOut, opts) })

	return out.String(), errOut.String(), err
}

func TestCacheInitEditsOnceAndKeepsTheFile(t *testing.T) {
	original := "# my app\n" + fleetTestYAML + "deployment:\n  batch_size: 2\n"
	chdirWithNextDeployYAML(t, original)
	writeTestFile(t, "next.config.ts", "export default { output: 'standalone' }\n")

	err := os.Chmod(config.ConfigFile, 0o400)
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runCacheInitForTest(t, cacheInitOptions{json: false})
	wantExitCode(t, err, 0)

	data, err := os.ReadFile(config.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}

	want := strings.Replace(original, "deployment:\n", "deployment:\n  shared_cache: redis\n", 1)
	if string(data) != want {
		t.Errorf("nextdeploy.yml =\n%s\nwant\n%s", data, want)
	}

	info, err := os.Stat(config.ConfigFile)
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}

	if !strings.Contains(stdout, "Set deployment.shared_cache: redis") ||
		!strings.Contains(stdout, "secrets set --all "+fleet.RedisURLEnv) ||
		strings.Contains(stdout, "output: 'standalone' in next.config") {
		t.Errorf("stdout = %s", stdout)
	}

	// A second run changes nothing and says so.
	jsonOut, _, err := runCacheInitForTest(t, cacheInitOptions{json: true})
	wantExitCode(t, err, 0)

	var rep cacheInitReport

	err = json.Unmarshal([]byte(jsonOut), &rep)
	if err != nil || rep.Changed || !rep.Standalone || rep.NextSteps[len(rep.NextSteps)-1] != "nextdeploy ship --all" {
		t.Errorf("report = %+v (%v)", rep, err)
	}

	again, err := os.ReadFile(config.ConfigFile)
	if err != nil || string(again) != want {
		t.Errorf("second run changed the file: %s", again)
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".cache-init") {
			t.Errorf("temp file left behind: %s", entry.Name())
		}
	}
}

func TestCacheInitRefusals(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
		want string
	}{
		{name: "serverless", yaml: remoteTestCloudflareYAML, want: "for VPS targets"},
		{name: "opted out", yaml: fleetTestYAML + "deployment:\n  shared_cache: none\n", want: "set to none"},
		{name: "flow style", yaml: fleetTestYAML + "deployment: {batch_size: 2}\n", want: "flow style"},
		{name: "no config", yaml: "", want: "load nextdeploy.yml"},
	} {
		t.Run(test.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, test.yaml)

			_, stderr, err := runCacheInitForTest(t, cacheInitOptions{json: false})
			wantExitCode(t, err, 1)

			if !strings.Contains(stderr, test.want) {
				t.Errorf("stderr = %s", stderr)
			}

			data, readErr := os.ReadFile(config.ConfigFile)
			if test.yaml != "" && (readErr != nil || string(data) != test.yaml) {
				t.Errorf("a refused init changed nextdeploy.yml: %s", data)
			}
		})
	}
}

func TestCacheInitWarnsWithoutStandalone(t *testing.T) {
	chdirWithNextDeployYAML(t, fleetTestYAML)
	// A commented-out output line does not count.
	writeTestFile(t, "next.config.mjs", "export default {\n  // output: 'standalone',\n}\n")

	stdout, _, err := runCacheInitForTest(t, cacheInitOptions{json: false})
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "Set output: 'standalone' in next.config") {
		t.Errorf("stdout = %s", stdout)
	}
}

func TestCacheCommandIsRegistered(t *testing.T) {
	t.Parallel()

	found, _, err := newRootCmd().Find([]string{cacheCmdName, cacheInitCmdName})
	if err != nil || found.Name() != cacheInitCmdName || found.Flags().Lookup("json") == nil {
		t.Fatalf("cache init = %v, %v", found, err)
	}

	explain, _, err := newRootCmd().Find([]string{cacheCmdName, "explain"})
	if err != nil || explain.Name() != "explain" {
		t.Errorf("cache explain = %v, %v", explain, err)
	}
}
