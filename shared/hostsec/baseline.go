package hostsec

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"
)

// errNoRunner is returned when a System has no command runner.
var errNoRunner = errors.New("no runner")

const (
	// stateDirPerm and stateFilePerm keep baselines and manifests root-only.
	stateDirPerm  = 0o700
	stateFilePerm = 0o600

	rootUser = "root"

	// passwdFields is the number of colon-separated fields in /etc/passwd.
	passwdFields = 7
)

// System is the machine being checked. Root prefixes every file path (tests
// point it at a temp dir); Run executes a command.
type System struct {
	Root string
	Run  func(name string, args ...string) (string, error)
	// Country maps an IP to a country code for login reports ("" = unknown).
	Country func(ip string) string
	Now     func() time.Time
}

// LocalSystem is the real host.
func LocalSystem() System {
	return System{
		Root:    "",
		Run:     runLocal,
		Country: nil,
		Now:     time.Now,
	}
}

// runLocal runs a command on this host and returns its combined output.
func runLocal(name string, args ...string) (string, error) {
	out, err := exec.CommandContext(context.Background(), name, args...).CombinedOutput() // #nosec G204 — fixed commands
	if err != nil {
		return string(out), fmt.Errorf("run %s: %w", name, err)
	}

	return string(out), nil
}

func (s System) path(p string) string {
	if s.Root == "" {
		return p
	}

	return filepath.Join(s.Root, p)
}

func (s System) read(p string) ([]byte, error) {
	data, err := os.ReadFile(s.path(p)) // #nosec G304
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}

	return data, nil
}

func (s System) glob(pattern string) []string {
	matches, err := filepath.Glob(s.path(pattern))
	if err != nil {
		return []string{} // only a malformed pattern fails; ours are constant.
	}

	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if s.Root != "" {
			match = strings.TrimPrefix(match, s.Root)
		}

		out = append(out, match)
	}

	slices.Sort(out)

	return out
}

func (s System) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}

	return time.Now()
}

func (s System) run(name string, args ...string) (string, error) {
	if s.Run == nil {
		return "", errNoRunner
	}

	return s.Run(name, args...)
}

// DefaultBaselinePath is root-only state written by prepare / --accept.
const DefaultBaselinePath = "/var/lib/nextdeploy/security/baseline.json"

// Baseline is the expected state of the things intruders change.
type Baseline struct {
	CreatedAt time.Time           `json:"created_at"`
	Users     []string            `json:"users"`     // name:uid:shell for login-capable accounts
	SSHKeys   map[string][]string `json:"ssh_keys"`  // user -> "SHA256:… comment".
	Files     map[string]string   `json:"files"`     // sudoers + cron path -> sha256.
	Services  []string            `json:"services"`  // enabled systemd services/timers.
	Listeners []string            `json:"listeners"` // "proc/proto" listening on a public address.
}

// CollectBaseline snapshots the current state.
func CollectBaseline(sys System) Baseline {
	base := Baseline{
		CreatedAt: sys.now().UTC(),
		Users:     nil,
		SSHKeys:   map[string][]string{},
		Files:     hashFiles(sys, watchedFiles(sys)),
		Services:  enabledServices(sys, DefaultAppsDir),
		Listeners: nil,
	}

	for _, u := range loginUsers(sys) {
		base.Users = append(base.Users, u.key())
		if keys := authorizedKeys(sys, u.home); len(keys) > 0 {
			base.SSHKeys[u.name] = keys
		}
	}

	found := listeners(sys)
	for i := range found {
		if key := found[i].baselineKey(); found[i].public && !slices.Contains(base.Listeners, key) {
			base.Listeners = append(base.Listeners, key)
		}
	}

	slices.Sort(base.Listeners)

	return base
}

// LoadBaseline reads a baseline; ok=false when none exists yet.
func LoadBaseline(path string) (Baseline, bool, error) {
	var base Baseline

	data, err := os.ReadFile(path) // #nosec G304
	if errors.Is(err, fs.ErrNotExist) {
		return base, false, nil
	}

	if err != nil {
		return Baseline{}, false, fmt.Errorf("read baseline %s: %w", path, err)
	}

	err = json.Unmarshal(data, &base)
	if err != nil {
		return Baseline{}, false, fmt.Errorf("corrupt baseline %s: %w", path, err)
	}

	return base, true, nil
}

// SaveBaseline writes it root-only and atomically.
func SaveBaseline(path string, base *Baseline) error {
	data, err := json.MarshalIndent(base, "", "  ")
	if err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}

	return writeFileAtomic(path, data)
}

