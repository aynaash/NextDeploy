package secrets

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretManager_SetGetRoundTrip(t *testing.T) {
	mgr := newTestManager(t, "testapp")

	const (
		dbKey   = "DATABASE_URL"
		dbValue = "postgres://localhost:5432/testdb?sslmode=disable"
	)

	// 1. Set secret with encryption.
	err := mgr.SetEncryptedSecret(dbKey, dbValue)
	if err != nil {
		t.Fatalf("SetSecret failed: %v", err)
	}

	// 2. Get secret back.
	val, err := mgr.GetSecret(dbKey)
	if err != nil {
		t.Fatalf("GetSecret failed: %v", err)
	}

	if val != dbValue {
		t.Fatalf("GetSecret returned %q, want %q", val, dbValue)
	}

	// 3. Flatten secrets.
	flat := mgr.FlattenSecrets()
	if flat[dbKey] != dbValue {
		t.Fatalf("FlattenSecrets returned %q for %s, want %q", flat[dbKey], dbKey, dbValue)
	}

	// 4. Rotate secrets.
	err = mgr.RotateSecrets()
	if err != nil {
		t.Fatalf("RotateSecrets failed: %v", err)
	}

	valAfterRotate, err := mgr.GetSecret(dbKey)
	if err != nil {
		t.Fatalf("GetSecret after rotate failed: %v", err)
	}

	if valAfterRotate != dbValue {
		t.Fatalf("GetSecret after rotate returned %q, want %q", valAfterRotate, dbValue)
	}
}

func TestSecretManager_GetKeyNilConfigSafety(t *testing.T) {
	mgr := newTestManager(t, "nilcfg")
	mgr.cfg = nil // nil config must not panic.

	key := mgr.GetKey()
	if key != noKeyPath {
		t.Fatalf("GetKey with nil cfg: got %q, want %q", key, noKeyPath)
	}
}

func TestSecretManager_KeyFilePermissions(t *testing.T) {
	mgr := newTestManager(t, "permtest")

	err := mgr.SetEncryptedSecret("API_KEY", "super-secret-key-1234")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	appDir, err := mgr.appKeyDir()
	if err != nil {
		t.Fatalf("appKeyDir: %v", err)
	}

	info, err := os.Stat(filepath.Join(appDir, masterKeyFile))
	if err != nil {
		t.Fatalf("Stat master key: %v", err)
	}

	perm := info.Mode().Perm()
	if perm != keyFileMode {
		t.Fatalf("master.key has permissions %o, want %o", perm, keyFileMode)
	}
}

func TestValidateSecretName(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr error
	}{
		{name: "valid uppercase", key: "DATABASE_URL", wantErr: nil},
		{name: "valid api key", key: "API_KEY", wantErr: nil},
		{name: "valid underscore prefix", key: "_CUSTOM_1", wantErr: nil},
		{name: "valid max length", key: strings.Repeat("A", maxSecretNameLen), wantErr: nil},
		{name: "empty", key: "", wantErr: ErrInvalidSecretName},
		{name: "too long", key: strings.Repeat("A", 257), wantErr: ErrInvalidSecretName},
		{name: "starts with digit", key: "123ABC", wantErr: ErrInvalidSecretName},
		{name: "contains hyphen", key: "BAD-KEY", wantErr: ErrInvalidSecretName},
		{name: "contains dot", key: "BAD.KEY", wantErr: ErrInvalidSecretName},
		{name: "contains equals", key: "KEY=VAL", wantErr: ErrInvalidSecretName},
		{name: "contains space", key: "A B", wantErr: ErrInvalidSecretName},
		{name: "reserved PATH", key: "PATH", wantErr: ErrReservedSecretName},
		{name: "reserved HOME lowercase", key: "home", wantErr: ErrReservedSecretName},
		{name: "reserved LD_PRELOAD", key: "LD_PRELOAD", wantErr: ErrReservedSecretName},
		{name: "reserved DYLD_INSERT_LIBRARIES", key: "DYLD_INSERT_LIBRARIES", wantErr: ErrReservedSecretName},
		{name: "reserved PORT", key: "PORT", wantErr: ErrReservedSecretName},
		{name: "reserved NODE_OPTIONS", key: "NODE_OPTIONS", wantErr: ErrReservedSecretName},
		{name: "reserved ND_ prefix", key: "ND_SECRET_NAME", wantErr: ErrReservedSecretName},
		{name: "reserved NEXTDEPLOY_ prefix", key: "NEXTDEPLOY_ENV", wantErr: ErrReservedSecretName},
		{name: "reserved DOPPLER_ prefix", key: "DOPPLER_TOKEN", wantErr: ErrReservedSecretName},
		{name: "reserved prefix lowercase", key: "doppler_token", wantErr: ErrReservedSecretName},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := ValidateSecretName(testCase.key)
			if testCase.wantErr == nil {
				if err != nil {
					t.Fatalf("ValidateSecretName(%q): unexpected error: %v", testCase.key, err)
				}

				return
			}

			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("ValidateSecretName(%q): got %v, want %v", testCase.key, err, testCase.wantErr)
			}
		})
	}

	t.Run("SetSecret rejects invalid and reserved keys", func(t *testing.T) {
		mgr := newTestManager(t, "nametest")

		err := mgr.SetSecret("BAD-KEY", "val")
		if !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("SetSecret(BAD-KEY): got %v, want ErrInvalidSecretName", err)
		}

		err = mgr.SetSecret("PATH", "val")
		if !errors.Is(err, ErrReservedSecretName) {
			t.Fatalf("SetSecret(PATH): got %v, want ErrReservedSecretName", err)
		}
	})
}

