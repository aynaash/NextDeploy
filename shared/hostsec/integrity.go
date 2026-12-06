package hostsec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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

// Manifest fingerprints every deployed file of one release.
type Manifest struct {
	App       string            `json:"app"`
	Release   string            `json:"release"`
	CreatedAt time.Time         `json:"created_at"`
	Files     map[string]string `json:"files"` // rel path -> sha256 (or "link:<target>").
}

// runtimeWritable reports files Next.js or NextDeploy legitimately write into
// a release after it's deployed, so they're excluded from tamper detection:
// ISR output, caches, and the per-release env/state.
func runtimeWritable(rel string) bool {
	rel = filepath.ToSlash(rel)
	if rel == ".env.nextdeploy" || strings.HasPrefix(rel, ".nextdeploy/") {
		return true
	}

	if strings.Contains("/"+rel, "/cache/") {
		return true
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
	m := &Manifest{App: app, Release: release, CreatedAt: time.Now().UTC(), Files: map[string]string{}}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		// Directories are always descended; only runtime-writable files skip.
		if d.IsDir() || runtimeWritable(rel) {
			return nil
		}

		h, err := fingerprintFile(path, d)
		if err != nil {
			return err
		}

		m.Files[filepath.ToSlash(rel)] = h

		return nil
	})

	return m, err
}

func fingerprintFile(path string, d fs.DirEntry) (string, error) {
	if d.Type()&fs.ModeSymlink != 0 {
		t, err := os.Readlink(path)

		return "link:" + t, err
	}

	if !d.Type().IsRegular() {
		return "special", nil
	}

	f, err := os.Open(path) // #nosec G304 — walking our own release dir
	if err != nil {
		return "", err
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// ManifestPath is where a release's manifest lives.
func ManifestPath(dir, app, release string) string {
	return filepath.Join(dir, app, release+".json")
}

// WriteReleaseManifest fingerprints a freshly extracted release (before it
// runs) and prunes manifests of releases that no longer exist.
func WriteReleaseManifest(integrityDir, appsDir, app, release, releaseDir string) error {
	m, err := BuildManifest(app, release, releaseDir)
	if err != nil {
		return err
	}

	path := ManifestPath(integrityDir, app, release)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	data, err := json.Marshal(m)
	if err != nil {
		return err
	}

	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}

	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}

	old, _ := filepath.Glob(filepath.Join(integrityDir, app, "*.json"))
	for _, p := range old {
		rel := strings.TrimSuffix(filepath.Base(p), ".json")
		if _, err := os.Stat(filepath.Join(appsDir, app, "releases", rel)); os.IsNotExist(err) {
			_ = os.Remove(p)
		}
	}

	return nil
}

// Drift is how a release differs from its manifest.
type Drift struct {
	Modified, Added, Removed []string
}

// VerifyRelease compares a release directory against its manifest.
func VerifyRelease(m *Manifest, dir string) (Drift, error) {
	cur, err := BuildManifest(m.App, m.Release, dir)
	if err != nil {
		return Drift{}, err
	}

	var d Drift

	for p, h := range cur.Files {
		old, ok := m.Files[p]
		switch {
		case !ok:
			d.Added = append(d.Added, p)
		case old != h:
			d.Modified = append(d.Modified, p)
		}
	}

	for p := range m.Files {
		if _, ok := cur.Files[p]; !ok {
			d.Removed = append(d.Removed, p)
		}
	}

	sort.Strings(d.Modified)
	sort.Strings(d.Added)
	sort.Strings(d.Removed)

	return d, nil
}

// appIntegrity is the outcome of verifying one app's running release.
type appIntegrity struct {
	findings    []Finding
	clean       string // set when the release matches its manifest.
	unprotected string // set when the release has no manifest.
}

func checkAppIntegrity(s System, integrityDir, cur string) (res appIntegrity, ok bool) {
	app := filepath.Base(filepath.Dir(cur))

	target, err := filepath.EvalSymlinks(s.path(cur))
	if err != nil {
		return res, false
	}

	release := filepath.Base(target)

	data, err := os.ReadFile(s.path(ManifestPath(integrityDir, app, release))) // #nosec G304
	if err != nil {
		res.unprotected = fmt.Sprintf("%s (release %s)", app, release)

		return res, true
	}

	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		res.findings = append(res.findings, Finding{Severity: High, Check: "integrity", Title: app + ": release fingerprint is unreadable (tampered?)"})

		return res, true
	}

	d, err := VerifyRelease(&m, target)
	if err != nil {
		res.findings = append(res.findings, Finding{Severity: Info, Check: "integrity", Title: app + ": couldn't verify release files: " + err.Error()})

		return res, true
	}

	if len(d.Modified)+len(d.Added) > 0 {
		detail := make([]string, 0, len(d.Modified)+len(d.Added))
		for _, p := range d.Modified {
			detail = append(detail, "modified: "+p)
		}

		for _, p := range d.Added {
			detail = append(detail, "added:    "+p)
		}

		res.findings = append(res.findings, Finding{
			Severity: Critical, Check: "integrity",
			Title:  fmt.Sprintf("%s: deployed app files changed after deploy (%d modified, %d added)", app, len(d.Modified), len(d.Added)),
			Detail: detail,
			Fix:    "nothing should edit a release in place: inspect the files, then redeploy a clean build (`nextdeploy ship`) and rotate the app's secrets",
		})
	}

	if len(d.Removed) > 0 {
		res.findings = append(res.findings, Finding{Severity: Medium, Check: "integrity", Title: fmt.Sprintf("%s: %d deployed file(s) missing", app, len(d.Removed)), Detail: d.Removed})
	}

	if len(d.Modified)+len(d.Added)+len(d.Removed) == 0 {
		res.clean = fmt.Sprintf("%s (%d files)", app, len(m.Files))
	}

	return res, true
}

func checkIntegrity(s System, opts *Options) []Finding {
	apps := s.glob(filepath.Join(opts.AppsDir, "*", "current"))
	if len(apps) == 0 {
		return nil
	}

	var (
		findings           []Finding
		clean, unprotected []string
	)

	for _, cur := range apps {
		res, ok := checkAppIntegrity(s, opts.IntegrityDir, cur)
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
		findings = append(findings, Finding{Severity: Info, Check: "integrity", Title: "No file fingerprint for the running release (deployed before this check existed); the next ship records one", Detail: unprotected})
	}

	if len(clean) > 0 {
		findings = append(findings, Finding{Severity: OK, Check: "integrity", Title: "Deployed app files match what was shipped", Detail: clean})
	}

	return findings
}
