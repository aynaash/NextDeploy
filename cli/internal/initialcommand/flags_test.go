package initialcommand

import (
	"errors"
	"testing"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/scaffold"
)

func TestParseInitFlags(t *testing.T) {
	tests := []struct {
		name     string
		target   string
		platform string
		mode     string
		db       string
		want     initFlags
		wantErr  error
		wantText string
	}{
		{
			name: "empty", target: "", platform: "", mode: "", db: "",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: nil, wantText: "",
		},
		{
			name: "platform alias fills target", target: "", platform: "aws", mode: "", db: "",
			want: initFlags{target: "aws", mode: "", db: ""}, wantErr: nil, wantText: "",
		},
		{
			name: "target wins over platform", target: "vps", platform: "aws", mode: "", db: "",
			want: initFlags{target: "vps", mode: "", db: ""}, wantErr: nil, wantText: "",
		},
		{
			name: "cloudflare mode and db", target: "Cloudflare", platform: "", mode: " Existing ", db: "BYO",
			want: initFlags{target: "Cloudflare", mode: " Existing ", db: "BYO"}, wantErr: nil, wantText: "",
		},
		{
			name: "mode needs target", target: "", platform: "", mode: "scaffold", db: "",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: errModeDBNeedTarget, wantText: "--mode and --db require --target=cloudflare",
		},
		{
			name: "db needs cloudflare", target: "vps", platform: "", mode: "", db: "d1",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: errModeDBOnlyCloudflare, wantText: "--mode and --db are only valid with --target=cloudflare",
		},
		{
			name: "invalid mode", target: "cloudflare", platform: "", mode: "bogus", db: "",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: errInvalidMode, wantText: `--mode must be one of: scaffold, sniff (got "bogus")`,
		},
		{
			name: "whitespace mode is invalid", target: "cloudflare", platform: "", mode: "  ", db: "",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: errInvalidMode, wantText: `--mode must be one of: scaffold, sniff (got "  ")`,
		},
		{
			name: "invalid db", target: "cloudflare", platform: "", mode: "", db: "mongo",
			want: initFlags{target: "", mode: "", db: ""}, wantErr: errInvalidDB, wantText: `--db must be one of: d1, byo, none (got "mongo")`,
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			got, err := parseInitFlags(newInitCmd(tcase.target, tcase.platform, tcase.mode, tcase.db))
			if tcase.wantErr != nil {
				if !errors.Is(err, tcase.wantErr) {
					t.Fatalf("got error %v, want %v", err, tcase.wantErr)
				}

				if err.Error() != tcase.wantText {
					t.Errorf("error text = %q, want %q", err, tcase.wantText)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != tcase.want {
				t.Errorf("got %+v, want %+v", got, tcase.want)
			}
		})
	}
}

func TestReadInitFlagsMissingFlags(t *testing.T) {
	tests := []struct {
		name  string
		flags []string
	}{
		{name: "no target", flags: []string{"mode", "db"}},
		{name: "no mode", flags: []string{"target", "db"}},
		{name: "no db", flags: []string{"target", "mode"}},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			for _, name := range tcase.flags {
				cmd.Flags().String(name, "", "")
			}

			_, err := readInitFlags(cmd)
			if err == nil {
				t.Fatal("expected an error for a missing flag")
			}
		})
	}
}

func TestPlatformFlag(t *testing.T) {
	if got := platformFlag(&cobra.Command{}); got != "" {
		t.Errorf("command without --platform: got %q, want empty", got)
	}

	if got := platformFlag(newInitCmd("", "vps", "", "")); got != "vps" {
		t.Errorf("got %q, want vps", got)
	}
}

func TestValidateInitFlags(t *testing.T) {
	err := validateInitFlags(initFlags{target: "cloudflare", mode: "sniff", db: "none"})
	if err != nil {
		t.Fatalf("valid flags rejected: %v", err)
	}
}

func TestNormalizeFlag(t *testing.T) {
	if got := normalizeFlag("  SnIfF \t"); got != "sniff" {
		t.Errorf("normalizeFlag = %q, want sniff", got)
	}
}

func TestCloudflareModeFromFlag(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr error
	}{
		{input: "scaffold", want: modeScaffold, wantErr: nil},
		{input: " SCAFFOLD", want: modeScaffold, wantErr: nil},
		{input: "sniff", want: modeSniff, wantErr: nil},
		{input: "existing", want: modeSniff, wantErr: nil},
		{input: "other", want: "", wantErr: errInvalidMode},
	}

	for _, tcase := range tests {
		t.Run(tcase.input, func(t *testing.T) {
			got, err := cloudflareModeFromFlag(tcase.input)
			if !errors.Is(err, tcase.wantErr) {
				t.Fatalf("error = %v, want %v", err, tcase.wantErr)
			}

			if got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

func TestDBVariantFromFlag(t *testing.T) {
	tests := []struct {
		input   string
		want    scaffold.DBVariant
		wantErr error
	}{
		{input: "d1", want: scaffold.DBD1, wantErr: nil},
		{input: " BYO ", want: scaffold.DBBYO, wantErr: nil},
		{input: "none", want: scaffold.DBNone, wantErr: nil},
		{input: "sqlite", want: "", wantErr: errInvalidDB},
	}

	for _, tcase := range tests {
		t.Run(tcase.input, func(t *testing.T) {
			got, err := dbVariantFromFlag(tcase.input)
			if !errors.Is(err, tcase.wantErr) {
				t.Fatalf("error = %v, want %v", err, tcase.wantErr)
			}

			if got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

func TestDBVariantFromChoice(t *testing.T) {
	tests := []struct {
		choice string
		want   scaffold.DBVariant
	}{
		{choice: labelDBNone, want: scaffold.DBNone},
		{choice: labelDBD1, want: scaffold.DBD1},
		{choice: labelDBBYO, want: scaffold.DBBYO},
		{choice: "", want: scaffold.DBD1},
	}

	for _, tcase := range tests {
		t.Run(tcase.choice, func(t *testing.T) {
			if got := dbVariantFromChoice(tcase.choice); got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}
