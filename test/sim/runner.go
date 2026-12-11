//go:build sim

package sim

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	cleanupTimeout = 2 * time.Minute
	// cliTail is how much CLI output a failed check quotes.
	cliTail = 3000
)

// shared is the environment every scenario in the test process uses. It
// has to be package state: go test gives tests no other way to share one
// build of the binaries, images and app.
//
//nolint:gochecknoglobals // the one per-process environment, built once (see above).
var shared = &sharedState{once: sync.Once{}, env: nil, err: nil, dir: ""}

// sharedState builds the Env once, on first use.
type sharedState struct {
	once sync.Once
	env  *Env
	err  error
	dir  string
}

// SetupEnv sets where the shared environment keeps its temp files; TestMain
// removes dir.
func SetupEnv(dir string) {
	shared.dir = dir
}

func sharedEnv(t *testing.T) *Env {
	t.Helper()

	shared.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()

		shared.env, shared.err = newEnv(ctx, shared.dir)
	})

	if shared.err != nil {
		t.Fatalf("simulator environment: %v", shared.err)
	}

	return shared.env
}

// Scenario is one running scenario.
type Scenario struct {
	T      *testing.T
	Env    *Env
	Topo   *Topology
	CLI    *CLI
	Rec    *Recorder
	LogDir string
	report *Report
	mu     sync.Mutex
}

// Ctx is the scenario's context: the test's, canceled when it ends (go
// test -timeout bounds it).
func (s *Scenario) Ctx() context.Context {
	return s.T.Context()
}

// Run runs body as scenario name and writes its report.
func Run(t *testing.T, name, title string, body func(scn *Scenario)) {
	t.Helper()

	env := sharedEnv(t)
	ctx := t.Context()

	started := time.Now()
	logDir := filepath.Join(env.Out, "logs", name+"-"+started.Format(timestampForm))

	home := filepath.Join(t.TempDir(), "home")

	err := os.MkdirAll(filepath.Join(home, ".ssh"), sshDirPerm)
	if err != nil {
		t.Fatalf("home: %v", err)
	}

	topo, err := newTopology(ctx, env, name)
	if err != nil {
		t.Fatalf("topology: %v", err)
	}

	scn := &Scenario{
		T: t, Env: env, Topo: topo, Rec: NewRecorder(), LogDir: logDir,
		CLI: newCLI(env.CLI, home, logDir),
		report: &Report{
			Scenario: name, Title: title, Started: started, Finished: time.Time{}, Seconds: 0,
			Passed: false, Visitors: nil, Metrics: make(map[string]any), Checks: nil, Notes: nil,
		},
		mu: sync.Mutex{},
	}

	defer scn.finish()

	body(scn)
}

const sshDirPerm = 0o700

// Checkf records a pass rule from its outcome. A failed rule fails the test
// but the scenario carries on, so the report shows every rule.
func (s *Scenario) Checkf(rule string, outcome Outcome, format string, args ...any) {
	s.T.Helper()

	detail := fmt.Sprintf(format, args...)
	passed := outcome == Pass

	s.mu.Lock()
	s.report.Checks = append(s.report.Checks, Check{Rule: rule, Passed: passed, Detail: detail})
	s.mu.Unlock()

	if !passed {
		s.T.Errorf("%s: %s", rule, detail)
	}
}

// Outcome is whether a check's rule held.
type Outcome bool

// Outcomes.
const (
	Pass Outcome = true
	Fail Outcome = false
)

// Holds turns a condition into an Outcome.
func Holds(condition bool) Outcome {
	return Outcome(condition)
}

// Metric records a number for the report.
func (s *Scenario) Metric(key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.report.Metrics[key] = value
}

// Notef records a line for the report.
func (s *Scenario) Notef(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.report.Notes = append(s.report.Notes, fmt.Sprintf(format, args...))
}

// Visitors stores a window of the recorder's stats in the report.
func (s *Scenario) Visitors(stats *VisitorStats) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.report.Visitors = stats
}

// Must fails the scenario now when err is set.
func (s *Scenario) Must(err error, what string) {
	s.T.Helper()

	if err != nil {
		s.T.Fatalf("%s: %v", what, err)
	}
}

// MustCLI fails the scenario when a CLI run failed, quoting its output.
func (s *Scenario) MustCLI(run CLIRun) {
	s.T.Helper()

	if run.Err != nil {
		s.T.Fatalf("nextdeploy %s failed after %v: %v\n%s", strings.Join(run.Args, " "), run.Duration.Round(time.Second),
			run.Err, tail(run.Output))
	}
}

// tail is the last cliTail bytes of text.
func tail(text string) string {
	if len(text) <= cliTail {
		return text
	}

	return "…" + text[len(text)-cliTail:]
}