func TestIsReservedSecretName(t *testing.T) {
	reserved := []string{
		"PATH", "HOME", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "TERM",
		"HOSTNAME", "HOST", "PORT", "IFS", "LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT",
		"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "DYLD_FRAMEWORK_PATH", "NODE_OPTIONS",
	}
	for _, name := range reserved {
		if !isReservedSecretName(name) {
			t.Errorf("isReservedSecretName(%q) = false, want true", name)
		}
	}

	for _, name := range []string{"DATABASE_URL", "path", "PATHS", ""} {
		if isReservedSecretName(name) {
			t.Errorf("isReservedSecretName(%q) = true, want false", name)
		}
	}
}

func TestHasReservedSecretPrefix(t *testing.T) {
	tests := map[string]bool{
		"ND_X":         true,
		"NEXTDEPLOY_X": true,
		"DOPPLER_X":    true,
		"ND":           false,
		"NDX":          false,
		"API_KEY":      false,
		"nd_x":         false, // callers upper-case first.
	}
	for name, want := range tests {
		if got := hasReservedSecretPrefix(name); got != want {
			t.Errorf("hasReservedSecretPrefix(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestIdentChars(t *testing.T) {
	tests := []struct {
		char      byte
		wantStart bool
		wantChar  bool
	}{
		{'A', true, true},
		{'z', true, true},
		{'_', true, true},
		{'0', false, true},
		{'9', false, true},
		{'-', false, false},
		{' ', false, false},
		{'@', false, false},
		{'[', false, false},
	}
	for _, testCase := range tests {
		if got := isIdentStart(testCase.char); got != testCase.wantStart {
			t.Errorf("isIdentStart(%q) = %v, want %v", testCase.char, got, testCase.wantStart)
		}

		if got := isIdentChar(testCase.char); got != testCase.wantChar {
			t.Errorf("isIdentChar(%q) = %v, want %v", testCase.char, got, testCase.wantChar)
		}
	}
}

func TestIsValidSecretIdentifier(t *testing.T) {
	tests := map[string]bool{
		"A":       true,
		"_":       true,
		"A1_b":    true,
		"1A":      false,
		"A-B":     false,
		"":        true, // length is checked separately by ValidateSecretName.
		"ÄBC":     false,
		"ABC\x00": false,
	}
	for name, want := range tests {
		if got := isValidSecretIdentifier(name); got != want {
			t.Errorf("isValidSecretIdentifier(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestSecretManager_ValidateSecret(t *testing.T) {
	mgr := newTestManager(t, "validate")

	tests := []struct {
		name    string
		key     string
		value   string
		wantErr error
	}{
		{"ok", "API_KEY", "123456789012", nil},
		{"too short", "API_KEY", "12345678901", errSecretTooShort},
		{"bad name", "BAD-KEY", "123456789012", ErrInvalidSecretName},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := mgr.ValidateSecret(testCase.key, testCase.value)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("ValidateSecret(%q, %q) = %v, want %v", testCase.key, testCase.value, err, testCase.wantErr)
			}
		})
	}
}

func TestSecretManager_SecureCompare(t *testing.T) {
	mgr := newTestManager(t, "compare")

	if !mgr.SecureCompare("same", "same") {
		t.Fatal("SecureCompare(equal) = false")
	}

	if mgr.SecureCompare("same", "diff") || mgr.SecureCompare("same", "same!") {
		t.Fatal("SecureCompare(different) = true")
	}
}

func TestSecretManager_SetSecretDuplicateAndPlain(t *testing.T) {
	mgr := newTestManager(t, "dup")

	err := mgr.SetSecret("PLAIN_KEY", "plain-value")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	stored := mgr.secrets["PLAIN_KEY"]
	if stored.IsEncrypted || stored.Value != "plain-value" || stored.Version != 1 || stored.Alg != "" {
		t.Fatalf("plain secret stored unexpectedly: %+v", stored)
	}

	err = mgr.SetSecret("PLAIN_KEY", "other")
	if !errors.Is(err, ErrSecretAlreadyExists) {
		t.Fatalf("duplicate SetSecret = %v, want ErrSecretAlreadyExists", err)
	}

	got, err := mgr.GetSecret("PLAIN_KEY")
	if err != nil || got != "plain-value" {
		t.Fatalf("GetSecret(plain) = %q, %v", got, err)
	}
}

func TestSecretManager_SetEncryptedSecret(t *testing.T) {
	mgr := newTestManager(t, "enc")

	err := mgr.SetEncryptedSecret("bad-name", "value-123456")
	if !errors.Is(err, ErrInvalidSecretName) {
		t.Fatalf("SetEncryptedSecret(bad-name) = %v, want ErrInvalidSecretName", err)
	}

	err = mgr.SetEncryptedSecret("ENC_KEY", "value-123456")
	if err != nil {
		t.Fatalf("SetEncryptedSecret: %v", err)
	}

	stored := mgr.secrets["ENC_KEY"]
	if !stored.IsEncrypted || stored.Value == "value-123456" || stored.Alg == "" || stored.Version != 1 {
		t.Fatalf("encrypted secret stored unexpectedly: %+v", stored)
	}

	err = mgr.SetEncryptedSecret("ENC_KEY", "other-123456") // gitleaks:allow (dummy test value)
	if !errors.Is(err, ErrSecretAlreadyExists) {
		t.Fatalf("duplicate SetEncryptedSecret = %v, want ErrSecretAlreadyExists", err)
	}

	err = mgr.SetSecret("ENC_KEY", "plain")
	if !errors.Is(err, ErrSecretAlreadyExists) {
		t.Fatalf("SetSecret over an encrypted secret = %v, want ErrSecretAlreadyExists", err)
	}

	got, err := mgr.GetSecret("ENC_KEY")
	if err != nil || got != "value-123456" {
		t.Fatalf("GetSecret(encrypted) = %q, %v", got, err)
	}
}

func TestSecretManager_GetSecretProviderFallback(t *testing.T) {
	provider := newFakeProvider(map[string]string{"REMOTE_KEY": "remote-value"})
	mgr := newTestManager(t, "fallback", WithProvider("fake", provider))

	got, err := mgr.GetSecret("REMOTE_KEY")
	if err != nil || got != "remote-value" {
		t.Fatalf("GetSecret(provider) = %q, %v", got, err)
	}

	_, err = mgr.GetSecret("MISSING_KEY")
	if !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("GetSecret(missing) = %v, want ErrSecretNotFound", err)
	}
}

func TestSecretManager_LookupProviders(t *testing.T) {
	mgr := newTestManager(t, "lookup")

	_, found := mgr.lookupProviders("ANY")
	if found {
		t.Fatal("lookupProviders without providers reported found")
	}

	mgr.ensureProviderManager()
	mgr.manager.providers["fake"] = newFakeProvider(map[string]string{"ANY": "v"})

	value, found := mgr.lookupProviders("ANY")
	if !found || value != "v" {
		t.Fatalf("lookupProviders = %q, %v", value, found)
	}
}

func TestSecretManager_PrepareSecretsContext(t *testing.T) {
	t.Run("nil config", func(t *testing.T) {
		mgr := newTestManager(t, "prep")
		mgr.cfg = nil

		err := mgr.PrepareSecretsContext()
		if !errors.Is(err, errConfigNotSet) {
			t.Fatalf("PrepareSecretsContext = %v, want errConfigNotSet", err)
		}
	})

	t.Run("no providers", func(t *testing.T) {
		mgr := newTestManager(t, "prep")

		err := mgr.PrepareSecretsContext()
		if err != nil {
			t.Fatalf("PrepareSecretsContext = %v", err)
		}

		if mgr.manager == nil {
			t.Fatal("PrepareSecretsContext did not create the provider manager")
		}
	})

	t.Run("provider rejects format", func(t *testing.T) {
		provider := newFakeProvider(nil)
		provider.validateErr = errFakeProvider
		mgr := newTestManager(t, "prep", WithProvider("fake", provider))

		err := mgr.PrepareSecretsContext()
		if !errors.Is(err, errFakeProvider) {
			t.Fatalf("PrepareSecretsContext = %v, want errFakeProvider", err)
		}
	})
}

func TestSecretManager_RotateSecretSkipsUndecryptable(t *testing.T) {
	mgr := newTestManager(t, "rotate-bad")

	err := mgr.SetEncryptedSecret("GOOD_KEY", "good-value-123")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	err = mgr.SetSecret("PLAIN_KEY", "plain-value-123")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	broken := newSecret("garbage", 1, true)
	broken.Alg = "unknown-alg"
	mgr.secrets["BROKEN_KEY"] = broken

	err = mgr.RotateSecrets()
	if err != nil {
		t.Fatalf("RotateSecrets: %v", err)
	}

	if broken.Version != 1 || broken.Value != "garbage" {
		t.Fatalf("undecryptable secret was modified: %+v", broken)
	}

	if mgr.secrets["GOOD_KEY"].Version != 2 {
		t.Fatalf("good secret not rotated: %+v", mgr.secrets["GOOD_KEY"])
	}

	if mgr.secrets["PLAIN_KEY"].Version != 1 {
		t.Fatalf("plain secret should not be rotated: %+v", mgr.secrets["PLAIN_KEY"])
	}

	rotateErr := mgr.rotateSecret("BROKEN_KEY", broken, "new-key")
	if !errors.Is(rotateErr, ErrDecryptFailed) {
		t.Fatalf("rotateSecret(broken) = %v, want ErrDecryptFailed", rotateErr)
	}
}

func TestSecretManager_KeyErrorsPropagate(t *testing.T) {
	// An empty app name makes master-key lookup fail, which every encrypting
	// path must surface instead of silently storing plaintext.
	mgr := newTestManager(t, "keyerr")
	mgr.secrets["ENC_KEY"] = newSecret("x", 1, true)
	mgr.cfg.App.Name = ""

	err := mgr.SetEncryptedSecret("NEW_KEY", "value-123456")
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("SetSecret = %v, want errAppNameNotSet", err)
	}

	_, err = mgr.GetSecret("ENC_KEY")
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("GetSecret = %v, want errAppNameNotSet", err)
	}

	err = mgr.RotateSecrets()
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("RotateSecrets = %v, want errAppNameNotSet", err)
	}

	if _, ok := mgr.FlattenSecrets()["ENC_KEY"]; ok {
		t.Fatal("FlattenSecrets included a secret whose key could not be derived")
	}

	_, err = mgr.getCachedKey("ENC_KEY")
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("getCachedKey = %v, want errAppNameNotSet", err)
	}
}

