// Package palette is the single source of truth for NextDeploy's terminal
// colors. The values mirror the website palette in frontend/app/brand.css:
// warm graphite with an amber "phosphor terminal" accent and sage for success.
// Keep the two in sync when either changes.
//
// Codes are computed at call time from the environment:
//   - NO_COLOR (any non-empty value) disables every code, Bold and Reset included.
//   - FORCE_COLOR (non-empty, not "0") enables codes even when stderr isn't a terminal.
//   - Otherwise codes are only emitted when stderr is a terminal, so logs piped
//     to a file, CI, or an AI agent stay plain text.
//   - COLORTERM=truecolor|24bit selects 24-bit escapes (\033[38;2;R;G;Bm);
//     otherwise the 256-color fallback (\033[38;5;Nm) is used.
package palette

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/fatih/color"
	"golang.org/x/term"
)

// Color is a palette entry with a truecolor value and a 256-color fallback.
type Color struct {
	R, G, B uint8
	Index   uint8 // xterm 256-color fallback.
}

// SGR parameters for extended colors: 38/48 select foreground/background,
// followed by 2 (truecolor R;G;B) or 5 (256-color index).
const (
	sgrForeground = 38
	sgrBackground = 48
	sgrTruecolor  = 2
	sgr256Color   = 5
)

// truecolorAttrCount is how many attributes a truecolor foreground takes.
const truecolorAttrCount = 5

// The palette entries are package-level values so callers can write
// palette.Amber.FG(); a struct cannot be a constant.
//
//nolint:gochecknoglobals // read-only palette entries, the package's public API; never reassigned.
var (
	// Amber is the primary accent: titles, commands, highlights, [APP].
	Amber = Color{255, 182, 39, 214}
	// Sage is success, "ok", hints and fixes.
	Sage = Color{139, 175, 108, 107}
	// Warn is for warnings.
	Warn = Color{232, 131, 58, 208}
	// Error is for errors and failures.
	Error = Color{229, 83, 75, 167}
	// Muted is for timestamps, dim labels and separators.
	Muted = Color{154, 147, 132, 246}
	// Sand is secondary info, e.g. [PLATFORM] and the info log level.
	Sand = Color{217, 212, 199, 188}
	// Dim is a darker muted tone used for trace-level output.
	Dim = Color{88, 88, 88, 240}
)

// Enabled reports whether color output is allowed: NO_COLOR is unset, and
// either FORCE_COLOR is set or stderr is a terminal.
func Enabled() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}

	if v := os.Getenv("FORCE_COLOR"); v != "" && v != "0" {
		return true
	}

	return stderrIsTerminal()
}

// stderrIsTerminal reports whether stderr is a terminal. It is checked once
// per process: stderr does not change, and this runs for every color code.
//
//nolint:gochecknoglobals // process-wide memo of an immutable fact; a sync.OnceValue must be package-level.
var stderrIsTerminal = sync.OnceValue(func() bool {
	return term.IsTerminal(int(os.Stderr.Fd()))
})

// Truecolor reports whether the terminal advertises 24-bit color support.
func Truecolor() bool {
	switch strings.ToLower(os.Getenv("COLORTERM")) {
	case "truecolor", "24bit":
		return true
	}

	return false
}

// FG returns the foreground escape sequence for c, or "" when NO_COLOR is set.
func (c Color) FG() string { return c.seq(sgrForeground) }

// BG returns the background escape sequence for c, or "" when NO_COLOR is set.
func (c Color) BG() string { return c.seq(sgrBackground) }

// BoldFG returns Bold followed by the foreground sequence for c.
func (c Color) BoldFG() string { return Bold() + c.FG() }

// Wrap returns s colored with c and terminated by Reset.
func (c Color) Wrap(s string) string { return c.FG() + s + Reset() }

// Attrs returns fatih/color attributes for c's foreground, followed by extra.
// fatih joins attributes with ';', so the result renders as 38;5;N or
// 38;2;R;G;B. fatih itself handles NO_COLOR and non-TTY output, so these
// attributes are returned regardless of NO_COLOR.
func (c Color) Attrs(extra ...color.Attribute) []color.Attribute {
	attrs := make([]color.Attribute, 0, truecolorAttrCount+len(extra))
	if Truecolor() {
		attrs = append(attrs, sgrForeground, sgrTruecolor,
			color.Attribute(c.R), color.Attribute(c.G), color.Attribute(c.B))
	} else {
		attrs = append(attrs, sgrForeground, sgr256Color, color.Attribute(c.Index))
	}

	return append(attrs, extra...)
}

// New returns a *color.Color using c's foreground plus any extra attributes.
func (c Color) New(extra ...color.Attribute) *color.Color {
	return color.New(c.Attrs(extra...)...)
}

// seq returns the SGR escape selecting c for base (sgrForeground or
// sgrBackground), or "" when color is disabled.
func (c Color) seq(base int) string {
	if !Enabled() {
		return ""
	}

	if Truecolor() {
		return fmt.Sprintf("\033[%d;%d;%d;%d;%dm", base, sgrTruecolor, c.R, c.G, c.B)
	}

	return fmt.Sprintf("\033[%d;%d;%dm", base, sgr256Color, c.Index)
}

func code(s string) string {
	if !Enabled() {
		return ""
	}

	return s
}

// Bold returns the bold escape, or "" when NO_COLOR is set.
func Bold() string { return code("\033[1m") }

// Underline returns the underline escape, or "" when NO_COLOR is set.
func Underline() string { return code("\033[4m") }

// Reset returns the reset escape, or "" when NO_COLOR is set.
func Reset() string { return code("\033[0m") }
