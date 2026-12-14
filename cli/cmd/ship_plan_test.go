package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// errShipTestNotDryRun is the fake planner's refusal of a non-dry-run call.
var errShipTestNotDryRun = errors.New("planner called without DryRun")

// shipDryRunOptions are the flags of `ship --dry-run --json`.
func shipDryRunOptions() shipOptions {
	opts := shipTestJSONOptions()
	opts.dryRun = true

	return opts
}

// shipPlanTestConfig is a config for target, with provider when serverless.
func shipPlanTestConfig(target, provider string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.TargetType = target

	if provider != "" {
		cfg.Serverless = new(config.ServerlessConfig)
		cfg.Serverless.Provider = provider
	}

	return cfg
}

// TestShipDryRunRefusesOtherProviders checks --dry-run on a VPS or AWS
// target fails at stage config, naming the provider, before anything runs.
func TestShipDryRunRefusesOtherProviders(t *testing.T) {
	cases := map[string]*config.NextDeployConfig{
		"vps": shipPlanTestConfig(targetVPS, ""),
		"aws": shipPlanTestConfig(targetServerless, providerAWS),
	}

	for provider, cfg := range cases {
		run, out := newTestShipRun(t, shipDryRunOptions())

		err := run.checkDryRun(cfg)
		if shipExitCode(err) != 1 {
			t.Fatalf("%s: err = %v, want exit 1", provider, err)
		}

		var rep shipReport

		err = json.Unmarshal(out.Bytes(), &rep)
		if err != nil {
			t.Fatalf("%s: report is not JSON: %q", provider, out.String())
		}

		if rep.Stage != "config" || !strings.Contains(rep.Error, "not supported for provider "+provider+" yet") {
			t.Errorf("%s: report = %+v", provider, rep)
		}
	}

	run, _ := newTestShipRun(t, shipDryRunOptions())

	err := run.checkDryRun(shipPlanTestConfig(targetServerless, "Cloudflare"))
	if err != nil {
		t.Fatalf("cloudflare dry run refused: %v", err)
	}
}

// TestShipDryRunPlanFailureReport checks a dry run whose plan fails reports
// stage plan and dry_run, and deploys nothing (AWS refuses before login).
func TestShipDryRunPlanFailureReport(t *testing.T) {
	run, out := newTestShipRun(t, shipDryRunOptions())
	cfg := shipPlanTestConfig(targetServerless, providerAWS)

	err := run.planBuilt(t.Context(), cfg, new(buildflow.Result))
	if shipExitCode(err) != 1 {
		t.Fatalf("err = %v, want exit 1", err)
	}

	var rep shipReport

	err = json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("report is not JSON: %q", out.String())
	}

	if rep.Stage != "plan" || !rep.DryRun || rep.Status != "failed" {
		t.Errorf("report = %+v", rep)
	}
}

// shipTestPlan is a plan with something in every section.
func shipTestPlan() *serverless.ShipPlan {
	plan := new(serverless.ShipPlan)
	plan.Provider, plan.Worker, plan.Bucket = "cloudflare", "app-production", "nextdeploy-app-production-assets"
	plan.Secrets = serverless.NameDiff{
		Added: []string{"NEW"}, Removed: []string{"OLD"}, Unchanged: []string{"KEEP"},
		RemovedAction: serverless.RemovedKeep, Known: true, Note: "",
	}
	plan.Bindings = serverless.NameDiff{
		Added: []string{}, Removed: []string{"GONE (kv_namespace)"}, Unchanged: []string{"ASSETS (r2_bucket)"},
		RemovedAction: serverless.RemovedDelete, Known: true, Note: "",
	}
	plan.Crons = serverless.NameDiff{
		Added: []string{}, Removed: []string{}, Unchanged: []string{},
		RemovedAction: serverless.RemovedKeep, Known: false, Note: "no triggers block",
	}
	plan.Domains = serverless.NameDiff{
		Added: []string{"a.example.com"}, Removed: []string{}, Unchanged: []string{},
		RemovedAction: serverless.RemovedKeep, Known: false, Note: "could not list",
	}
	plan.Routes = serverless.NameDiff{
		Added: []string{}, Removed: []string{}, Unchanged: []string{},
		RemovedAction: serverless.RemovedKeep, Known: true, Note: "",
	}
	plan.D1 = []serverless.D1MigrationPlan{
		{Database: "main", Pending: []string{"0002_b.sql"}, Known: true, Note: "--no-provision"},
		{Database: "logs", Pending: []string{}, Known: true, Note: ""},
		{Database: "gone", Pending: []string{}, Known: false, Note: "denied"},
	}
	plan.Resources = []serverless.ResourceChange{
		{Kind: "kv", Name: "cache", Action: "create", Detail: ""},
		{Kind: "hyperdrive", Name: "db", Action: "update", Detail: "origin changed"},
		{Kind: "queue", Name: "jobs", Action: "no-op", Detail: ""},
	}
	plan.Assets = serverless.AssetPlan{
		Release: "0123456789abcdef", Total: 3, UploadCount: 1, Unchanged: 2, Upload: []string{"index.html"},
		PruneReleases: []string{"fedcba9876543210"}, Known: true, Note: "",
	}
	plan.Bundle = serverless.BundlePlan{
		Built: true, SizeKB: 120, GzipKB: 40, LiveSizeKB: 100, LiveKnown: true,
		Unchanged: false, DeployHash: "abcdef0123456789", Note: "",
	}
	plan.Warnings = []string{"could not check for orphaned resources"}

	return plan
}