func TestSecretManager_FlattenSkipsUndecryptable(t *testing.T) {
	mgr := newTestManager(t, "flatten")
	broken := newSecret("garbage", 1, true)
	broken.Alg = "unknown-alg"
	mgr.secrets["BROKEN_KEY"] = broken
	mgr.secrets["PLAIN_KEY"] = newSecret("plain", 1, false)

	flat := mgr.FlattenSecrets()
	if _, ok := flat["BROKEN_KEY"]; ok {
		t.Fatal("FlattenSecrets included an undecryptable secret")
	}

	if flat["PLAIN_KEY"] != "plain" {
		t.Fatalf("FlattenSecrets[PLAIN_KEY] = %q", flat["PLAIN_KEY"])
	}

	_, err := mgr.GetSecret("BROKEN_KEY")
	if !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("GetSecret(broken) = %v, want ErrDecryptionFailed", err)
	}
}

func TestNewSecret(t *testing.T) {
	secret := newSecret("v", 42, true)

	want := Secret{
		Value: "v", Version: 1, CreatedAt: 42, ModifiedAt: 42,
		IsEncrypted: true, Alg: "", Salt: "", IV: "",
	}
	if *secret != want {
		t.Fatalf("newSecret = %+v, want %+v", *secret, want)
	}
}

