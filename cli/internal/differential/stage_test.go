//go:build differential

package differential

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	dirPerm  = 0o750
	filePerm = 0o600

	// stageInfoName records the staged release so DIFF_REUSE=1 can skip the
	// build on the next run.
	stageInfoName = "stage.json"
)

// stageInfo is what the workerd side needs from a staged release.
type stageInfo struct {
	Dir                string                           `json:"dir"`
	CompatibilityDate  string                           `json:"compatibilityDate"`
	CompatibilityFlags []string                         `json:"compatibilityFlags"`
	Bindings           []cloudflare.LocalBinding        `json:"bindings"`
	PlainText          map[string]string                `json:"plainText"`
	AssetsBinding      string                           `json:"assetsBinding"`
	Assets             map[string]cloudflare.LocalAsset `json:"-"`
	UploadedAt         int64                            `json:"uploadedAt"`
}

// buildAndStage runs the build `ship` runs (buildflow.Run in frontend/) and
// stages the Cloudflare release under out/cf. One `next build` serves both
// sides: next start reads .next, the Worker is built from the same tree.
func buildAndStage(ctx context.Context, t *testing.T, env *harnessEnv) *stageInfo {
	t.Helper()

	stageDir := filepath.Join(env.outDir, "cf")
	if env.reuse {
		info, err := readStageInfo(stageDir)
		if err == nil {
			t.Logf("DIFF_REUSE=1: reusing the release staged in %s", stageDir)

			return info
		}

		t.Logf("DIFF_REUSE=1 but no staged release (%v): building", err)
	}

	must(t, os.RemoveAll(stageDir))
	must(t, os.MkdirAll(stageDir, dirPerm))

	// next start writes ISR regenerations back into .next, so a build left by
	// an earlier run starts the reference with that run's revalidated pages
	// and its ISR checks fail. Build from a clean tree, as the Worker side
	// starts from empty storage.
	must(t, os.RemoveAll(filepath.Join(env.frontendDir, ".next")))

	t.Chdir(env.frontendDir)

	cfg, err := config.LoadFromPath(filepath.Join(env.frontendDir, "nextdeploy.yml"))
	must(t, err)

	log := shared.PackageLogger("differential", "DIFF")

	res, err := buildflow.Run(ctx, buildflow.Opts{ProjectDir: ".", Cfg: cfg, Force: true, Log: log})
	must(t, err)

	stage, err := cloudflare.StageLocalRelease(ctx, stageDir, cfg, &res.Payload, env.secrets(), log)
	must(t, err)

	info := &stageInfo{
		Dir:                stageDir,
		CompatibilityDate:  stage.CompatibilityDate,
		CompatibilityFlags: stage.CompatibilityFlags,
		Bindings:           stage.Bindings,
		PlainText:          map[string]string{},
		AssetsBinding:      stage.AssetsBinding,
		Assets:             stage.Assets,
		UploadedAt:         stage.UploadedAt,
	}

	for _, b := range stage.Bindings {
		if b.Type == "plain_text" || b.Type == "secret_text" {
			info.PlainText[b.Name] = b.Text
		}
	}

	must(t, writeWorkerdFiles(env, info))
	must(t, writeJSON(filepath.Join(stageDir, stageInfoName), info))

	return info
}

func readStageInfo(stageDir string) (*stageInfo, error) {
	raw, err := os.ReadFile(filepath.Join(stageDir, stageInfoName)) // #nosec G304 -- under the test's out dir.
	if err != nil {
		return nil, fmt.Errorf("read stage info: %w", err)
	}

	var info stageInfo

	err = json.Unmarshal(raw, &info)
	if err != nil {
		return nil, fmt.Errorf("parse stage info: %w", err)
	}

	return &info, nil
}

// writeWorkerdFiles writes diff-spec.mjs, the bindings and asset metadata the wrapper reads.
func writeWorkerdFiles(env *harnessEnv, info *stageInfo) error {
	migrations, err := env.migrations()
	if err != nil {
		return err
	}

	spec := map[string]any{
		"bindings":      info.Bindings,
		"assetsBinding": info.AssetsBinding,
		"assets":        info.Assets,
		"uploadedAt":    info.UploadedAt,
		"migrations":    migrations,
		"seed":          []string{seedSQL()},
	}

	raw, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("encode diff spec: %w", err)
	}

	err = os.WriteFile(filepath.Join(info.Dir, "diff-spec.mjs"), []byte("export default "+string(raw)+";\n"), filePerm)
	if err != nil {
		return fmt.Errorf("write diff-spec.mjs: %w", err)
	}

	return nil
}

// workerdConfig renders the capnp config: the wrapper as main module, the
// staged R2 objects behind a read-only disk service, D1 as a SQLite-backed
// Durable Object (on disk: workerd's in-memory storage has no SQL API),
// plain-text vars and secrets as text bindings.
func workerdConfig(info *stageInfo, port int, vars map[string]string) string {
	quote := strconv.Quote

	names := make([]string, 0, len(vars))
	for k := range vars {
		names = append(names, k)
	}

	slices.Sort(names)

	var bindings strings.Builder

	for _, name := range names {
		fmt.Fprintf(&bindings, "    (name = %s, text = %s),\n", quote(name), quote(vars[name]))
	}

	flags := make([]string, 0, len(info.CompatibilityFlags))
	for _, f := range info.CompatibilityFlags {
		flags = append(flags, quote(f))
	}

	return `using Workerd = import "/workerd/workerd.capnp";

const config :Workerd.Config = (
  services = [
    (name = "main", worker = .diff),
    (name = "assets-disk", disk = (path = ` + quote(filepath.Join(info.Dir, "r2")) + `, writable = false)),
    (name = "do-storage", disk = (path = ` + quote(filepath.Join(info.Dir, "do-storage")) + `, writable = true)),
  ],
  sockets = [ (name = "http", address = ` + quote("127.0.0.1:"+strconv.Itoa(port)) + `, http = (), service = "main") ],
);

const diff :Workerd.Worker = (
  modules = [
    (name = "main.mjs", esModule = embed "workerd-main.mjs"),
    (name = "worker.mjs", esModule = embed "worker.mjs"),
    (name = "bindings.mjs", esModule = embed "bindings.mjs"),
    (name = "diff-spec.mjs", esModule = embed "diff-spec.mjs"),
  ],
  compatibilityDate = ` + quote(info.CompatibilityDate) + `,
  compatibilityFlags = [` + strings.Join(flags, ", ") + `],
  bindings = [
` + bindings.String() + `    (name = "__DIFF_ASSETS_DISK", service = "assets-disk"),
    (name = "__DIFF_D1", durableObjectNamespace = "D1Store"),
  ],
  durableObjectNamespaces = [ (className = "D1Store", uniqueKey = "nextdeploy-differential-d1", enableSql = true) ],
  durableObjectStorage = (localDisk = "do-storage"),
);
`
}

// copyWrapperModules copies the wrapper modules from test/differential next
// to the staged worker.mjs.
func copyWrapperModules(env *harnessEnv, dir string) error {
	for _, name := range []string{"workerd-main.mjs", "bindings.mjs"} {
		src, err := os.ReadFile(filepath.Join(env.jsDir, name)) // #nosec G304 -- repo file.
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}

		// #nosec G703 -- name is one of the two fixed module names above.
		err = os.WriteFile(filepath.Join(dir, name), src, filePerm)
		if err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}

	return nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}

	err = os.WriteFile(path, append(raw, '\n'), filePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}