// TestRenderShipPlan checks the text plan shows each section.
func TestRenderShipPlan(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	renderShipPlan(&out, shipTestPlan())
	text := out.String()

	for _, want := range []string{
		"nothing was uploaded or changed",
		"  + NEW\n", "  - OLD  (kept: ship leaves it in place)\n", "  = 1 unchanged\n",
		"  - GONE (kv_namespace)  (deleted by ship)\n",
		"Cron triggers (no triggers block)\n",
		"Custom domains (could not list)\n  + a.example.com\n  ? live state unknown\n",
		"Routes\n  none\n",
		"  + main: 1 pending: 0002_b.sql\n    --no-provision\n",
		"  = logs: all applied\n", "  ? gone: unknown (denied)\n",
		"  + kv cache  (create)\n", "  ~ hyperdrive db  (update) origin changed\n", "  = queue jobs  (no-op)\n",
		"  + 1 to upload, = 2 unchanged, of 3; release 0123456789ab\n",
		"  - prune 1 old release(s) after the new Worker is live: fedcba987654\n",
		"  120 KB (40 KB gzip), live 100 KB (+20 KB)\n",
		"  ~ new deploy hash abcdef012345: ship uploads the Worker\n",
		"warning: could not check for orphaned resources",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text lacks %q:\n%s", want, text)
		}
	}
}

// TestRenderShipPlanUnknowns checks the unknown and unchanged shapes.
func TestRenderShipPlanUnknowns(t *testing.T) {
	t.Parallel()

	plan := shipTestPlan()
	plan.Assets = serverless.AssetPlan{
		Release: "", Total: 4, UploadCount: 0, Unchanged: 0, Upload: []string{},
		PruneReleases: []string{}, Known: false, Note: "no creds",
	}
	plan.Bundle = serverless.BundlePlan{
		Built: true, SizeKB: 1, GzipKB: 1, LiveSizeKB: 0, LiveKnown: false,
		Unchanged: true, DeployHash: "h", Note: "",
	}
	plan.D1, plan.Resources = nil, nil

	var out bytes.Buffer

	renderShipPlan(&out, plan)
	text := out.String()

	for _, want := range []string{
		"R2 assets (no creds)\n  ? 4 asset(s); which ones change is unknown\n",
		", no live Worker to compare\n",
		"deploy hash matches the live Worker: ship skips the upload",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("plan text lacks %q:\n%s", want, text)
		}
	}

	if strings.Contains(text, "D1 migrations") || strings.Contains(text, "Resources") {
		t.Errorf("empty sections were printed:\n%s", text)
	}

	plan.Bundle = serverless.BundlePlan{
		Built: false, SizeKB: 0, GzipKB: 0, LiveSizeKB: 0, LiveKnown: false,
		Unchanged: false, DeployHash: "", Note: "static export",
	}

	out.Reset()

	renderShipPlan(&out, plan)

	if !strings.Contains(out.String(), "Worker bundle (static export)\n\nwarning:") {
		t.Errorf("static export bundle:\n%s", out.String())
	}
}

// TestMCPShipDryRun checks the ship tool's dry_run: --dry-run without
// --verify, and no production approval.
func TestMCPShipDryRun(t *testing.T) {
	t.Parallel()

	scope := mcpScope{env: "", server: "", all: false}

	argv, err := mcpShipArgv(toolArgs{mcpArgDryRun: true}, scope)
	if err != nil {
		t.Fatalf("mcpShipArgv: %v", err)
	}

	if !slices.Contains(argv, "--dry-run") || slices.Contains(argv, "--verify") {
		t.Errorf("dry-run argv = %v", argv)
	}

	argv, err = mcpShipArgv(toolArgs{}, scope)
	if err != nil || slices.Contains(argv, "--dry-run") || !slices.Contains(argv, "--verify") {
		t.Errorf("default argv = %v, %v", argv, err)
	}

	var server *mcpServer

	if refusal := server.shipRefusal(t.Context(), ".", scope, toolArgs{mcpArgDryRun: true}); refusal != "" {
		t.Errorf("a production dry run was refused: %s", refusal)
	}

	if refusal := server.shipRefusal(t.Context(), ".", scope, toolArgs{}); !strings.Contains(refusal,
		"confirm_production") {
		t.Errorf("production ship without confirm_production: %q", refusal)
	}

	preview := mcpScope{env: "pr-1", server: "", all: false}
	if refusal := server.shipRefusal(t.Context(), ".", preview, toolArgs{}); refusal != "" {
		t.Errorf("preview ship refused: %s", refusal)
	}

	if shortID("abc") != "abc" {
		t.Error("shortID of a short id changed it")
	}
}