// App prepares an app variant and writes its nextdeploy.yml for nodes.
func (s *Scenario) App(variant AppVariant, behindCloudflare bool, nodes ...*Node) *App {
	s.T.Helper()

	app, err := s.Env.prepareApp(s.Ctx(), variant)
	s.Must(err, "prepare app "+variant.Release)

	s.Configure(app, behindCloudflare, nodes...)

	return app
}

// Configure rewrites the app's nextdeploy.yml, with app.WAF as app.waf.mode.
func (s *Scenario) Configure(app *App, behindCloudflare bool, nodes ...*Node) {
	s.T.Helper()

	servers := make([]ServerEntry, 0, len(nodes))
	for _, node := range nodes {
		servers = append(servers, ServerEntry{Name: node.Name, Addr: node.SSHAddr})
	}

	s.Must(app.WriteConfig(AppConfig{
		BehindCloudflare: behindCloudflare, WAF: app.WAF, Servers: servers, KeyPath: s.Env.KeyPath,
	}), "write nextdeploy.yml")
}

// Node starts web-NN.
func (s *Scenario) Node(index int) *Node {
	s.T.Helper()

	node, err := s.Topo.AddNode(s.Ctx(), index)
	s.Must(err, fmt.Sprintf("start web-%02d", index))

	return node
}

// Prepare runs `nextdeploy prepare` against the app's configured server.
// Nodes only have a root login, hence --allow-root.
func (s *Scenario) Prepare(app *App) {
	s.T.Helper()

	s.MustCLI(s.CLI.Run(s.Ctx(), app, "prepare", "--allow-root"))
}

// Ship runs `nextdeploy ship`.
func (s *Scenario) Ship(app *App) {
	s.T.Helper()

	s.MustCLI(s.CLI.Run(s.Ctx(), app, "ship"))
}

// DirectDoor is a front door straight to a node's Caddy (T1).
func DirectDoor(node *Node) *FrontDoor {
	return NewFrontDoor(node.Name, node.HTTPSAddr, "https")
}

// EdgeDoor is the edge's front door (T2, T4).
func (s *Scenario) EdgeDoor() *FrontDoor {
	return NewFrontDoor("edge", s.Topo.EdgeAddr, "http")
}

// WaitServing waits until door answers / with release.
func (s *Scenario) WaitServing(door *FrontDoor, release string, timeout time.Duration) {
	s.T.Helper()

	err := waitFor(s.Ctx(), timeout, pollEvery, door.Name+" serving "+release, func() error {
		status, body := door.Probe(s.Ctx(), "/")
		if status == http.StatusOK && releaseOf(body) == release {
			return nil
		}

		return fmt.Errorf("%w: status %d release %q", errWaitTimedOut, status, releaseOf(body))
	})
	s.Must(err, "wait for release "+release)
}

// finish writes the report, saves node logs on failure and tears down.
func (s *Scenario) finish() {
	t := s.T
	failed := t.Failed()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.Ctx()), cleanupTimeout)
	defer cancel()

	if failed {
		s.saveNodeLogs(ctx)
	}

	s.report.Finished = time.Now()
	s.report.Seconds = s.report.Finished.Sub(s.report.Started).Seconds()
	s.report.Passed = !failed

	if stats := s.Rec.Stats(); stats.Requests > 0 && s.report.Visitors == nil {
		s.report.Visitors = &stats
	}

	path, err := s.report.write(s.Env.Out)
	if err != nil {
		t.Errorf("write report: %v", err)
	}

	t.Logf("\n%s  report: %s\n  logs:   %s", s.report.summary(), path, s.LogDir)

	if (failed && keepOnFailure()) || keepAlways() {
		t.Logf("keeping %s containers (SIM_KEEP)", s.Topo.name)

		return
	}

	err = s.Topo.Close(ctx)
	if err != nil {
		t.Errorf("cleanup: %v", err)
	}
}

// saveNodeLogs copies every node's journal into the log directory.
func (s *Scenario) saveNodeLogs(ctx context.Context) {
	for _, node := range s.Topo.Nodes {
		err := node.SaveLogs(ctx, s.LogDir)
		if err != nil {
			s.T.Logf("save %s logs: %v", node.Name, err)
		}
	}
}

// runInBackground keeps tabs clicking until the returned stop is called;
// stop waits for them to finish.
func (s *Scenario) runInBackground(tabs []*Tab, think time.Duration) (stop func()) {
	loadCtx, cancel := context.WithCancel(s.Ctx())

	var group sync.WaitGroup

	group.Go(func() { RunTabs(loadCtx, tabs, think) })

	return func() {
		cancel()
		group.Wait()
	}
}
