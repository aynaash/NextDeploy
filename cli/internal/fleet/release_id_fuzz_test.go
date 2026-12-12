package fleet

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Release ids carry 9 to 12 digits of unix seconds.
const (
	minReleaseUnix = 100_000_000
	maxReleaseUnix = 999_999_999_999
)

// FuzzReleaseID checks both ends of the release id contract. Every id
// NewReleaseID builds, from any commit string, passes ValidateReleaseID (the
// daemon enforces the same pattern), and every id ValidateReleaseID accepts
// is one plain directory name: the daemon makes releases/<id> from it.
func FuzzReleaseID(f *testing.F) {
	f.Add(int64(1765000000), "abc1234def5678", "1765000000-abc1234")
	f.Add(int64(1765000000), "", "1765000000-nogit")
	f.Add(int64(1765000000), "ABC1234", "../../etc/passwd")
	f.Add(int64(1765000000), "not a sha!", "1765000000-abc1234\n")
	f.Add(int64(100000000), "K", "1765000000-ABC1234")
	f.Add(int64(999999999999), "0123456789abcdef0123456789abcdef01234567", "1765000000-"+strings.Repeat("a", 41))

	f.Fuzz(func(t *testing.T, unix int64, commit, candidate string) {
		unix = minReleaseUnix + (unix%(maxReleaseUnix-minReleaseUnix)+(maxReleaseUnix-minReleaseUnix))%
			(maxReleaseUnix-minReleaseUnix)

		id := NewReleaseID(time.Unix(unix, 0), commit)

		err := ValidateReleaseID(id)
		if err != nil {
			t.Fatalf("NewReleaseID(%d, %q) = %q, which ValidateReleaseID rejects: %v", unix, commit, id, err)
		}

		err = ValidateReleaseID(candidate)
		if err != nil {
			if !errors.Is(err, ErrInvalidReleaseID) {
				t.Fatalf("ValidateReleaseID(%q) error %v is not ErrInvalidReleaseID", candidate, err)
			}

			return
		}

		if !filepath.IsLocal(candidate) || filepath.Base(candidate) != candidate || strings.ContainsAny(candidate, "/\\.\n") {
			t.Fatalf("ValidateReleaseID accepted %q, which is not one plain directory name", candidate)
		}
	})
}
