package core

// These tests chdir into temp projects and set process env, so they are not
// parallel.

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// dotenvTestLoad runs LoadLocalSecrets with its log captured.
func dotenvTestLoad(t *testing.T, cfg *config.NextDeployConfig) (got map[string]string, logged string) {
	t.Helper()

	log, buf := testLogger()

	got, err := mergeSecretSources(t.Context(), cfg, log)
	if err != nil {
		t.Fatalf("LoadLocalSecrets: %v", err)
	}

	return got, buf.String()
}

// A gitignored local .env was pushed to the production Worker next to the
// project's Doppler secrets (#162). With Doppler in use, the root .env is
// not a source unless secrets.files names it.
func TestLoadLocalSecrets_DopplerProjectDoesNotPushRootDotenv(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)
	t.Setenv("DOPPLER_TOKEN", "dp.st.x")
	t.Setenv("AUTH_SECRET", "from-doppler")
	fakeDoppler(t, `{"AUTH_SECRET":{}}`, 0)

	writeFile(t, ".env", "POSTGRES_URL=postgres://localhost\nREDIS_URL=redis://localhost\n")

	got, logged := dotenvTestLoad(t, configWithFiles())

	if got["AUTH_SECRET"] != "from-doppler" {
		t.Fatalf("AUTH_SECRET = %q", got["AUTH_SECRET"])
	}

	if _, ok := got["POSTGRES_URL"]; ok {
		t.Fatalf("the local .env was pushed: %v", keysOf(got))
	}

	if !strings.Contains(logged, "Not pushing the 2 key(s) in .env (POSTGRES_URL, REDIS_URL)") ||
		!strings.Contains(logged, "come from Doppler") {
		t.Errorf("no skip notice:\n%s", logged)
	}
}

func TestLoadLocalSecrets_SecretsFilesNamingDotenvLoadIt(t *testing.T) {
	t.Chdir(t.TempDir())
	clearDopplerEnv(t)

	writeFile(t, ".env", "FROM_DOTENV=1\n")
	writeFile(t, "prod.env", "FROM_PROD=1\n")

	got, logged := dotenvTestLoad(t, configWithFiles("./.env", "prod.env"))

	if got["FROM_DOTENV"] != "1" || got["FROM_PROD"] != "1" {
		t.Fatalf("got %v", keysOf(got))
	}

	if strings.Contains(logged, "Not pushing") || strings.Contains(logged, "to production") {
		t.Errorf("a declared .env is on purpose:\n%s", logged)
	}

	for _, want := range []string{"Secrets from ./.env (1): FROM_DOTENV", "Secrets from prod.env (1): FROM_PROD"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %q:\n%s", want, logged)
		}
	}
}

// With no other source, the root .env is still loaded, and a production
// deploy names its keys in a warning; a preview environment doesn't.
func TestLoadLocalSecrets_OnlyDotenvWarnsForProduction(t *testing.T) {
	for _, env := range []string{"", "production", "pr-7"} {
		t.Run("env="+env, func(t *testing.T) {
			t.Chdir(t.TempDir())
			clearDopplerEnv(t)

			writeFile(t, ".env", "DATABASE_URL=postgres://localhost\n")

			cfg := configWithFiles()
			cfg.App.Environment = env

			got, logged := dotenvTestLoad(t, cfg)
			if got["DATABASE_URL"] == "" {
				t.Fatalf("the only source must still load: %v", keysOf(got))
			}

			warned := strings.Contains(logged, "Pushing 1 key(s) from .env to production: DATABASE_URL")
			if warned != (env != "pr-7") {
				t.Errorf("warned=%v for env %q:\n%s", warned, env, logged)
			}

			if !strings.Contains(logged, "Secrets from .env (1): DATABASE_URL") {
				t.Errorf("no source line:\n%s", logged)
			}
		})
	}
}

// The source line names, for each key, the source whose value won.
func TestLoadedSecrets_OriginIsTheWinningSource(t *testing.T) {
	loaded := newLoadedSecrets()
	loaded.add("a.env", map[string]string{"SHARED": "a", "ONLY_A": "a"})
	loaded.add("Doppler", map[string]string{"SHARED": "d"})

	if got := strings.Join(loaded.fromSource("a.env"), ","); got != "ONLY_A" {
		t.Errorf("a.env = %q", got)
	}

	if got := strings.Join(loaded.fromSource("Doppler"), ","); got != "SHARED" {
		t.Errorf("Doppler = %q", got)
	}
}
