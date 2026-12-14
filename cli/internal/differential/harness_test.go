//go:build differential

package differential

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	// localAuthSecret signs the session cookies on both local sides. It
	// only ever exists in this test.
	localAuthSecret = "differential-test-auth-secret-not-a-real-secret"
	localInvite     = "differential-invite"
	// localBetterAuthSecret signs the test dashboard's Better Auth sessions.
	localBetterAuthSecret = "differential-better-auth-secret-0123456789abcdef"

	sessionTTL = time.Hour

	// defaultISRWait bounds each wait of the ISR scenario for a cache state.
	defaultISRWait = 15 * time.Second
	// previewPace keeps a run against a real preview under the guard's 60
	// requests a minute: there every request has the same client IP, while
	// locally each scenario sends its own cf-connecting-ip.
	previewPace = 1100 * time.Millisecond

	requestTimeout = 60 * time.Second

	sideReference  = "reference"
	sideCloudflare = "cloudflare"

	userAID    = "diff-user-a"
	userAEmail = "a@differential.test"
	userBID    = "diff-user-b"
	userBEmail = "b@differential.test"
)

// testUser is a seeded lab user the harness signs session cookies for.
type testUser struct {
	ID    string
	Email string
}

func userA() testUser { return testUser{ID: userAID, Email: userAEmail} }
func userB() testUser { return testUser{ID: userBID, Email: userBEmail} }

// harnessEnv is the run's configuration, read from the environment.
type harnessEnv struct {
	repoRoot    string
	frontendDir string
	jsDir       string
	outDir      string
	runID       string

	// The knobs, one per environment variable (see doc.go).
	reuse          bool          // DIFF_REUSE=1.
	referenceURL   string        // DIFF_REFERENCE_URL.
	targetURL      string        // DIFF_TARGET_URL.
	authSecret     string        // DIFF_AUTH_SECRET.
	isrWait        time.Duration // DIFF_ISR_WAIT_SECONDS.
	network        bool          // DIFF_NETWORK=1.
	only           string        // DIFF_ONLY.
	workerdBin     string        // WORKERD_BIN.
	allowKnownBugs bool          // DIFF_ALLOW_KNOWN_BUGS=1.
	hold           time.Duration // DIFF_HOLD.
}

func loadHarnessEnv(t *testing.T) *harnessEnv {
	t.Helper()

	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	must(t, err)

	env := &harnessEnv{
		repoRoot:       root,
		frontendDir:    filepath.Join(root, "frontend"),
		jsDir:          filepath.Join(root, "test", "differential"),
		outDir:         envOr("DIFF_OUT", filepath.Join(root, "test", "differential", "out")),
		runID:          strconv.FormatInt(time.Now().Unix(), 36),
		reuse:          os.Getenv("DIFF_REUSE") == "1",
		referenceURL:   strings.TrimRight(os.Getenv("DIFF_REFERENCE_URL"), "/"),
		targetURL:      strings.TrimRight(os.Getenv("DIFF_TARGET_URL"), "/"),
		authSecret:     envOr("DIFF_AUTH_SECRET", localAuthSecret),
		isrWait:        envSeconds(t, "DIFF_ISR_WAIT_SECONDS", defaultISRWait),
		network:        os.Getenv("DIFF_NETWORK") == "1",
		only:           os.Getenv("DIFF_ONLY"),
		workerdBin:     os.Getenv("WORKERD_BIN"),
		allowKnownBugs: os.Getenv("DIFF_ALLOW_KNOWN_BUGS") == "1",
		hold:           envSeconds(t, "DIFF_HOLD", 0),
	}

	if env.targetURL != "" && os.Getenv("DIFF_AUTH_SECRET") == "" {
		t.Fatal("DIFF_TARGET_URL needs DIFF_AUTH_SECRET (the preview's AUTH_SECRET) to sign the test users' session cookies")
	}

	for _, u := range []string{env.targetURL, env.referenceURL} {
		if strings.Contains(u, "nextdeploy.org") {
			t.Fatal("refusing to run against nextdeploy.org: point DIFF_TARGET_URL at a preview deploy")
		}
	}

	must(t, os.MkdirAll(env.outDir, dirPerm))

	return env
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}

	return fallback
}

func envSeconds(t *testing.T, name string, fallback time.Duration) time.Duration {
	t.Helper()

	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}

	secs, err := strconv.Atoi(raw)
	must(t, err)

	return time.Duration(secs) * time.Second
}

