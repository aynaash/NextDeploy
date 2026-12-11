package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var (
	errRemoteTestSSH      = errors.New("ssh down")
	errRemoteTestServer   = errors.New("no deployment server")
	errRemoteTestExec     = errors.New("remote command failed")
	errRemoteTestClose    = errors.New("close failed")
	errRemoteTestProvider = errors.New("provider failed")
)

// fakeSSHSession is an in-memory sshDeploySession. Each ExecuteCommand call
// is recorded; the reply comes from replies (matched by substring) or output.
type fakeSSHSession struct {
	mu         sync.Mutex
	serverName string
	serverErr  error
	output     string
	execErr    error
	replies    map[string]string
	closeErr   error
	commands   []string
	stdins     []string
	closed     int
	uploadErr  error
	uploads    []string
	// failOn fails any command containing one of its keys with that error.
	failOn map[string]error
}

func newFakeSSHSession() *fakeSSHSession {
	return &fakeSSHSession{
		mu:         sync.Mutex{},
		serverName: "prod",
		serverErr:  nil,
		output:     "",
		execErr:    nil,
		replies:    map[string]string{},
		closeErr:   nil,
		commands:   nil,
		stdins:     nil,
		closed:     0,
		uploadErr:  nil,
		uploads:    nil,
		failOn:     map[string]error{},
	}
}

func (f *fakeSSHSession) Target() (string, error) {
	return f.serverName, f.serverErr
}

func (f *fakeSSHSession) ExecuteCommand(
	_ context.Context, _, command string, stream io.Writer,
) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.commands = append(f.commands, command)

	out := f.output

	for match, reply := range f.replies {
		if strings.Contains(command, match) {
			out = reply
		}
	}

	if stream != nil {
		_, err := io.WriteString(stream, out)
		if err != nil {
			return "", fmt.Errorf("fake stream: %w", err)
		}
	}

	for match, failure := range f.failOn {
		if strings.Contains(command, match) {
			return out, failure
		}
	}

	return out, f.execErr
}

func (f *fakeSSHSession) ExecuteCommandWithStdin(
	ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer,
) (string, error) {
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", fmt.Errorf("fake stdin: %w", err)
	}

	f.mu.Lock()
	f.stdins = append(f.stdins, string(data))
	f.mu.Unlock()

	return f.ExecuteCommand(ctx, serverName, command, stream)
}

func (f *fakeSSHSession) UploadFile(_ context.Context, _, localPath, remotePath string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.uploads = append(f.uploads, localPath+" -> "+remotePath)

	return f.uploadErr
}

func (f *fakeSSHSession) CloseSSHConnection() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.closed++

	return f.closeErr
}

// fakeServerlessProvider overrides the serverless.Provider methods the
// commands call. The embedded interface is nil: any other method panics,
// which flags an unexpected call loudly.
type fakeServerlessProvider struct {
	serverless.Provider

	initErr     error
	resMap      serverless.ServerlessResourceMap
	resErr      error
	destroyErr  error
	secrets     map[string]string
	secretsErr  error
	setErr      error
	unsetErr    error
	setCalls    []string
	unsetCalls  []string
	destroyed   bool
	initialized bool
}

func newFakeServerlessProvider() *fakeServerlessProvider {
	return &fakeServerlessProvider{
		Provider:    nil,
		initErr:     nil,
		resMap:      statusTestEmptyResourceMap(),
		resErr:      nil,
		destroyErr:  nil,
		secrets:     map[string]string{},
		secretsErr:  nil,
		setErr:      nil,
		unsetErr:    nil,
		setCalls:    nil,
		unsetCalls:  nil,
		destroyed:   false,
		initialized: false,
	}
}

func (f *fakeServerlessProvider) Initialize(context.Context, *config.NextDeployConfig) error {
	f.initialized = true

	return f.initErr
}

func (f *fakeServerlessProvider) GetResourceMap(
	context.Context, *config.NextDeployConfig,
) (serverless.ServerlessResourceMap, error) {
	return f.resMap, f.resErr
}

func (f *fakeServerlessProvider) Destroy(context.Context, *config.NextDeployConfig) error {
	f.destroyed = true

	return f.destroyErr
}

func (f *fakeServerlessProvider) GetSecrets(context.Context, string) (map[string]string, error) {
	if f.secretsErr != nil {
		return nil, f.secretsErr
	}

	return f.secrets, nil
}

