package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testPersonalToken = "dp.pt.SecretPersonalValue" //nolint:gosec // G101: test fixture, not a credential.
	testCLIToken      = "dp.ct.SecretCLIValue"      //nolint:gosec // G101: test fixture, not a credential.
)

func TestValidateDopplerServiceToken(t *testing.T) {
	t.Parallel()

	err := ValidateDopplerServiceToken("dp.st.prd.abcdef")
	if err != nil {
		t.Fatalf("service token refused: %v", err)
	}

	tests := []struct {
		token string
		want  string
	}{
		{token: testPersonalToken, want: "is a dp.pt. token (personal, CLI or service account)"},
		{token: testCLIToken, want: "is a dp.ct. token"},
		{token: "dp.pt", want: "is a dp.? token"},
		{token: "not-a-token", want: "is not a Doppler token"},
	}

	for _, tcase := range tests {
		refusal := ValidateDopplerServiceToken(tcase.token)
		if !errors.Is(refusal, ErrInvalidSecrets) || !strings.Contains(refusal.Error(), tcase.want) ||
			!strings.Contains(refusal.Error(), "every project your Doppler account can see") {
			t.Errorf("%q: err = %v, want %q", tcase.token, refusal, tcase.want)
		}

		if len(tcase.token) > len("dp.xx.") && strings.Contains(refusal.Error(), tcase.token) {
			t.Errorf("%q: the error repeats the token: %v", tcase.token, refusal)
		}
	}
}

func TestValidateSecrets(t *testing.T) {
	t.Parallel()

	runtimeCfg := func(target, token string) *NextDeployConfig {
		cfg := new(NextDeployConfig)
		cfg.TargetType = target
		cfg.Secrets.Doppler = new(DopplerConfig)
		cfg.Secrets.Doppler.Runtime = true
		cfg.Secrets.Doppler.Token = token

		return cfg
	}

	for _, cfg := range []*NextDeployConfig{
		new(NextDeployConfig),
		runtimeCfg(TargetVPS, ""),
		runtimeCfg(TargetVPS, "dp.st.ok"),
	} {
		err := ValidateSecrets(cfg)
		if err != nil {
			t.Errorf("valid config refused: %v", err)
		}
	}

	err := ValidateSecrets(runtimeCfg(TargetServerless, ""))
	if !errors.Is(err, ErrInvalidSecrets) || !strings.Contains(err.Error(), "is for VPS targets") {
		t.Errorf("serverless runtime: err = %v", err)
	}

	err = ValidateSecrets(runtimeCfg(TargetVPS, "dp.pt.x"))
	if !errors.Is(err, ErrInvalidSecrets) {
		t.Errorf("personal token in nextdeploy.yml: err = %v", err)
	}
}

func TestLoadRefusesRuntimeOnServerless(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, `version: "1"
target_type: serverless
app:
  name: shop
serverless:
  provider: aws
secrets:
  doppler:
    runtime: true
`)

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if !errors.Is(err, ErrInvalidSecrets) {
		t.Fatalf("err = %v, want ErrInvalidSecrets", err)
	}
}
