package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6/hyperdrive"
)

// hyperdriveTestDecl builds a full declaration so tests only spell out the
// fields they care about.
func hyperdriveTestDecl(name, origin, originEnv string) config.CFHyperdriveResource {
	return config.CFHyperdriveResource{
		Name:                  name,
		Binding:               "",
		Origin:                origin,
		OriginEnv:             originEnv,
		AccessClientIDEnv:     "",
		AccessClientSecretEnv: "",
		Caching:               nil,
		Shared:                false,
	}
}

// dbTestURL assembles a connection URL from parts, so no credential-looking
// literal sits in the source.
func dbTestURL(scheme, user, password, host, database string) string {
	conn := url.URL{Scheme: scheme, Host: host, Path: "/" + database}
	if password != "" {
		conn.User = url.UserPassword(user, password)
	} else if user != "" {
		conn.User = url.User(user)
	}

	return conn.String()
}

func TestResolveHyperdriveOrigin_PostgresFullURL(t *testing.T) {
	origin := dbTestURL("postgres", "neon_user", "s3cret", "ep-cool.us-east-2.aws.neon.tech:5432", "main") +
		"?sslmode=require"

	got, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("pesastream-db", origin, "")), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	want := hyperdriveOrigin{
		scheme:   "postgres",
		host:     "ep-cool.us-east-2.aws.neon.tech",
		port:     5432,
		user:     "neon_user",
		password: "s3cret",
		database: "main",
	}
	if got != want {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestResolveHyperdriveOrigin_PostgresqlScheme(t *testing.T) {
	// "postgresql://" should normalize to scheme "postgres".
	got, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("db", dbTestURL("postgresql", "u", "p", "h.example", "dbname"), "")), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if got.scheme != "postgres" {
		t.Errorf("scheme normalization: got %q want %q", got.scheme, "postgres")
	}

	if got.port != 5432 {
		t.Errorf("default postgres port not applied: got %d", got.port)
	}
}

func TestResolveHyperdriveOrigin_MySQLDefaultPort(t *testing.T) {
	got, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("db", dbTestURL("mysql", "root", "pw", "db.internal", "app"), "")), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if got.port != 3306 || got.scheme != "mysql" {
		t.Errorf("default mysql port/scheme not applied: got %+v", got)
	}
}

func TestResolveHyperdriveOrigin_OriginEnvFallback(t *testing.T) {
	t.Setenv("NEON_TEST_URL", dbTestURL("postgres", "u", "p", "h", "d"))

	got, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("db", "", "NEON_TEST_URL")), nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if got.host != "h" || got.password != "p" {
		t.Errorf("env fallback failed: got %+v", got)
	}
}

func TestResolveHyperdriveOrigin_DotenvFallbackWhenShellEnvEmpty(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HYPERDRIVE_DOTENV_URL", "")

	line := "HYPERDRIVE_DOTENV_URL=" + dbTestURL("postgres", "u", "p", "dotenv.host:5432", "mydb") + "\n"

	err := os.WriteFile(filepath.Join(dir, ".env"), []byte(line), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	got, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("primary", "", "HYPERDRIVE_DOTENV_URL")), nil)
	if err != nil {
		t.Fatalf("expected dotenv fallback to resolve origin: %v", err)
	}

	if got.host != "dotenv.host" || got.database != "mydb" {
		t.Errorf("unexpected parsed origin: %+v", got)
	}
}