func (f *fakeServerlessProvider) SetSecret(_ context.Context, _, key, value string) error {
	f.setCalls = append(f.setCalls, key+"="+value)

	return f.setErr
}

func (f *fakeServerlessProvider) UnsetSecret(_ context.Context, _, key string) error {
	f.unsetCalls = append(f.unsetCalls, key)

	return f.unsetErr
}

// fakeCloudflarePlane is an in-memory cloudflareControlPlane.
type fakeCloudflarePlane struct {
	initErr    error
	plan       *serverless.PlanResult
	planErr    error
	applyRes   *serverless.PlanResult
	applyErr   error
	versionID  string
	promoteErr error
	applied    bool
}

func newFakeCloudflarePlane() *fakeCloudflarePlane {
	return &fakeCloudflarePlane{
		initErr:    nil,
		plan:       &serverless.PlanResult{Items: nil, Warnings: nil},
		planErr:    nil,
		applyRes:   nil,
		applyErr:   nil,
		versionID:  "",
		promoteErr: nil,
		applied:    false,
	}
}

func (f *fakeCloudflarePlane) Initialize(context.Context, *config.NextDeployConfig) error {
	return f.initErr
}

func (f *fakeCloudflarePlane) Plan(context.Context, *config.NextDeployConfig) (*serverless.PlanResult, error) {
	if f.planErr != nil {
		return nil, f.planErr
	}

	return f.plan, nil
}

func (f *fakeCloudflarePlane) Apply(context.Context, *config.NextDeployConfig) (*serverless.PlanResult, error) {
	f.applied = true

	if f.applyErr != nil {
		return nil, f.applyErr
	}

	return f.applyRes, nil
}

func (f *fakeCloudflarePlane) Promote(context.Context, *config.NextDeployConfig) (string, error) {
	return f.versionID, f.promoteErr
}

// failingRemoteDeps returns deps whose every backend fails the test when
// called. Tests replace just the backends the path under test should reach.
func failingRemoteDeps(t *testing.T) remoteCommandDeps {
	t.Helper()

	return remoteCommandDeps{
		openSSH: func(string) (sshDeploySession, error) {
			t.Error("unexpected SSH connection")

			return nil, errRemoteTestSSH
		},
		newProvider: func(string, bool) (serverless.Provider, error) {
			t.Error("unexpected serverless provider")

			return nil, errRemoteTestProvider
		},
		newCloudflare: func() cloudflareControlPlane {
			t.Error("unexpected Cloudflare provider")

			return newFakeCloudflarePlane()
		},
		rollbackServerless: func(context.Context, *config.NextDeployConfig, serverless.RollbackOptions) error {
			t.Error("unexpected serverless rollback")

			return errRemoteTestProvider
		},
		server:     "",
		allServers: false,
		verifyChecksums: func(string, []byte, []byte, io.Writer) (map[string]string, error) {
			t.Error("unexpected release checksum verification")

			return nil, errRemoteTestProvider
		},
	}
}

// sshDeps returns deps that hand out session for SSH and fail on anything
// else. The session answers prepare's release check with a release whose
// checksums the deps accept without a signature (the release key's private
// half is not available to tests).
func sshDeps(t *testing.T, session *fakeSSHSession) remoteCommandDeps {
	t.Helper()

	deps := failingRemoteDeps(t)
	deps.openSSH = func(string) (sshDeploySession, error) { return session, nil }
	deps.verifyChecksums = acceptChecksums

	if _, ok := session.replies[releaseCheckMarker]; !ok {
		session.replies[releaseCheckMarker] = signedReleaseCheck()
	}

	return deps
}

// providerDeps returns deps that hand out provider for serverless calls.
func providerDeps(t *testing.T, provider *fakeServerlessProvider) remoteCommandDeps {
	t.Helper()

	deps := failingRemoteDeps(t)
	deps.newProvider = func(string, bool) (serverless.Provider, error) { return provider, nil }

	return deps
}

