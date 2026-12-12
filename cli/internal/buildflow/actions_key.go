package buildflow

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared"
)

// Why a build records its Server Actions key:
//
// `next build` derives every Server Action's ID from
// NEXT_SERVER_ACTIONS_ENCRYPTION_KEY. Reusing a .next built under another
// key (or under none, when Next makes a random one) ships action IDs the
// pinned key would never produce, so open tabs get "action not found" while
// ship says the key is pinned. Neither the commit nor the config shows a
// key change, so the build stamps the key it used next to its output and
// every reuse checks the stamp.
//
// The stamp lives in the distDir (.next by default), not in .nextdeploy/build.lock: metadata
// generation rewrites the lock before ensureNextBuild decides whether to
// build, so a hash there would describe the next build, not the one on
// disk. `next build` empties the distDir when it starts, so a build made outside
// nextdeploy leaves no stale stamp behind. The stamp is a hash: the key
// itself never touches the disk.

const (
	// actionsKeyStampFile, inside the distDir, holds the stamp of the key the
	// build there used.
	actionsKeyStampFile = "nextdeploy-actions-key"
	// noActionsKeyStamp is the stamp of a build made without a pinned key.
	noActionsKeyStamp = "none"
	// actionsKeyStampDomain separates this hash from any other use of the key.
	actionsKeyStampDomain = "nextdeploy server actions key\x00"
	actionsKeyStampPerm   = 0o600
)

// actionsKeyStampPath is the stamp file in distDir ("" means .next).
func actionsKeyStampPath(distDir string) string {
	return filepath.Join(distDirOrDefault(distDir), actionsKeyStampFile)
}

// actionsKeyStamp names a Server Actions key without holding it.
func actionsKeyStamp(value string) string {
	if value == "" {
		return noActionsKeyStamp
	}

	sum := sha256.Sum256([]byte(actionsKeyStampDomain + value))

	return "sha256:" + hex.EncodeToString(sum[:])
}

// currentActionsKeyStamp is the stamp of the key a build would use now.
func currentActionsKeyStamp() string {
	return actionsKeyStamp(os.Getenv(fleet.ActionsKeyEnv))
}

// builtActionsKeyStamp is the stamp the build on disk left. A build without
// one (made by `next build` directly, or by an older nextdeploy) counts as
// unpinned: a pinned key then forces a rebuild, which is always safe.
func builtActionsKeyStamp(distDir string) string {
	data, err := os.ReadFile(actionsKeyStampPath(distDir))
	if err != nil {
		return noActionsKeyStamp
	}

	stamp := strings.TrimSpace(string(data))
	if stamp == "" {
		return noActionsKeyStamp
	}

	return stamp
}

// builtWithCurrentKey reports whether the build on disk used the key a build
// would use now.
func builtWithCurrentKey(distDir string) bool {
	return builtActionsKeyStamp(distDir) == currentActionsKeyStamp()
}

// builtWithPinnedKey reports whether the build on disk used a pinned key,
// and that key is the one set now: the only case ship may call pinned.
func builtWithPinnedKey(distDir string) bool {
	current := currentActionsKeyStamp()

	return current != noActionsKeyStamp && builtActionsKeyStamp(distDir) == current
}

// clearActionsKeyStamp removes the stamp before a build, so a build that
// fails halfway never looks like one made with the old key.
func clearActionsKeyStamp(distDir string) error {
	path := actionsKeyStampPath(distDir)

	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

// stampActionsKey records the key the finished build used. A stamp that
// cannot be written only costs a rebuild next time, so it is a warning.
func stampActionsKey(distDir string, log *shared.Logger) {
	err := os.WriteFile(actionsKeyStampPath(distDir), []byte(currentActionsKeyStamp()+"\n"), actionsKeyStampPerm)
	if err != nil {
		log.Warn("Could not record the build's Server Actions key (%v); the next build will not be reused.", err)
	}
}

// logActionsKeyRebuild says why a build that exists is not reused.
func logActionsKeyRebuild(log *shared.Logger) {
	log.Info("The existing build was made with a different Server Actions key — rebuilding, " +
		"so Server Action IDs come from the key this deploy uses.")
}
