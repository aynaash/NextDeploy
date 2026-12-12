package hostsec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultIntegrityDir is root-only: the app runs as `nextdeploy` and can
	// write its own release dir (ISR), so the fingerprints must live where
	// the app can't rewrite them to cover its tracks.
	DefaultIntegrityDir = "/var/lib/nextdeploy/integrity"
	// DefaultAppsDir is where NextDeploy keeps each app's releases.
	DefaultAppsDir = "/opt/nextdeploy/apps"
)

const chkIntegrity = "integrity"

const (
	// buildIDFile is what `next build` writes at the root of its dist dir
	// (.next or a custom distDir, nested in a monorepo standalone build):
	// the marker that tells the build cache <distDir>/cache/ apart from any
	// other directory named cache.
	buildIDFile = "BUILD_ID"
	// manifestVersion 1 exempts only <distDir>/cache/. Version 0 manifests
	// (no "version" key) were built exempting every path with a /cache/
	// segment, so those files are absent from them.
	manifestVersion = 1
)

// Manifest fingerprints every deployed file of one release.
type Manifest struct {
	App       string            `json:"app"`
	Release   string            `json:"release"`
	CreatedAt time.Time         `json:"created_at"`
	Version   int               `json:"version,omitempty"`
	Files     map[string]string `json:"files"` // rel path -> sha256 (or "link:<target>").
}

// distDirsOf returns the Next.js dist dirs among a release's files: every
// directory holding a BUILD_ID, outside node_modules. A package can't make
// its own cache/ directory exempt by shipping a BUILD_ID.
func distDirsOf(files []string) []string {
	var dirs []string

	for _, rel := range files {
		rel = filepath.ToSlash(rel)
		if filepath.Base(rel) != buildIDFile || slices.Contains(strings.Split(rel, "/"), "node_modules") {
			continue
		}

		dirs = append(dirs, filepath.ToSlash(filepath.Dir(rel)))
	}

	slices.Sort(dirs)

	return dirs
}

// findDistDirs walks a release for BUILD_ID files without hashing anything.
func findDistDirs(dir string) ([]string, error) {
	var files []string

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() && entry.Name() == "node_modules" {
			return filepath.SkipDir
		}

		if entry.Name() == buildIDFile && entry.Type().IsRegular() {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return fmt.Errorf("relative path of %s: %w", path, err)
			}

			files = append(files, rel)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("find Next.js dist dirs in %s: %w", dir, err)
	}

	return distDirsOf(files), nil
}

// runtimeWritable reports files Next.js or NextDeploy legitimately write into
// a release after it's deployed, so they're excluded from tamper detection:
// ISR output, the Next.js build cache (<distDir>/cache/ of each dist dir in
// distDirs, never any other directory named cache), and the per-release
// env/state.
func runtimeWritable(rel string, distDirs []string) bool {
	rel = filepath.ToSlash(rel)
	if rel == ".env.nextdeploy" || strings.HasPrefix(rel, ".nextdeploy/") {
		return true
	}

	for _, dist := range distDirs {
		if strings.HasPrefix(rel, filepath.ToSlash(filepath.Join(dist, "cache"))+"/") {
			return true
		}
	}

	if strings.Contains(rel, "/server/app/") || strings.Contains(rel, "/server/pages/") {
		for _, ext := range []string{".html", ".rsc", ".meta", ".body", ".json"} {
			if strings.HasSuffix(rel, ext) {
				return true
			}
		}

		if strings.Contains(rel, ".segments/") {
			return true
		}
	}

	return false
}

// BuildManifest hashes a release directory.
func BuildManifest(app, release, dir string) (*Manifest, error) {
	distDirs, err := findDistDirs(dir)
	if err != nil {
		return nil, fmt.Errorf("fingerprint release %s: %w", dir, err)
	}

	return hashRelease(app, release, dir, distDirs)
}

