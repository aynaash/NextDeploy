package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
)

// Release retention decides which release directories survive a deploy.
//
// The window counts history only: releases at or older than the live one
// that were live at some point. Three kinds of release sit outside it:
//
//   - the live release and the one live just before it are never pruned. A
//     fleet rolls a server back to exactly the previous release, and tabs
//     opened a moment ago still load its chunks from shared_static.
//   - releases newer than the live one are kept. After a rollback they are
//     the releases to roll forward to; on a fleet node one may be staged and
//     waiting for its activate.
//   - releases staged but never activated (a fleet deploy that aborted, or
//     a ship whose health gate failed) are deleted once they are older than
//     the live release. No rollback ever lands on them, and counting them
//     would push real history out of the window.

// stagedMarkersDir is the directory, inside an app's directory, that holds
// one empty file per release that was staged and has not been live yet.
const stagedMarkersDir = "staged"

const (
	// stagedMarkersDirMode keeps the markers root-only, like the integrity dir.
	stagedMarkersDirMode = 0o750
	// stagedMarkerFileMode is an empty, root-only marker file.
	stagedMarkerFileMode = 0o600
)

// releaseRetention is everything pruning needs to know about one app.
type releaseRetention struct {
	keep     int
	current  string              // the live release, "" when unknown.
	previous string              // the release live before this activation, "" when none.
	staged   map[string]struct{} // releases staged and never activated.
}

// releasesToKeep returns the releases among names that survive pruning,
// sorted oldest first. It is pure so the policy can be tested without a
// filesystem.
func releasesToKeep(names []string, policy releaseRetention) []string {
	sorted := slices.Clone(names)
	slices.Sort(sorted)

	liveListed := policy.current != "" && slices.Contains(sorted, policy.current)

	var history, kept []string

	for _, name := range sorted {
		protected := name == policy.current || name == policy.previous
		if protected {
			kept = append(kept, name)
		}

		// A releaseStale one goes in neither list.
		kind := policy.classify(name, protected, liveListed)
		if kind == releaseAhead {
			kept = append(kept, name)
		}

		if kind == releaseHistory {
			history = append(history, name)
		}
	}

	keep := max(policy.keep, 1)
	if len(history) > keep {
		history = history[len(history)-keep:]
	}

	kept = append(kept, history...)
	slices.Sort(kept)

	return slices.Compact(kept)
}

// releaseKind is where one release stands relative to the live one.
type releaseKind int

const (
	// releaseHistory: at or older than live, and live at some point.
	releaseHistory releaseKind = iota
	// releaseAhead: newer than live, a roll-forward target or a waiting stage.
	releaseAhead
	// releaseStale: never live and older than the live release: nothing
	// rolls back to it.
	releaseStale
)

// classify places name; protected is the live or previous release, and
// liveListed whether the live release is among the names.
func (policy releaseRetention) classify(name string, protected, liveListed bool) releaseKind {
	switch {
	case liveListed && name > policy.current:
		return releaseAhead
	case isStaged(policy.staged, name) && !protected:
		return releaseStale
	default:
		return releaseHistory
	}
}

// isStaged reports whether name is in the staged set.
func isStaged(staged map[string]struct{}, name string) bool {
	_, ok := staged[name]

	return ok
}

// releasesToRemove returns names minus the kept set, oldest first.
func releasesToRemove(names, kept []string) []string {
	removed := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return slices.Contains(kept, name)
	})
	slices.Sort(removed)

	return removed
}

// appRetention reads the live release and the staged markers of the app in
// appDir. previous is the release that was live before this activation.
func appRetention(appDir string, keep int, previous string) releaseRetention {
	current := ""

	target, exists, err := readSymlinkTarget(filepath.Join(appDir, "current"))
	if err == nil && exists {
		current = filepath.Base(target)
	}

	return releaseRetention{
		keep:     keep,
		current:  current,
		previous: previous,
		staged:   readStagedMarkers(appDir),
	}
}

// readStagedMarkers returns the releases marked as staged in appDir. A
// missing or unreadable marker dir means none: legacy releases count as
// history, which only keeps more, never less.
func readStagedMarkers(appDir string) map[string]struct{} {
	staged := make(map[string]struct{})

	entries, err := os.ReadDir(filepath.Join(appDir, stagedMarkersDir))
	if err != nil {
		return staged
	}

	for _, entry := range entries {
		if entry.Type().IsRegular() && releaseIDPattern.MatchString(entry.Name()) {
			staged[entry.Name()] = struct{}{}
		}
	}

	return staged
}

// markReleaseStaged records that releaseID is on disk but has not been live.
// Best-effort: without the marker the release simply counts as history.
func markReleaseStaged(appDir, releaseID string) {
	dir := filepath.Join(appDir, stagedMarkersDir)

	err := os.MkdirAll(dir, stagedMarkersDirMode)
	if err != nil {
		log.Printf("[stage] Warning: could not create %s: %v", dir, err)

		return
	}

	marker := filepath.Join(dir, releaseID)

	err = os.WriteFile(marker, nil, stagedMarkerFileMode)
	if err != nil {
		log.Printf("[stage] Warning: could not mark release %s as staged: %v", releaseID, err)
	}
}

// clearStagedMarker records that releaseID has been live.
func clearStagedMarker(appDir, releaseID string) {
	err := os.Remove(filepath.Join(appDir, stagedMarkersDir, releaseID))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("[activate] Warning: could not clear staged marker of %s: %v", releaseID, err)
	}
}

// pruneReleasesAt deletes the releases of the app in appDir that retention
// does not keep, oldest first, with their staged markers.
func pruneReleasesAt(appDir string, keep int, previous string) error {
	releasesDir := filepath.Join(appDir, "releases")

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read releases dir: %w", err)
	}

	names := releaseDirNames(entries)
	policy := appRetention(appDir, keep, previous)

	for _, name := range releasesToRemove(names, releasesToKeep(names, policy)) {
		path := filepath.Join(releasesDir, name)

		if isStaged(policy.staged, name) {
			log.Printf("[prune] Removing release %s, staged but never activated", path)
		} else {
			log.Printf("[prune] Removing old release: %s", path)
		}

		removeErr := os.RemoveAll(path)
		if removeErr != nil {
			log.Printf("[prune] Warning: failed to remove %s: %v", path, removeErr)

			continue
		}

		clearStagedMarker(appDir, name)
		removeReleaseImageCache(appDir, name)
	}

	return nil
}

// removeReleaseImageCache deletes the optimized images the sidecar cached
// for a pruned release; nothing else ever removes them.
func removeReleaseImageCache(appDir, releaseID string) {
	path := filepath.Join(appDir, imageCacheSubdir, releaseID)

	err := os.RemoveAll(path)
	if err != nil {
		log.Printf("[prune] Warning: failed to remove image cache %s: %v", path, err)
	}
}
