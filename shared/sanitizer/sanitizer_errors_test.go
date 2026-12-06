package sanitizer

import (
	"path/filepath"
	"strings"
	"testing"
)

// filepath.Rel cannot relate a relative base to an absolute target; within
// must treat that as "not inside", never as inside.
func TestWithin_RelativeBaseIsNotInside(t *testing.T) {
	if within("relative", string(filepath.Separator)+"etc") {
		t.Error("within(relative, /etc) = true, want false")
	}
}

func TestCommandArgument_TruncatesLongArguments(t *testing.T) {
	got := CommandArgument(strings.Repeat("a", maxArgumentLen+10))
	if len(got) != maxArgumentLen {
		t.Errorf("len(CommandArgument(long)) = %d, want %d", len(got), maxArgumentLen)
	}
}
