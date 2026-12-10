package fleet

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// shortSHALen is how much of the commit a release id carries.
const shortSHALen = 7

// releaseIDPattern matches the daemon's release ids: unix seconds, a dash and
// a short commit. It is the same pattern the daemon enforces on
// stage/activate/rollback --toRelease, so a bad id fails here, before any
// server is touched.
var releaseIDPattern = regexp.MustCompile(`^\d{9,12}-[a-z0-9]{1,40}$`)

// shaPattern is a usable commit (lowercased).
var shaPattern = regexp.MustCompile(`^[a-z0-9]+$`)

// ErrInvalidReleaseID is returned for an id that is not {unix}-{sha}.
var ErrInvalidReleaseID = errors.New("invalid release id")

// NewReleaseID is the one release id every server in a fleet deploy uses:
// {unix seconds}-{first 7 of the commit}, or {unix}-nogit outside a git
// checkout. Sorting ids sorts them by time, which is how the daemon finds
// "the previous release".
func NewReleaseID(now time.Time, commit string) string {
	sha := strings.ToLower(strings.TrimSpace(commit))
	if !shaPattern.MatchString(sha) {
		sha = "nogit"
	}

	if len(sha) > shortSHALen {
		sha = sha[:shortSHALen]
	}

	return fmt.Sprintf("%d-%s", now.Unix(), sha)
}

// ValidateReleaseID checks id has the daemon's release id shape.
func ValidateReleaseID(id string) error {
	if !releaseIDPattern.MatchString(id) {
		return fmt.Errorf("%w %q: want <unix seconds>-<commit>, e.g. 1765000000-abc1234 "+
			"(see `nextdeploy status --all`)", ErrInvalidReleaseID, id)
	}

	return nil
}