// chdirWithNextDeployYAML runs the test in a fresh directory holding
// nextdeploy.yml with content (no file when content is empty). HOME points
// into the same temp tree so nothing reads the developer's real credentials.
func chdirWithNextDeployYAML(t *testing.T, content string) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))

	if content != "" {
		err := os.WriteFile(filepath.Join(dir, config.ConfigFile), []byte(content), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Chdir(dir)
}

// remoteTestVPSYAML is a minimal valid VPS config.
const remoteTestVPSYAML = `version: "1"
app:
  name: demo
  port: 3000
servers:
  - name: prod
    host: prod.example.com
    username: deploy
`

// remoteTestCloudflareYAML is a minimal valid Cloudflare serverless config.
const remoteTestCloudflareYAML = `version: "1"
target_type: serverless
app:
  name: demo
serverless:
  provider: cloudflare
  cloudflare: {}
`

// remoteTestAWSYAML is a minimal valid AWS serverless config.
const remoteTestAWSYAML = `version: "1"
target_type: serverless
app:
  name: demo
serverless:
  provider: aws
`

// captureCmdStreams runs fn with os.Stdout and os.Stderr redirected and
// returns what it wrote to each. Not safe with t.Parallel.
func captureCmdStreams(t *testing.T, action func()) (stdout, stderr string) {
	t.Helper()

	origOut, origErr := os.Stdout, os.Stderr

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	var outBuf, errBuf bytes.Buffer

	var copiers sync.WaitGroup

	copiers.Go(func() { copyForCapture(t, &outBuf, outR) })
	copiers.Go(func() { copyForCapture(t, &errBuf, errR) })

	os.Stdout, os.Stderr = outW, errW

	defer func() {
		os.Stdout, os.Stderr = origOut, origErr
	}()

	action()

	closeForCapture(t, outW)
	closeForCapture(t, errW)
	copiers.Wait()

	return outBuf.String(), errBuf.String()
}

func copyForCapture(t *testing.T, dst *bytes.Buffer, src *os.File) {
	t.Helper()

	_, err := io.Copy(dst, src)
	if err != nil {
		t.Error(err)
	}

	closeForCapture(t, src)
}

func closeForCapture(t *testing.T, file *os.File) {
	t.Helper()

	err := file.Close()
	if err != nil {
		t.Error(err)
	}
}

// withStdinText runs the test with os.Stdin reading text.
func withStdinText(t *testing.T, text string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stdin")

	err := os.WriteFile(path, []byte(text), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	orig := os.Stdin
	os.Stdin = file

	t.Cleanup(func() {
		os.Stdin = orig

		closeForCapture(t, file)
	})
}

// newCmdTestLogger returns a logger writing to the current os.Stderr.
func newCmdTestLogger() *shared.Logger {
	return shared.PackageLogger("cmdtest", "TEST")
}

// wantExitCode fails unless err is exitWith(want); want 0 means err must be nil.
func wantExitCode(t *testing.T, err error, want int) {
	t.Helper()

	if want == 0 {
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}

		return
	}

	exitErr, ok := errors.AsType[exitCodeError](err)
	if !ok {
		t.Fatalf("err = %v, want exit code %d", err, want)
	}

	if exitErr.code != want {
		t.Fatalf("exit code = %d, want %d", exitErr.code, want)
	}
}

func TestDefaultRemoteCommandDepsWiresEveryBackend(t *testing.T) {
	deps := defaultRemoteCommandDeps()
	if deps.openSSH == nil || deps.newProvider == nil || deps.newCloudflare == nil || deps.rollbackServerless == nil {
		t.Fatalf("every backend must be wired: %+v", deps)
	}

	if deps.newCloudflare() == nil {
		t.Fatal("newCloudflare returned nil")
	}

	provider, err := deps.newProvider(providerCloudflare, false)
	if err != nil || provider == nil {
		t.Fatalf("newProvider(cloudflare) = %v, %v", provider, err)
	}
}

func TestDefaultOpenSSHWithoutConfigFails(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	var (
		session sshDeploySession
		err     error
	)

	captureCmdStreams(t, func() { session, err = defaultRemoteCommandDeps().openSSH("") })

	if err == nil || session != nil {
		t.Fatalf("openSSH() without nextdeploy.yml = %v, %v; want error", session, err)
	}

	if !strings.Contains(err.Error(), "open SSH session") {
		t.Errorf("error should say what failed: %v", err)
	}
}

// statusTestEmptyResourceMap returns a zero resource map; tests set the
// fields they need.
func statusTestEmptyResourceMap() serverless.ServerlessResourceMap {
	var resMap serverless.ServerlessResourceMap

	return resMap
}