func assertEncryptionMetadataFields(t *testing.T, sec *Secret) {
	t.Helper()

	if sec.Alg != CurrentEncryptionAlg {
		t.Fatalf("Alg = %q, want %q", sec.Alg, CurrentEncryptionAlg)
	}

	saltBytes, err := base64.StdEncoding.DecodeString(sec.Salt)
	if err != nil || len(saltBytes) != 16 {
		t.Fatalf("Salt invalid: len=%d err=%v", len(saltBytes), err)
	}

	ivBytes, err := base64.StdEncoding.DecodeString(sec.IV)
	if err != nil || len(ivBytes) != 12 {
		t.Fatalf("IV invalid: len=%d err=%v", len(ivBytes), err)
	}
}

func TestSecretManager_EncryptionMetadata(t *testing.T) {
	mgr := newTestManager(t, "metaapp")

	const (
		key = "JWT_SECRET"
		val = "super-secret-jwt-value"
	)

	err := mgr.SetEncryptedSecret(key, val)
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	sec := mgr.secrets[key]
	assertEncryptionMetadataFields(t, sec)

	exportPath := filepath.Join(t.TempDir(), "secrets.json")

	err = mgr.ExportSecrets(exportPath)
	if err != nil {
		t.Fatalf("ExportSecrets: %v", err)
	}

	rawJSON, err := os.ReadFile(filepath.Clean(exportPath))
	if err != nil {
		t.Fatalf("ReadFile export: %v", err)
	}

	var exported map[string]Secret

	err = json.Unmarshal(rawJSON, &exported)
	if err != nil {
		t.Fatalf("Unmarshal export: %v", err)
	}

	if exported[key].Alg != CurrentEncryptionAlg || exported[key].Salt != sec.Salt || exported[key].IV != sec.IV {
		t.Fatalf("exported metadata mismatch: %+v", exported[key])
	}

	mgr2, err := NewSecretManager(WithConfig(testConfig("metaapp")))
	if err != nil {
		t.Fatalf("NewSecretManager 2: %v", err)
	}

	err = mgr2.ImportSecrets(exportPath)
	if err != nil {
		t.Fatalf("ImportSecrets: %v", err)
	}

	got, err := mgr2.GetSecret(key)
	if err != nil || got != val {
		t.Fatalf("GetSecret after import: got=%q err=%v", got, err)
	}
}

