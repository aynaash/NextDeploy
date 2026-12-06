package palette

import (
	"testing"

	"github.com/fatih/color"
)

func TestCodes256(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")
	t.Setenv("COLORTERM", "")

	if got, want := Amber.FG(), "\033[38;5;214m"; got != want {
		t.Errorf("Amber.FG() = %q, want %q", got, want)
	}

	if got, want := Error.BG(), "\033[48;5;167m"; got != want {
		t.Errorf("Error.BG() = %q, want %q", got, want)
	}

	if got, want := Sage.Wrap("ok"), "\033[38;5;107mok\033[0m"; got != want {
		t.Errorf("Sage.Wrap() = %q, want %q", got, want)
	}
}

func TestCodesTruecolor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "1")

	for _, v := range []string{"truecolor", "24bit"} {
		t.Setenv("COLORTERM", v)

		if got, want := Amber.FG(), "\033[38;2;255;182;39m"; got != want {
			t.Errorf("COLORTERM=%s Amber.FG() = %q, want %q", v, got, want)
		}
	}
}

func TestNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("COLORTERM", "truecolor")

	for _, s := range []string{Amber.FG(), Error.BG(), Amber.BoldFG(), Bold(), Underline(), Reset(), Muted.Wrap("")} {
		if s != "" {
			t.Errorf("expected empty code with NO_COLOR, got %q", s)
		}
	}
}

func TestAttrs(t *testing.T) {
	t.Setenv("COLORTERM", "")

	got := Warn.Attrs(color.Bold)

	want := []color.Attribute{38, 5, 208, color.Bold}
	if len(got) != len(want) {
		t.Fatalf("Attrs() = %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Attrs() = %v, want %v", got, want)
		}
	}

	t.Setenv("COLORTERM", "24bit")

	if trueAttrs := Warn.Attrs(); len(trueAttrs) != 5 || trueAttrs[1] != 2 || trueAttrs[2] != 232 {
		t.Errorf("truecolor Attrs() = %v", trueAttrs)
	}
}

func TestNoColorWhenNotATerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("FORCE_COLOR", "")
	// go test's stderr is not a terminal.
	if stderrIsTerminal() {
		t.Skip("stderr is a terminal")
	}

	if got := Amber.FG(); got != "" {
		t.Errorf("expected no color off a terminal, got %q", got)
	}

	t.Setenv("FORCE_COLOR", "0")

	if Enabled() {
		t.Error("FORCE_COLOR=0 must not force color")
	}
}
