//go:build differential

package differential

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

const (
	startTimeout = 90 * time.Second
	pollEvery    = 250 * time.Millisecond
	stopGrace    = 5 * time.Second
	healthWait   = 5 * time.Second
)

var (
	errNoWorkerd   = errors.New("workerd not found: set WORKERD_BIN, or run `npm ci` at the repo root (devDependency workerd)")
	errListenAddr  = errors.New("unexpected listener address")
	errNotHealthly = errors.New("did not answer /api/health with 200 (see the logs in the out dir)")
)

// startReference runs `next start` on the build in frontend/.next with the
// binding stand-ins from test/differential/reference-preload.mjs.
func startReference(ctx context.Context, t *testing.T, env *harnessEnv) *sideCtx {
	t.Helper()

	if env.referenceURL != "" {
		return newSide(ctx, sideReference, env.referenceURL, 0, env)
	}

	port := freePort(ctx, t)
	// localhost, not 127.0.0.1: Next's NextURL turns 127.0.0.1 into
	// localhost, so on a server started with -H 127.0.0.1 a proxy rewrite
	// to req.nextUrl looks like another origin and next start proxies it
	// over HTTP to itself, running the proxy a second time. Behind a real
	// host name that never happens.
	base := "http://localhost:" + strconv.Itoa(port)
	dbPath := filepath.Join(env.outDir, "reference-d1.sqlite")
	must(t, removeIfPresent(dbPath))
	// next start keeps its ISR regenerations in .next/server/route-cache and
	// reads the build's prerenders from .next/server/app only where that
	// holds no entry. Dropping it starts a reused build (DIFF_REUSE=1) from
	// the build's pages, as the Worker starts from the staged release.
	must(t, os.RemoveAll(filepath.Join(env.frontendDir, ".next", "server", "route-cache")))

	vars := map[string]string{
		"NODE_OPTIONS":        "--import=" + filepath.Join(env.jsDir, "reference-preload.mjs"),
		"DIFF_D1_PATH":        dbPath,
		"DIFF_MIGRATIONS_DIR": filepath.Join(env.frontendDir, "migrations"),
		"DIFF_SEED_SQL":       writeSeed(t, env),
		"DIFF_SELF_URL":       base,
		"NODE_ENV":            "production",
	}
	maps.Copy(vars, env.secrets())
	maps.Copy(vars, env.runtimeVars())

	next := filepath.Join(env.frontendDir, "node_modules", ".bin", "next")
	// #nosec G204 -- the repo's own next binary with fixed arguments.
	cmd := exec.CommandContext(ctx, next, "start", "-p", strconv.Itoa(port), "-H", "localhost")
	cmd.Dir = env.frontendDir

	startProcess(t, cmd, vars, filepath.Join(env.outDir, "reference.log"))
	must(t, waitHealthy(ctx, base))

	return newSide(ctx, sideReference, base, 0, env)
}

// startCloudflare runs the staged Worker in workerd, or uses DIFF_TARGET_URL.
func startCloudflare(ctx context.Context, t *testing.T, env *harnessEnv, info *stageInfo) *sideCtx {
	t.Helper()

	if env.targetURL != "" {
		return newSide(ctx, sideCloudflare, env.targetURL, previewPace, env)
	}

	bin, err := findWorkerd(env)
	must(t, err)

	port := freePort(ctx, t)
	base := "http://localhost:" + strconv.Itoa(port)

	vars := map[string]string{}
	maps.Copy(vars, info.PlainText)
	maps.Copy(vars, env.runtimeVars())

	// A fresh D1 each run, and the current wrapper modules even when the
	// release itself is reused.
	storage := filepath.Join(info.Dir, "do-storage")
	must(t, os.RemoveAll(storage))
	must(t, os.MkdirAll(storage, dirPerm))
	must(t, copyWrapperModules(env, info.Dir))

	configPath := filepath.Join(info.Dir, "workerd.capnp")
	must(t, os.WriteFile(configPath, []byte(workerdConfig(info, port, vars)), filePerm))

	// #nosec G204 -- workerd from the repo's devDependencies or WORKERD_BIN.
	cmd := exec.CommandContext(ctx, bin, "serve", "--experimental", configPath)
	cmd.Dir = info.Dir

	startProcess(t, cmd, nil, filepath.Join(env.outDir, "workerd.log"))
	must(t, waitHealthy(ctx, base))

	return newSide(ctx, sideCloudflare, base, 0, env)
}

func findWorkerd(env *harnessEnv) (string, error) {
	for _, candidate := range []string{env.workerdBin, filepath.Join(env.repoRoot, "node_modules", ".bin", "workerd")} {
		if candidate == "" {
			continue
		}

		_, err := os.Stat(candidate)
		if err == nil {
			return candidate, nil
		}
	}

	return "", errNoWorkerd
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

func writeSeed(t *testing.T, env *harnessEnv) string {
	t.Helper()

	path := filepath.Join(env.outDir, "seed.sql")
	must(t, os.WriteFile(path, []byte(seedSQL()), filePerm))

	return path
}

// startProcess starts cmd in its own process group with its output in
// logPath, and stops the whole group when the test ends.
func startProcess(t *testing.T, cmd *exec.Cmd, vars map[string]string, logPath string) {
	t.Helper()

	logFile, err := os.Create(logPath) // #nosec G304 -- under the test's out dir.
	must(t, err)

	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Env = os.Environ()
	for name, value := range vars {
		cmd.Env = append(cmd.Env, name+"="+value)
	}

	cmd.Cancel = func() error { return signalGroup(cmd, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace

	must(t, cmd.Start())

	t.Cleanup(func() {
		stopGroup(t, cmd)

		closeErr := logFile.Close()
		if closeErr != nil {
			t.Logf("close %s: %v", logPath, closeErr)
		}
	})
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("signal process group %d: %w", cmd.Process.Pid, err)
	}

	return nil
}

// stopGroup asks the process group to stop, then kills it after stopGrace.
func stopGroup(t *testing.T, cmd *exec.Cmd) {
	t.Helper()

	err := signalGroup(cmd, syscall.SIGTERM)
	if err != nil {
		t.Log(err)
	}

	done := make(chan struct{})

	go func() {
		// Stopped on purpose: the exit status says nothing about the test.
		waitErr := cmd.Wait()
		if waitErr != nil {
			t.Logf("%s stopped: %v", filepath.Base(cmd.Path), waitErr)
		}

		close(done)
	}()

	select {
	case <-done:
	case <-time.After(stopGrace):
		err = signalGroup(cmd, syscall.SIGKILL)
		if err != nil {
			t.Log(err)
		}
	}
}

func waitHealthy(ctx context.Context, base string) error {
	deadline := time.Now().Add(startTimeout)
	client := &http.Client{Transport: nil, CheckRedirect: nil, Jar: nil, Timeout: healthWait}

	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", http.NoBody)
		if err != nil {
			return fmt.Errorf("health request: %w", err)
		}

		res, err := client.Do(req)
		if err == nil {
			closeErr := res.Body.Close()
			if closeErr == nil && res.StatusCode == http.StatusOK {
				return nil
			}
		}

		time.Sleep(pollEvery)
	}

	return fmt.Errorf("%s %w within %s", base, errNotHealthly, startTimeout)
}

func freePort(ctx context.Context, t *testing.T) int {
	t.Helper()

	var config net.ListenConfig

	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	must(t, err)

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal(errListenAddr)
	}

	must(t, listener.Close())

	return addr.Port
}