func TestResolveHyperdriveOrigin_OriginLiteralBeatsEnv(t *testing.T) {
	t.Setenv("NEON_TEST_URL", dbTestURL("postgres", "env_user", "env_pw", "env_host", "env_db"))

	decl := hyperdriveTestDecl("db", dbTestURL("postgres", "lit_user", "lit_pw", "lit_host", "lit_db"), "NEON_TEST_URL")

	got, err := resolveHyperdriveOriginWithConfig(t.Context(), &decl, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	if got.user != "lit_user" || got.host != "lit_host" {
		t.Errorf("literal origin should win: got %+v", got)
	}
}

func TestResolveHyperdriveOrigin_Errors(t *testing.T) {
	t.Chdir(t.TempDir()) // no .env to fall back to.

	cases := []struct {
		name     string
		decl     config.CFHyperdriveResource
		envName  string
		envValue string
		wantSub  string
		wantErr  error
	}{
		{
			name:     "missing both",
			decl:     hyperdriveTestDecl("db", "", ""),
			envName:  "",
			envValue: "",
			wantSub:  `hyperdrive "db": origin or origin_env is required`,
			wantErr:  errHyperdriveOriginRequired,
		},
		{
			name:     "empty env",
			decl:     hyperdriveTestDecl("db", "", "EMPTY_X"),
			envName:  "EMPTY_X",
			envValue: "",
			wantSub:  "env var EMPTY_X is empty (export EMPTY_X or run `nextdeploy secrets set EMPTY_X <url>`)",
			wantErr:  errHyperdriveOriginEnvEmpty,
		},
		{
			name:     "no scheme",
			decl:     hyperdriveTestDecl("db", "user:p@host/db", ""),
			envName:  "",
			envValue: "",
			wantSub:  "unsupported scheme",
			wantErr:  errHyperdriveUnsupportedScheme,
		},
		{
			name:     "unsupported scheme",
			decl:     hyperdriveTestDecl("db", dbTestURL("redis", "u", "p", "host", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  `unsupported scheme "redis" (want postgres/postgresql/mysql)`,
			wantErr:  errHyperdriveUnsupportedScheme,
		},
		{
			name:     "missing host",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "u", "p", "", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  "origin missing host",
			wantErr:  errHyperdriveOriginMissingHost,
		},
		{
			name:     "missing user",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "", "", "host", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  `must include user:password (got user="")`,
			wantErr:  errHyperdriveMissingUserPass,
		},
		{
			name:     "missing password",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "u", "", "host", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  "must include user:password",
			wantErr:  errHyperdriveMissingUserPass,
		},
		{
			name:     "missing database",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "u", "p", "host", ""), ""),
			envName:  "",
			envValue: "",
			wantSub:  "must include database name",
			wantErr:  errHyperdriveMissingDatabase,
		},
		{
			name:     "bad port",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "u", "p", "host:abc", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  "parse origin: not a valid URL (percent-encode special characters in the user and password, e.g. % as %25, @ as %40)",
			wantErr:  errHyperdriveOriginInvalid,
		},
		{
			name:     "port overflows int",
			decl:     hyperdriveTestDecl("db", dbTestURL("postgres", "u", "p", "host:99999999999999999999", "db"), ""),
			envName:  "",
			envValue: "",
			wantSub:  `bad port "99999999999999999999"`,
			wantErr:  errHyperdriveBadPort,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.envName != "" {
				t.Setenv(testCase.envName, testCase.envValue)
			}

			_, err := resolveHyperdriveOriginWithConfig(t.Context(), &testCase.decl, nil)
			if err == nil {
				t.Fatalf("want error containing %q, got nil", testCase.wantSub)
			}

			if !strings.Contains(err.Error(), testCase.wantSub) {
				t.Errorf("want error containing %q, got %q", testCase.wantSub, err.Error())
			}

			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("errors.Is(%v, %v) = false", err, testCase.wantErr)
			}
		})
	}
}

func TestResolveHyperdriveOrigin_InvalidURLDoesNotLeakPassword(t *testing.T) {
	_, err := resolveHyperdriveOriginWithConfig(t.Context(), new(hyperdriveTestDecl("db", "postgres://u:pa%zzss@host/db", "")), nil)
	if err == nil {
		t.Fatal("want parse error")
	}

	if strings.Contains(err.Error(), "zz") {
		t.Errorf("error leaks part of the password: %q", err)
	}
}

