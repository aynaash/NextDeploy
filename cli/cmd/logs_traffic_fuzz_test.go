package cmd

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// FuzzParseSince checks --since against an independent reading of its
// contract: "<digits>d" is that many days, anything else is a positive Go
// duration, and every accepted value is positive. Regressions it found:
// "3xd" parsed as 3 days (Sscanf %d stops at the x; the fuzzer found "1Ad",
// kept in testdata/fuzz), and a huge day count overflowed time.Duration.
func FuzzParseSince(f *testing.F) {
	for _, seed := range []string{
		"", "7d", "1d", "30d", "90m", "24h", "1h30m", "0d", "xd", "-1h", "soon",
		"3xd", "+3d", "-3d", " 3d", "3 d", "1e3d", "99999999999d", "106751d", "106752d",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, value string) {
		got, err := parseSince(value)
		if err != nil {
			if !errors.Is(err, errLogsInvalidSince) {
				t.Fatalf("parseSince(%q) error %v is not errLogsInvalidSince", value, err)
			}

			if want, ok := referenceSince(value); ok {
				t.Fatalf("parseSince(%q) failed (%v), want %v", value, err, want)
			}

			return
		}

		if got <= 0 {
			t.Fatalf("parseSince(%q) = %v, want a positive duration", value, got)
		}

		want, ok := referenceSince(value)
		if !ok || got != want {
			t.Fatalf("parseSince(%q) = %v, want %v (valid: %v)", value, got, want, ok)
		}
	})
}

// referenceSince is the --since contract written out longhand.
func referenceSince(value string) (time.Duration, bool) {
	if value == "" {
		return logsDay, true
	}

	if days, ok := strings.CutSuffix(value, "d"); ok {
		if days == "" || strings.Trim(days, "0123456789") != "" {
			return 0, false
		}

		var count int64

		for _, digit := range days {
			count = count*10 + int64(digit-'0')
			if count > math.MaxInt64/int64(logsDay) {
				return 0, false
			}
		}

		return time.Duration(count) * logsDay, count > 0
	}

	dur, err := time.ParseDuration(value)

	return dur, err == nil && dur > 0
}