// hashRelease hashes a release directory, exempting the build cache of
// the given dist dirs.
func hashRelease(app, release, dir string, distDirs []string) (*Manifest, error) {
	manifest := &Manifest{
		App: app, Release: release, CreatedAt: time.Now().UTC(),
		Version: manifestVersion, Files: map[string]string{},
	}

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", path, err)
		}
		// Directories are always descended; only runtime-writable files skip.
		if rel == "." || entry.IsDir() || runtimeWritable(rel, distDirs) {
			return nil
		}

		sum, err := fingerprintFile(path, entry)
		if err != nil {
			return err
		}

		manifest.Files[filepath.ToSlash(rel)] = sum

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fingerprint release %s: %w", dir, err)
	}

	return manifest, nil
}

func fingerprintFile(path string, entry fs.DirEntry) (sum string, err error) {
	if entry.Type()&fs.ModeSymlink != 0 {
		target, linkErr := os.Readlink(path)
		if linkErr != nil {
			return "", fmt.Errorf("read link %s: %w", path, linkErr)
		}

		return "link:" + target, nil
	}

	if !entry.Type().IsRegular() {
		return "special", nil
	}

	file, err := os.Open(path) // #nosec G304 — walking our own release dir
	if err != nil {
		return "", fmt.Errorf("open %s: %w", path, err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", path, closeErr)
		}
	}()

	hash := sha256.New()

	_, err = io.Copy(hash, file)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// ManifestPath is where a release's manifest lives.
func ManifestPath(dir, app, release string) string {
	return filepath.Join(dir, app, release+".json")
}

// WriteReleaseManifest fingerprints a freshly extracted release (before it
// runs) and prunes manifests of releases that no longer exist.
func WriteReleaseManifest(integrityDir, appsDir, app, release, releaseDir string) error {
	manifest, err := BuildManifest(app, release, releaseDir)
	if err != nil {
		return err
	}

	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}

	err = writeFileAtomic(ManifestPath(integrityDir, app, release), data)
	if err != nil {
		return err
	}

	return pruneManifests(integrityDir, appsDir, app)
}

// pruneManifests removes manifests whose release directory is gone. The new
// manifest is already written when this runs, so a failure here only leaves
// a stale file behind; it is reported so the caller can log it.
func pruneManifests(integrityDir, appsDir, app string) error {
	old, err := filepath.Glob(filepath.Join(integrityDir, app, "*.json"))
	if err != nil {
		return fmt.Errorf("list manifests: %w", err)
	}

	var errs []error

	for _, path := range old {
		rel := strings.TrimSuffix(filepath.Base(path), ".json")

		_, statErr := os.Stat(filepath.Join(appsDir, app, "releases", rel))
		if !errors.Is(statErr, fs.ErrNotExist) {
			continue
		}

		rmErr := os.Remove(path)
		if rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("prune stale manifest: %w", rmErr))
		}
	}

	return errors.Join(errs...)
}

// Drift is how a release differs from its manifest.
type Drift struct {
	Modified, Added, Removed []string
}

// VerifyRelease compares a release directory against its manifest.
func VerifyRelease(manifest *Manifest, dir string) (Drift, error) {
	var drift Drift

	// The dist dirs come from the trusted manifest, not from the disk: a
	// BUILD_ID planted after deploy shows up as an added file instead of
	// exempting a new cache/ directory.
	cur, err := hashRelease(manifest.App, manifest.Release, dir, distDirsOf(slices.Collect(maps.Keys(manifest.Files))))
	if err != nil {
		return drift, err
	}

	if manifest.Version < manifestVersion {
		dropLegacyCacheFiles(cur.Files)
	}

	for path, sum := range cur.Files {
		old, ok := manifest.Files[path]
		if !ok {
			drift.Added = append(drift.Added, path)
		} else if old != sum {
			drift.Modified = append(drift.Modified, path)
		}
	}

	for path := range manifest.Files {
		if _, ok := cur.Files[path]; !ok {
			drift.Removed = append(drift.Removed, path)
		}
	}

	slices.Sort(drift.Modified)
	slices.Sort(drift.Added)
	slices.Sort(drift.Removed)

	return drift, nil
}

// dropLegacyCacheFiles removes what a version 0 manifest never recorded:
// any path with a /cache/ segment. Without it every such file would read
// as added until the next ship writes a version 1 manifest.
func dropLegacyCacheFiles(files map[string]string) {
	for rel := range files {
		if strings.Contains("/"+rel, "/cache/") {
			delete(files, rel)
		}
	}
}