// secrets are the Worker secrets (secret_text bindings) and the reference
// server's environment: the same values on both sides.
func (e *harnessEnv) secrets() map[string]string {
	return map[string]string{
		"AUTH_SECRET":        e.authSecret,
		"LAB_INVITE_CODE":    localInvite,
		"BETTER_AUTH_SECRET": localBetterAuthSecret,
	}
}

// runtimeVars are set on both sides at runtime, never at build time, so the
// build is the one production would get.
func (*harnessEnv) runtimeVars() map[string]string {
	return map[string]string{"NEXTDEPLOY_LAB": "1"}
}

// migrations returns frontend/migrations/*.sql in filename order, as `ship`
// applies them.
func (e *harnessEnv) migrations() ([]string, error) {
	dir := filepath.Join(e.frontendDir, "migrations")

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations: %w", err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".sql") {
			names = append(names, entry.Name())
		}
	}

	slices.Sort(names)

	out := make([]string, 0, len(names))

	for _, name := range names {
		raw, readErr := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- repo migrations.
		if readErr != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, readErr)
		}

		out = append(out, string(raw))
	}

	return out, nil
}

// seedSQL creates the two lab users. Their password hash is a placeholder:
// the harness signs session cookies itself and never logs in.
func seedSQL() string {
	var sql strings.Builder

	for _, user := range []testUser{userA(), userB()} {
		fmt.Fprintf(&sql, "INSERT OR IGNORE INTO lab_users (id, email, password_hash, created_at) "+
			"VALUES ('%s', '%s', 'pbkdf2$1$00$00', 0);\n", user.ID, user.Email)
	}

	return sql.String()
}

// sessionCookie signs a session the way frontend/lib/lab/session.ts and
// NextDeploy's edge guard verify it.
func sessionCookie(secret string, user testUser) string {
	payload, err := json.Marshal(map[string]any{
		"sub": user.ID, "email": user.Email, "exp": time.Now().Add(sessionTTL).Unix(),
	})
	if err != nil {
		panic(err) // Strings and an int always encode.
	}

	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(encoded))

	return "session=" + encoded + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

// TestDifferential builds once, starts both sides, runs every scenario on
// both at the same time, and fails on any difference the allow-list does not
// explain as intended.
func TestDifferential(t *testing.T) {
	env := loadHarnessEnv(t)
	ctx := t.Context()

	var info *stageInfo
	if env.targetURL == "" || env.referenceURL == "" {
		info = buildAndStage(ctx, t, env)
	}

	ref := startReference(ctx, t, env)
	target := startCloudflare(ctx, t, env, info)

	allow, err := loadAllowList(filepath.Join(env.jsDir, "allowlist.json"))
	must(t, err)

	rep := runScenarios(t, env, ref, target, allow)
	must(t, rep.write(env.outDir))
	t.Logf("report: %s", filepath.Join(env.outDir, "report.txt"))

	if env.hold > 0 {
		t.Logf("DIFF_HOLD: reference %s, cloudflare %s for %s", ref.base, target.base, env.hold)
		time.Sleep(env.hold)
	}

	for i := range rep.Unexplained {
		t.Errorf("unexplained: %s", rep.Unexplained[i].String())
	}

	for i := range rep.KnownBugs {
		if env.allowKnownBugs {
			t.Logf("known bug: %s", rep.KnownBugs[i].String())
		} else {
			t.Errorf("known bug (DIFF_ALLOW_KNOWN_BUGS=1 to tolerate): %s", rep.KnownBugs[i].String())
		}
	}

	for _, msg := range rep.Errors {
		t.Errorf("%s", msg)
	}

	for _, entry := range rep.StaleAllow {
		t.Logf("allow-list entry matched nothing this run: %s", entry)
	}
}

// sideCtx is one side of the comparison: where it answers and how to ask.
type sideCtx struct {
	ctx    context.Context //nolint:containedctx // the side's run context, used by every probe sent to it.
	name   string
	base   string
	pace   time.Duration
	env    *harnessEnv
	client *http.Client
}

func newSide(ctx context.Context, name, base string, pace time.Duration, env *harnessEnv) *sideCtx {
	return &sideCtx{
		ctx:  ctx,
		name: name,
		base: base,
		pace: pace,
		env:  env,
		client: &http.Client{
			Transport: nil,
			Jar:       nil,
			Timeout:   requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}