func TestNormalizeHyperdriveScheme(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{in: "postgres", want: "postgres", wantOK: true},
		{in: "PostgreSQL", want: "postgres", wantOK: true},
		{in: "MYSQL", want: "mysql", wantOK: true},
		{in: "redis", want: "", wantOK: false},
		{in: "", want: "", wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := normalizeHyperdriveScheme(tc.in)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("normalizeHyperdriveScheme(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestHyperdrivePort(t *testing.T) {
	cases := []struct {
		name    string
		scheme  string
		port    string
		want    int
		wantErr bool
	}{
		{name: "postgres default", scheme: "postgres", port: "", want: 5432, wantErr: false},
		{name: "mysql default", scheme: "mysql", port: "", want: 3306, wantErr: false},
		{name: "explicit", scheme: "mysql", port: "6543", want: 6543, wantErr: false},
		{name: "not a number", scheme: "postgres", port: "x", want: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hyperdrivePort(tc.scheme, tc.port)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("hyperdrivePort(%q, %q) = (%d, %v), want (%d, err=%v)",
					tc.scheme, tc.port, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestResolveSecretOrEnv(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := os.WriteFile(filepath.Join(dir, ".env"), []byte("FROM_DOTENV=  dotenv-value  \n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("FROM_SHELL", "  shell-value ")
	t.Setenv("FROM_DOTENV", "")

	cases := []struct {
		name    string
		envName string
		cfg     *config.NextDeployConfig
		want    string
	}{
		{name: "empty name", envName: "", cfg: nil, want: ""},
		{name: "shell env wins and is trimmed", envName: "FROM_SHELL", cfg: nil, want: "shell-value"},
		{name: "falls back to .env", envName: "FROM_DOTENV", cfg: nil, want: "dotenv-value"},
		{name: "falls back to .env with config", envName: "FROM_DOTENV", cfg: new(config.NextDeployConfig), want: "dotenv-value"},
		{name: "set nowhere", envName: "NOT_SET_ANYWHERE_W16", cfg: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveSecretOrEnv(t.Context(), tc.envName, tc.cfg)
			if got != tc.want {
				t.Errorf("resolveSecretOrEnv(%q) = %q, want %q", tc.envName, got, tc.want)
			}
		})
	}
}

func TestHyperdriveCachingParam(t *testing.T) {
	unset := hyperdriveCachingParam(&config.CFHyperdriveCaching{Disabled: true, MaxAge: 0, StaleWhileRevalidate: 0})
	if !unset.Disabled.Value || unset.MaxAge.Present || unset.StaleWhileRevalidate.Present {
		t.Errorf("zero durations must stay unset: %+v", unset)
	}

	set := hyperdriveCachingParam(&config.CFHyperdriveCaching{Disabled: false, MaxAge: 60, StaleWhileRevalidate: 15})
	if set.Disabled.Value || set.MaxAge.Value != 60 || set.StaleWhileRevalidate.Value != 15 {
		t.Errorf("durations not copied: %+v", set)
	}
}

func TestSetHyperdriveOrigin(t *testing.T) {
	t.Chdir(t.TempDir())

	parsed := hyperdriveOrigin{
		scheme: "postgres", host: "db.example", port: 5432, user: "app", password: "pw", database: "main",
	}

	t.Run("public origin", func(t *testing.T) {
		var body hyperdrive.HyperdriveParam

		decl := hyperdriveTestDecl("db", "", "")

		creds, err := setHyperdriveOrigin(t.Context(), &body, &decl, nil, &parsed)
		if err != nil || creds.clientID != "" || creds.clientSecret != "" {
			t.Fatalf("got (%+v, %v), want public origin", creds, err)
		}

		public, ok := body.Origin.Value.(hyperdrive.HyperdriveOriginPublicDatabaseParam)
		if !ok {
			t.Fatalf("origin type %T, want public database", body.Origin.Value)
		}

		if public.Port.Value != 5432 || public.Host.Value != "db.example" {
			t.Errorf("public origin fields wrong: %+v", public)
		}
	})

	t.Run("access protected origin", func(t *testing.T) {
		t.Setenv("HD_ACCESS_ID_W16", "client-id")
		t.Setenv("HD_ACCESS_SECRET_W16", "client-secret")

		var body hyperdrive.HyperdriveParam

		decl := hyperdriveTestDecl("db", "", "")
		decl.AccessClientIDEnv = "HD_ACCESS_ID_W16"
		decl.AccessClientSecretEnv = "HD_ACCESS_SECRET_W16"

		creds, err := setHyperdriveOrigin(t.Context(), &body, &decl, nil, &parsed)
		if err != nil || creds.clientID != "client-id" || creds.clientSecret != "client-secret" {
			t.Fatalf("got (%+v, %v), want client-id and client-secret", creds, err)
		}

		access, ok := body.Origin.Value.(hyperdrive.HyperdriveOriginAccessProtectedDatabaseBehindCloudflareTunnelParam)
		if !ok {
			t.Fatalf("origin type %T, want access-protected", body.Origin.Value)
		}

		if access.AccessClientSecret.Value != "client-secret" || access.Database.Value != "main" {
			t.Errorf("access origin fields wrong: %+v", access)
		}
	})

	t.Run("access secret missing", func(t *testing.T) {
		t.Setenv("HD_ACCESS_ID_W16", "client-id")
		t.Setenv("HD_ACCESS_SECRET_W16", "")

		var body hyperdrive.HyperdriveParam

		decl := hyperdriveTestDecl("db", "", "")
		decl.AccessClientIDEnv = "HD_ACCESS_ID_W16"
		decl.AccessClientSecretEnv = "HD_ACCESS_SECRET_W16"

		_, err := setHyperdriveOrigin(t.Context(), &body, &decl, nil, &parsed)
		if !errors.Is(err, errHyperdriveAccessCredsIncomplete) {
			t.Fatalf("got %v, want errHyperdriveAccessCredsIncomplete", err)
		}
	})
}

// hyperdriveFakeAPI serves the Hyperdrive list/create/update endpoints.
func hyperdriveFakeAPI(t *testing.T, existing []map[string]any) (api *fakeCFAPI, sent *[]map[string]any) {
	t.Helper()

	api = newFakeCFAPI(t)
	sent = &[]map[string]any{}

	api.on(http.MethodGet, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, existing)
	})
	api.on(http.MethodPost, "/hyperdrive/configs", func(writer http.ResponseWriter, req *http.Request) {
		var body map[string]any

		decodeFakeCFBody(t, req, &body)
		*sent = append(*sent, body)
		writeFakeCFResult(t, writer, map[string]any{"id": "hd-new", "name": body["name"]})
	})
	api.on(http.MethodPut, "/hyperdrive/configs/hd-existing", func(writer http.ResponseWriter, req *http.Request) {
		var body map[string]any

		decodeFakeCFBody(t, req, &body)
		*sent = append(*sent, body)
		writeFakeCFResult(t, writer, map[string]any{"id": "hd-existing", "name": body["name"]})
	})

	return api, sent
}

func TestEnsureHyperdriveWithHash_CreatesWhenMissing(t *testing.T) {
	api, sent := hyperdriveFakeAPI(t, []map[string]any{{"id": "other", "name": "someone-else"}})
	prov := api.provider()
	prov.provisioned = newResourceMap()

	decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "app", "pw", "db.example:6000", "main"), "")
	decl.Caching = &config.CFHyperdriveCaching{Disabled: false, MaxAge: 30, StaleWhileRevalidate: 0}

	configID, cfgHash, err := prov.ensureHyperdriveWithHash(context.Background(), nil, &decl)
	if err != nil {
		t.Fatalf("ensureHyperdriveWithHash: %v", err)
	}

	if configID != "hd-new" {
		t.Errorf("configID = %q, want hd-new", configID)
	}

	wantHash, err := prov.computeHyperdriveConfigHash(t.Context(), nil, &decl)
	if err != nil || cfgHash != wantHash {
		t.Errorf("hash = %q, want %q (err %v)", cfgHash, wantHash, err)
	}

	if len(*sent) != 1 {
		t.Fatalf("want 1 create request, got %d", len(*sent))
	}

	origin, ok := (*sent)[0]["origin"].(map[string]any)
	if !ok || origin["port"] != float64(6000) || origin["scheme"] != "postgres" {
		t.Errorf("unexpected origin sent: %#v", (*sent)[0]["origin"])
	}

	if _, hasCaching := (*sent)[0]["caching"]; !hasCaching {
		t.Error("caching block not sent")
	}

	if !prov.provisioned.created["hyperdrive:app-db"] {
		t.Error("create was not recorded with markCreated")
	}
}

func TestEnsureHyperdriveWithHash_UpdatesExisting(t *testing.T) {
	api, sent := hyperdriveFakeAPI(t, []map[string]any{{"id": "hd-existing", "name": "app-db"}})
	prov := api.provider()

	decl := hyperdriveTestDecl("app-db", dbTestURL("mysql", "app", "pw", "db.example", "main"), "")

	configID, _, err := prov.ensureHyperdriveWithHash(context.Background(), nil, &decl)
	if err != nil {
		t.Fatalf("ensureHyperdriveWithHash: %v", err)
	}

	if configID != "hd-existing" || len(*sent) != 1 {
		t.Errorf("configID = %q, requests = %d; want update of hd-existing", configID, len(*sent))
	}

	if api.called(http.MethodPost, "/hyperdrive/configs") {
		t.Error("must not create when a config with the same name exists")
	}
}

func TestEnsureHyperdriveWithHash_Errors(t *testing.T) {
	t.Chdir(t.TempDir())

	t.Run("bad origin never reaches the API", func(t *testing.T) {
		api, _ := hyperdriveFakeAPI(t, nil)
		prov := api.provider()
		decl := hyperdriveTestDecl("app-db", "", "")

		_, _, err := prov.ensureHyperdriveWithHash(context.Background(), nil, &decl)
		if !errors.Is(err, errHyperdriveOriginRequired) {
			t.Fatalf("got %v, want errHyperdriveOriginRequired", err)
		}

		if api.called(http.MethodGet, "/hyperdrive/configs") {
			t.Error("list must not be called for an invalid origin")
		}
	})

	t.Run("incomplete access creds", func(t *testing.T) {
		t.Setenv("HD_ONLY_ID_W16", "id")

		api, _ := hyperdriveFakeAPI(t, nil)
		prov := api.provider()
		decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")
		decl.AccessClientIDEnv = "HD_ONLY_ID_W16"

		_, _, err := prov.ensureHyperdriveWithHash(context.Background(), nil, &decl)
		if !errors.Is(err, errHyperdriveAccessCredsIncomplete) {
			t.Fatalf("got %v, want errHyperdriveAccessCredsIncomplete", err)
		}
	})

	t.Run("list failure", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodGet, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFError(t, writer, http.StatusForbidden, "denied")
		})

		decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")

		_, _, err := api.provider().ensureHyperdriveWithHash(context.Background(), nil, &decl)
		if err == nil || !strings.Contains(err.Error(), "list hyperdrive configs") {
			t.Fatalf("got %v, want list error", err)
		}
	})

	t.Run("create failure", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodGet, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFResult(t, writer, []any{})
		})
		api.on(http.MethodPost, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFError(t, writer, http.StatusBadRequest, "bad origin")
		})

		decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")

		_, _, err := api.provider().ensureHyperdriveWithHash(context.Background(), nil, &decl)
		if err == nil || !strings.Contains(err.Error(), `create hyperdrive "app-db"`) {
			t.Fatalf("got %v, want create error", err)
		}
	})

	t.Run("update failure", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodGet, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFResult(t, writer, []map[string]any{{"id": "hd-existing", "name": "app-db"}})
		})
		api.on(http.MethodPut, "/hyperdrive/configs/hd-existing", func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFError(t, writer, http.StatusBadRequest, "bad origin")
		})

		decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")

		_, _, err := api.provider().ensureHyperdriveWithHash(context.Background(), nil, &decl)
		if err == nil || !strings.Contains(err.Error(), `update hyperdrive "app-db"`) {
			t.Fatalf("got %v, want update error", err)
		}
	})
}