// appIntegrity is the outcome of verifying one app's running release.
type appIntegrity struct {
	findings    []Finding
	clean       string // set when the release matches its manifest.
	unprotected string // set when the release has no manifest.
}

// driftFindings turns one app's drift into findings (none when clean).
func driftFindings(app string, drift *Drift) []Finding {
	var out []Finding

	if len(drift.Modified)+len(drift.Added) > 0 {
		detail := make([]string, 0, len(drift.Modified)+len(drift.Added))
		for _, p := range drift.Modified {
			detail = append(detail, "modified: "+p)
		}

		for _, p := range drift.Added {
			detail = append(detail, "added:    "+p)
		}

		out = append(out, Finding{
			Severity: Critical, Check: chkIntegrity,
			Title: fmt.Sprintf("%s: deployed app files changed after deploy (%d modified, %d added)",
				app, len(drift.Modified), len(drift.Added)),
			Detail: detail,
			Fix: "nothing should edit a release in place: inspect the files, " +
				"then redeploy a clean build (`nextdeploy ship`) and rotate the app's secrets",
		})
	}

	if len(drift.Removed) > 0 {
		out = append(out, Finding{
			Severity: Medium, Check: chkIntegrity,
			Title:  fmt.Sprintf("%s: %d deployed file(s) missing", app, len(drift.Removed)),
			Detail: drift.Removed, Fix: "",
		})
	}

	return out
}

func checkAppIntegrity(sys System, integrityDir, cur string) (appIntegrity, bool) {
	res := appIntegrity{findings: nil, clean: "", unprotected: ""}
	app := filepath.Base(filepath.Dir(cur))

	target, err := filepath.EvalSymlinks(sys.path(cur))
	if err != nil {
		return res, false
	}

	release := filepath.Base(target)

	data, err := os.ReadFile(sys.path(ManifestPath(integrityDir, app, release))) // #nosec G304
	if err != nil {
		res.unprotected = fmt.Sprintf("%s (release %s)", app, release)

		return res, true
	}

	var manifest Manifest

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		res.findings = append(res.findings, Finding{
			Severity: High, Check: chkIntegrity,
			Title:  app + ": release fingerprint is unreadable (tampered?)",
			Detail: nil, Fix: "",
		})

		return res, true
	}

	drift, err := VerifyRelease(&manifest, target)
	if err != nil {
		res.findings = append(res.findings, Finding{
			Severity: Info, Check: chkIntegrity,
			Title:  app + ": couldn't verify release files: " + err.Error(),
			Detail: nil, Fix: "",
		})

		return res, true
	}

	res.findings = driftFindings(app, &drift)
	if len(res.findings) == 0 {
		res.clean = fmt.Sprintf("%s (%d files)", app, len(manifest.Files))
	}

	return res, true
}

func checkIntegrity(sys System, opts *Options) []Finding {
	apps := sys.glob(filepath.Join(opts.AppsDir, "*", "current"))
	if len(apps) == 0 {
		return nil
	}

	var (
		findings           []Finding
		clean, unprotected []string
	)

	for _, cur := range apps {
		res, ok := checkAppIntegrity(sys, opts.IntegrityDir, cur)
		if !ok {
			continue
		}

		findings = append(findings, res.findings...)
		if res.clean != "" {
			clean = append(clean, res.clean)
		}

		if res.unprotected != "" {
			unprotected = append(unprotected, res.unprotected)
		}
	}

	if len(unprotected) > 0 {
		findings = append(findings, Finding{
			Severity: Info, Check: chkIntegrity,
			Title: "No file fingerprint for the running release (deployed before this check existed); " +
				"the next ship records one",
			Detail: unprotected, Fix: "",
		})
	}

	if len(clean) > 0 {
		findings = append(findings, Finding{
			Severity: OK, Check: chkIntegrity,
			Title:  "Deployed app files match what was shipped",
			Detail: clean, Fix: "",
		})
	}

	return findings
}