// fakePlanShip returns plan (or err) in place of the Cloudflare planner.
func fakePlanShip(plan *serverless.ShipPlan, err error) func(context.Context, *config.NextDeployConfig,
	*nextcore.NextCorePayload, serverless.DeployOptions) (*serverless.ShipPlan, error) {
	return func(_ context.Context, _ *config.NextDeployConfig, _ *nextcore.NextCorePayload,
		opts serverless.DeployOptions,
	) (*serverless.ShipPlan, error) {
		if !opts.DryRun {
			return nil, errShipTestNotDryRun
		}

		return plan, err
	}
}

// TestShipDryRunPlanReport checks a planned dry run: status planned, the
// plan in the JSON report, and exit 0.
func TestShipDryRunPlanReport(t *testing.T) {
	run, out := newTestShipRun(t, shipDryRunOptions())
	run.planShip = fakePlanShip(shipTestPlan(), nil)

	err := run.planBuilt(t.Context(), shipPlanTestConfig(targetServerless, providerCloudflare), new(buildflow.Result))
	if err != nil {
		t.Fatalf("planBuilt: %v", err)
	}

	var rep shipReport

	err = json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("report is not JSON: %q", out.String())
	}

	if rep.Status != shipStatusPlanned || !rep.DryRun || rep.Plan == nil || rep.WorkerName != "app-production" ||
		!slices.Equal(rep.Plan.Secrets.Added, []string{"NEW"}) {
		t.Errorf("report = %+v", rep)
	}
}

// TestShipDryRunTextPlan checks the plan is printed without --json.
func TestShipDryRunTextPlan(t *testing.T) {
	opts := shipDryRunOptions()
	opts.json = false

	run, _ := newTestShipRun(t, opts)
	run.planShip = fakePlanShip(shipTestPlan(), nil)

	stdout := os.Stdout

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	os.Stdout = writer

	err = run.planBuilt(t.Context(), shipPlanTestConfig(targetServerless, providerCloudflare), new(buildflow.Result))

	os.Stdout = stdout

	closeErr := writer.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("planBuilt: %v %v", err, closeErr)
	}

	printed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}

	if !strings.Contains(string(printed), "nothing was uploaded or changed") {
		t.Errorf("no plan on stdout: %q", printed)
	}
}

// TestShipDryRunRefusedWrites checks a refused write fails the run with
// stage plan, the plan still in the report.
func TestShipDryRunRefusedWrites(t *testing.T) {
	plan := shipTestPlan()
	plan.RefusedWrites = []string{"PUT /accounts/x/workers/scripts/app"}

	run, out := newTestShipRun(t, shipDryRunOptions())
	run.planShip = fakePlanShip(plan, nil)

	err := run.planBuilt(t.Context(), shipPlanTestConfig(targetServerless, providerCloudflare), new(buildflow.Result))
	if shipExitCode(err) != 1 {
		t.Fatalf("err = %v, want exit 1", err)
	}

	var rep shipReport

	err = json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("report is not JSON: %q", out.String())
	}

	if rep.Stage != "plan" || rep.Plan == nil || !strings.Contains(rep.Error, "PUT /accounts/x/workers/scripts/app") {
		t.Errorf("report = %+v", rep)
	}
}

// TestShipDryRunServerFlags checks --dry-run is refused for a VPS target
// in the flag checks, before the build.
func TestShipDryRunServerFlags(t *testing.T) {
	run, out := newTestShipRun(t, shipDryRunOptions())

	err := run.checkServerFlags(shipPlanTestConfig(targetVPS, ""))
	if shipExitCode(err) != 1 || !strings.Contains(out.String(), "not supported for provider vps yet") {
		t.Fatalf("err = %v, report = %s", err, out.String())
	}
}

// TestShipDryRunSkipsTrace checks a dry run records no agent trace.
func TestShipDryRunSkipsTrace(t *testing.T) {
	t.Chdir(t.TempDir())

	run, _ := newTestShipRun(t, shipDryRunOptions())
	event := shipHandoffEvent(shipEventStart, targetServerless, "")

	run.recordEvent(event)
	run.traceOutcome(t.Context(), event, shipBriefSuccess, nil)

	entries, err := os.ReadDir(".")
	if err != nil || len(entries) != 0 {
		t.Fatalf("a dry run wrote %v (%v)", entries, err)
	}
}

// closedPipeWriter is a writer whose reader is gone: every write fails.
func closedPipeWriter(t *testing.T) *io.PipeWriter {
	t.Helper()

	reader, writer := io.Pipe()

	err := reader.Close()
	if err != nil {
		t.Fatalf("close reader: %v", err)
	}

	return writer
}

// TestRenderShipPlanWriteFails checks a failed write is dropped: the plan
// is also in the report, so rendering it never fails the run.
func TestRenderShipPlanWriteFails(t *testing.T) {
	t.Parallel()

	writer := closedPipeWriter(t)
	renderShipPlan(writer, shipTestPlan())

	_, err := writer.Write([]byte("x"))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("write after render = %v, want a closed pipe", err)
	}
}