func TestFindHyperdriveID_NotFoundIsNotAnError(t *testing.T) {
	api := newFakeCFAPI(t) // no routes: every request gets a 404.

	id, err := api.provider().findHyperdriveID(context.Background(), "app-db")
	if err != nil || id != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil) on 404", id, err)
	}
}

func TestComputeHyperdriveConfigHash(t *testing.T) {
	prov := newOfflineCFTestProvider()
	decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")

	first, err := prov.computeHyperdriveConfigHash(t.Context(), nil, &decl)
	if err != nil || first == "" {
		t.Fatalf("got (%q, %v)", first, err)
	}

	decl.Caching = &config.CFHyperdriveCaching{Disabled: true, MaxAge: 0, StaleWhileRevalidate: 0}

	second, err := prov.computeHyperdriveConfigHash(t.Context(), nil, &decl)
	if err != nil || second == first {
		t.Errorf("caching change must alter the hash: %q vs %q (err %v)", first, second, err)
	}

	t.Chdir(t.TempDir())

	_, err = prov.computeHyperdriveConfigHash(t.Context(), nil, new(hyperdriveTestDecl("app-db", "", "")))
	if !errors.Is(err, errHyperdriveOriginRequired) {
		t.Errorf("got %v, want errHyperdriveOriginRequired", err)
	}
}