func TestSecretManager_ImportExportErrors(t *testing.T) {
	mgr := newTestManager(t, "importerr")
	dir := t.TempDir()

	err := mgr.ImportSecrets(filepath.Join(dir, "missing.json"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ImportSecrets(missing) = %v, want ErrNotExist", err)
	}

	badPath := filepath.Join(dir, "bad.json")

	err = os.WriteFile(badPath, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	err = mgr.ImportSecrets(badPath)
	if err == nil || !strings.Contains(err.Error(), "failed to parse secrets") {
		t.Fatalf("ImportSecrets(bad json) = %v", err)
	}

	err = mgr.ExportSecrets(filepath.Join(dir, "no-such-dir", "out.json"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ExportSecrets(bad dir) = %v, want ErrNotExist", err)
	}
}

func TestSecretManager_ExportFileMode(t *testing.T) {
	mgr := newTestManager(t, "exportmode")
	path := filepath.Join(t.TempDir(), "out.json")

	err := mgr.ExportSecrets(path)
	if err != nil {
		t.Fatalf("ExportSecrets: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	if info.Mode().Perm() != secretFileMode {
		t.Fatalf("export mode = %o, want %o", info.Mode().Perm(), secretFileMode)
	}
}

func TestSecretManager_EncryptionMetadataRotateAndTamper(t *testing.T) {
	mgr := newTestManager(t, "metaapp-rotate")

	const (
		key = "JWT_SECRET"
		val = "super-secret-jwt-value"
	)

	err := mgr.SetEncryptedSecret(key, val)
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	sec := mgr.secrets[key]
	oldSalt, oldIV := sec.Salt, sec.IV

	err = mgr.RotateSecrets()
	if err != nil {
		t.Fatalf("RotateSecrets: %v", err)
	}

	if sec.Version != 2 || sec.Salt == oldSalt || sec.IV == oldIV || sec.Alg != CurrentEncryptionAlg {
		t.Fatalf("RotateSecrets did not update metadata/version: %+v", sec)
	}

	got, err := mgr.GetSecret(key)
	if err != nil || got != val {
		t.Fatalf("GetSecret after rotate: got=%q err=%v", got, err)
	}

	savedIV := sec.IV
	sec.IV = base64.StdEncoding.EncodeToString(make([]byte, 12))

	_, err = mgr.GetSecret(key)
	if !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("expected ErrDecryptionFailed for tampered IV, got %v", err)
	}

	sec.IV = savedIV
	sec.Salt = base64.StdEncoding.EncodeToString(make([]byte, 16))

	_, err = mgr.GetSecret(key)
	if !errors.Is(err, ErrDecryptionFailed) {
		t.Fatalf("expected ErrDecryptionFailed for tampered Salt, got %v", err)
	}
}

func TestNewSecretManager_LoadsEnvWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())

	envContent := "DATABASE_URL=postgres://localhost/db\nAPI_KEY=secret123456\nPATH=/usr/bin\n"

	err := os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0o600)
	if err != nil {
		t.Fatalf("WriteFile .env: %v", err)
	}

	mgr, err := NewSecretManager()
	if err != nil {
		t.Fatalf("NewSecretManager without config: %v", err)
	}

	gotDB, err := mgr.GetSecret("DATABASE_URL")
	if err != nil || gotDB != "postgres://localhost/db" {
		t.Fatalf("GetSecret(DATABASE_URL) = %q, %v", gotDB, err)
	}

	flat := mgr.FlattenSecrets()
	if flat["API_KEY"] != "secret123456" {
		t.Fatalf("FlattenSecrets[API_KEY] = %q, want secret123456", flat["API_KEY"])
	}

	if _, exists := flat["PATH"]; exists {
		t.Fatal("reserved key PATH should not be loaded from .env")
	}
}

