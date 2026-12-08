package nextcompile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/protection"
)

func TestEmitProtectionConfig_NilWritesNull(t *testing.T) {
	dir := t.TempDir()

	path, err := EmitProtectionConfig(nil, dir)
	if err != nil {
		t.Fatalf("EmitProtectionConfig: %v", err)
	}

	data, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	if strings.TrimSpace(string(data)) != "null" {
		t.Errorf("nil protection should emit `null`, got %q", data)
	}

	if filepath.Base(path) != "protection.json" {
		t.Errorf("unexpected path %s", path)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != compilerOutputFilePerm {
		t.Errorf("protection.json perm = %o, want %o", perm, compilerOutputFilePerm)
	}
}

func TestEmitProtectionConfig_Errors(t *testing.T) {
	t.Run("out dir is a file", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "file")

		err := os.WriteFile(outFile, []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = EmitProtectionConfig(nil, outFile)
		if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
			t.Fatalf("err = %v, want mkdir error", err)
		}
	})

	t.Run("protection.json is a directory", func(t *testing.T) {
		outDir := t.TempDir()

		err := os.MkdirAll(filepath.Join(outDir, "_nextdeploy", "protection.json"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, err = EmitProtectionConfig(nil, outDir)
		if err == nil || !strings.Contains(err.Error(), "write protection.json") {
			t.Fatalf("err = %v, want write error", err)
		}
	})
}

func TestProtectionConfigBytes_NilIsNullLine(t *testing.T) {
	got, err := protectionConfigBytes(nil)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "null\n" {
		t.Errorf("protectionConfigBytes(nil) = %q, want %q", got, "null\n")
	}
}

func TestEmitProtectionConfig_WritesRuntimeJSON(t *testing.T) {
	policy, err := protection.BuildRuntime(&protection.Config{
		Enabled:     true,
		PublicPaths: nil,
		Auth: &protection.Auth{
			SecretEnv:      "",
			CookieName:     "",
			ProtectedPaths: nil,
			LoginPath:      "",
		},
		RateLimit:         nil,
		Allow:             nil,
		Deny:              nil,
		TrustForwardedFor: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()

	path, err := EmitProtectionConfig(policy, dir)
	if err != nil {
		t.Fatalf("EmitProtectionConfig: %v", err)
	}

	data, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	got := string(data)
	for _, frag := range []string{`"version": 1`, `"secretEnv": "AUTH_SECRET"`, `"publicPaths"`} {
		if !strings.Contains(got, frag) {
			t.Errorf("protection.json missing %q\n%s", frag, got)
		}
	}
}

// The worker entry must import the guard + protection policy and wire both into
// the tables object so the dispatcher can run the guard.
func TestWorkerEntry_WiresGuardAndProtection(t *testing.T) {
	dir := t.TempDir()

	path, err := EmitWorkerEntry(dir)
	if err != nil {
		t.Fatalf("EmitWorkerEntry: %v", err)
	}

	data, err := os.ReadFile(path) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	src := string(data)
	for _, frag := range []string{
		`import { runGuard } from "./runtime/guard.mjs"`,
		`import protection from "./protection.json"`,
		`guard: runGuard`,
		`protection,`,
	} {
		if !strings.Contains(src, frag) {
			t.Errorf("worker_entry.mjs missing %q\n%s", frag, src)
		}
	}
}

// The dispatcher source (shipped as-is) must invoke the guard before routing.
func TestDispatcher_InvokesGuardFirst(t *testing.T) {
	dir := t.TempDir()

	_, err := ExtractRuntime(dir)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "_nextdeploy", "runtime", "dispatcher.mjs")) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	src := string(data)
	if !strings.Contains(src, "tables.guard") || !strings.Contains(src, "tables.protection") {
		t.Errorf("dispatcher.mjs does not invoke the protection guard:\n%.600s", src)
	}
	// Guard must run before every later stage: redirects, /_next/image,
	// middleware, Server Actions and routing.
	guardIdx := strings.Index(src, "tables.guard(")
	for _, stage := range []string{
		"trailingSlashRedirect(url",
		"handleImageRequest(request",
		"runMiddlewareStack(request",
		"tryServerAction(request",
		"tryRouteDispatch(request",
	} {
		stageIdx := strings.Index(src, stage)
		if guardIdx < 0 || stageIdx < 0 || guardIdx > stageIdx {
			t.Errorf("guard must run before %s (guard=%d stage=%d)", stage, guardIdx, stageIdx)
		}
	}
}