func TestLookupStoredConfigHash(t *testing.T) {
	useTempStateDir(t)

	prov := newOfflineCFTestProvider()
	if got := prov.lookupStoredConfigHash("hyperdrive", "app-db"); got != "" {
		t.Errorf("no API token: got %q, want empty", got)
	}

	prov.apiToken = "test-token"
	if got := prov.lookupStoredConfigHash("hyperdrive", "app-db"); got != "" {
		t.Errorf("no manifest: got %q, want empty", got)
	}

	key, err := prov.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(&cfstate.Record{
		Kind: "hyperdrive", Name: "app-db", ID: "hd-1", UpdatedAt: "", ConfigHash: "abc123",
		Protected: false, Adopted: false, Jurisdiction: "", DeletedAt: "",
	})

	err = cfstate.Save(prov.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	if got := prov.lookupStoredConfigHash("hyperdrive", "app-db"); got != "abc123" {
		t.Errorf("got %q, want abc123", got)
	}

	if got := prov.lookupStoredConfigHash("d1", "app-db"); got != "" {
		t.Errorf("same name, other kind: got %q, want empty", got)
	}
}

// The fingerprint covers the database password and is synced to R2 with
// cfstate, so it must be a slow argon2id hash, salted per database, that
// never contains the password and still detects a password change.
func TestHashHyperdriveConfig_ProtectsThePassword(t *testing.T) {
	t.Parallel()

	noAccess := hyperdriveAccess{clientID: "", clientSecret: ""}
	origin := hyperdriveOrigin{scheme: "postgres", host: "db.example.com", port: 5432, user: "app", password: "hunter2", database: "shop"}

	first := hashHyperdriveConfig(&origin, &noAccess, nil)
	if !strings.HasPrefix(first, hyperdriveHashPrefix) || len(first) != len(hyperdriveHashPrefix)+2*hyperdriveHashLen {
		t.Fatalf("hash = %q, want %s followed by %d hex bytes", first, hyperdriveHashPrefix, hyperdriveHashLen)
	}

	if again := hashHyperdriveConfig(&origin, &noAccess, nil); again != first {
		t.Errorf("not deterministic: %q then %q", first, again)
	}

	if strings.Contains(first, origin.password) {
		t.Errorf("hash %q contains the password", first)
	}

	changedPassword := origin
	changedPassword.password = "hunter3"

	if hashHyperdriveConfig(&changedPassword, &noAccess, nil) == first {
		t.Error("a password change must change the fingerprint")
	}

	// Same password on another database: the salt differs, so the hashes do.
	otherDatabase := origin
	otherDatabase.database = "billing"

	if hashHyperdriveConfig(&otherDatabase, &noAccess, nil) == first {
		t.Error("two databases with one password must not share a fingerprint")
	}
}

// A rotated Access client secret must change the fingerprint plan compares,
// or plan reports a no-op for a change apply would push.
func TestComputeHyperdriveConfigHash_AccessSecretRotation(t *testing.T) {
	prov := newOfflineCFTestProvider()
	decl := hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "h", "d"), "")
	decl.AccessClientIDEnv = "ND_TEST_HD_ACCESS_ID"
	decl.AccessClientSecretEnv = "ND_TEST_HD_ACCESS_SECRET"

	t.Setenv("ND_TEST_HD_ACCESS_ID", "client-id")
	t.Setenv("ND_TEST_HD_ACCESS_SECRET", "secret-one")

	before, err := prov.computeHyperdriveConfigHash(t.Context(), nil, &decl)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}

	t.Setenv("ND_TEST_HD_ACCESS_SECRET", "secret-two")

	after, err := prov.computeHyperdriveConfigHash(t.Context(), nil, &decl)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}

	if before == after {
		t.Error("rotating the Access client secret left the config hash unchanged")
	}
}