func TestNewSecretManager_WithEnvFile(t *testing.T) {
	dir := t.TempDir()

	envPath := filepath.Join(dir, "custom.env")

	err := os.WriteFile(envPath, []byte("STRIPE_KEY=sk_test_123456\n"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile custom.env: %v", err)
	}

	cfg := testConfig("envfiletest")

	mgr, err := NewSecretManager(WithConfig(cfg), WithEnvFile(envPath))
	if err != nil {
		t.Fatalf("NewSecretManager(WithEnvFile): %v", err)
	}

	got, err := mgr.GetSecret("STRIPE_KEY")
	if err != nil || got != "sk_test_123456" {
		t.Fatalf("GetSecret(STRIPE_KEY) = %q, %v", got, err)
	}

	_, err = NewSecretManager(WithConfig(cfg), WithEnvFile(filepath.Join(dir, "missing.env")))
	if err == nil {
		t.Fatal("expected error for missing explicit env file")
	}
}

// writeImportFile writes content as a secrets import file and returns its path.
func writeImportFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "import.json")

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	return path
}

// A null entry used to be stored as a nil *Secret, and FlattenSecrets (run
// during a Cloudflare deploy) then panicked reading it.
func TestSecretManager_ImportRejectsNullEntry(t *testing.T) {
	mgr := newTestManager(t, "importnull")

	err := mgr.ImportSecrets(writeImportFile(t, `{"NULLED":null}`))
	if !errors.Is(err, errNullSecret) {
		t.Fatalf("ImportSecrets(null entry) = %v, want errNullSecret", err)
	}

	if got := mgr.FlattenSecrets(); len(got) != 0 {
		t.Fatalf("FlattenSecrets after rejected import = %v, want empty", got)
	}
}

// SetSecret refuses reserved names such as PATH and NODE_OPTIONS; an import
// must too, or a hand-edited store feeds them into the deploy's secret set.
func TestSecretManager_ImportRejectsReservedName(t *testing.T) {
	mgr := newTestManager(t, "importreserved")

	err := mgr.ImportSecrets(writeImportFile(t, `{"OK_NAME":{"name":"OK_NAME","value":"v"},"PATH":{"name":"PATH","value":"/evil"}}`))
	if !errors.Is(err, ErrReservedSecretName) {
		t.Fatalf("ImportSecrets(PATH) = %v, want ErrReservedSecretName", err)
	}

	_, err = mgr.GetSecret("PATH")
	if err == nil {
		t.Fatal("GetSecret(PATH) succeeded after a rejected import")
	}

	if _, ok := mgr.FlattenSecrets()["OK_NAME"]; ok {
		t.Fatal("a rejected import must not merge any entry")
	}
}