// writeFileAtomic writes data root-only to path via a temp file and rename,
// creating the parent directory (root-only) if needed.
func writeFileAtomic(path string, data []byte) error {
	err := os.MkdirAll(filepath.Dir(path), stateDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	// A fresh temp name (never a fixed path.tmp another user could plant a
	// link at), synced before the rename and the directory synced after, so a
	// crash never leaves a truncated baseline.
	err = sharedfs.WriteFileAtomic(path, data, stateFilePerm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

type user struct {
	name, uid, home, shell string
}

func (u user) key() string { return u.name + ":" + u.uid + ":" + u.shell }

// isNoLoginShell reports shells that can't give an interactive login.
func isNoLoginShell(shell string) bool {
	switch shell {
	case "/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false",
		"/bin/sync", "/sbin/shutdown", "/sbin/halt", "":
		return true
	default:
		return false
	}
}

// loginUsers returns accounts that can log in (a real shell), plus root.
func loginUsers(sys System) []user {
	data, err := sys.read("/etc/passwd")
	if err != nil {
		return nil
	}

	var out []user

	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) < passwdFields {
			continue
		}

		acct := user{name: fields[0], uid: fields[2], home: fields[5], shell: fields[6]}
		if acct.name == rootUser || !isNoLoginShell(acct.shell) {
			out = append(out, acct)
		}
	}

	return out
}

// authorizedKeys returns "SHA256:<fp> <comment>" per key — the same
// fingerprint `ssh-keygen -lf` prints, so the operator can match it.
func authorizedKeys(sys System, home string) []string {
	if home == "" {
		return nil
	}

	var out []string

	for _, name := range []string{"authorized_keys", "authorized_keys2"} {
		data, err := sys.read(filepath.Join(home, ".ssh", name))
		if err != nil {
			continue
		}

		for line := range strings.SplitSeq(string(data), "\n") {
			if fp := keyFingerprint(line); fp != "" && !slices.Contains(out, fp) {
				out = append(out, fp)
			}
		}
	}

	slices.Sort(out)

	return out
}

// isKeyType reports a token that names an SSH public-key algorithm.
func isKeyType(token string) bool {
	return strings.HasPrefix(token, "ssh-") || strings.HasPrefix(token, "ecdsa-") || strings.HasPrefix(token, "sk-")
}

func keyFingerprint(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}

	if fp, ok := fingerprintFields(strings.Fields(line)); ok {
		return fp
	}

	return "unparsed:" + shortHash([]byte(line))
}

// fingerprintFields finds the "<type> <base64 blob> [comment…]" part of an
// authorized_keys line (after any options) and fingerprints the blob.
func fingerprintFields(fields []string) (string, bool) {
	for idx := 0; idx+1 < len(fields); idx++ {
		if !isKeyType(fields[idx]) {
			continue
		}

		blob, err := base64.StdEncoding.DecodeString(fields[idx+1])
		if err != nil {
			continue
		}

		sum := sha256.Sum256(blob)

		fp := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
		if comment := strings.Join(fields[idx+2:], " "); comment != "" {
			fp += " " + comment
		}

		return fp, true
	}

	return "", false
}

// watchedFiles: sudo rules and every cron location.
func watchedFiles(sys System) []string {
	var out []string

	for _, pat := range []string{
		"/etc/sudoers", "/etc/sudoers.d/*",
		"/etc/crontab", "/etc/cron.d/*", "/etc/cron.hourly/*", "/etc/cron.daily/*",
		"/etc/cron.weekly/*", "/etc/cron.monthly/*", "/var/spool/cron/*", "/var/spool/cron/crontabs/*",
	} {
		for _, p := range sys.glob(pat) {
			info, err := os.Stat(sys.path(p))
			if err == nil && info.Mode().IsRegular() {
				out = append(out, p)
			}
		}
	}

	return out
}

func hashFiles(sys System, paths []string) map[string]string {
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		data, err := sys.read(p)
		if err == nil {
			out[p] = shortHash(data)
		}
	}

	return out
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

// daemonUnit is the NextDeploy daemon's own systemd unit.
const daemonUnit = "nextdeployd.service"

// nextDeployUnits returns the exact unit names NextDeploy itself enables:
// the daemon, and for each app under appsDir its legacy single unit plus
// one unit per release directory on disk. The daemon removes a release's
// unit before it prunes the release, so a live unit always has its dir.
// Anything else named nextdeploy-* is not ours and is reported like any
// other new service.
func nextDeployUnits(sys System, appsDir string) map[string]bool {
	units := map[string]bool{daemonUnit: true}

	for _, appDir := range sys.glob(filepath.Join(appsDir, "*")) {
		app := filepath.Base(appDir)
		units["nextdeploy-"+app+".service"] = true

		for _, releaseDir := range sys.glob(filepath.Join(appDir, "releases", "*")) {
			units["nextdeploy-"+app+"-"+filepath.Base(releaseDir)+".service"] = true
		}
	}

	return units
}

// enabledServices lists the units enabled at boot, minus NextDeploy's own
// (which come and go with every deploy).
func enabledServices(sys System, appsDir string) []string {
	out, err := sys.run("systemctl", "list-unit-files",
		"--state=enabled", "--type=service,timer", "--no-legend", "--no-pager")
	if err != nil {
		return nil
	}

	ours := nextDeployUnits(sys, appsDir)

	var units []string

	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && !ours[f[0]] {
			units = append(units, f[0])
		}
	}

	slices.Sort(units)

	return units
}
