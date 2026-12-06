package hostsec

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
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
		Run: func(name string, args ...string) (string, error) {
			out, err := exec.CommandContext(context.Background(), name, args...).CombinedOutput() // #nosec G204 — fixed commands

			return string(out), err
		},
		Now: time.Now,
	}
}

func (s System) path(p string) string {
	if s.Root == "" {
		return p
	}

	return filepath.Join(s.Root, p)
}

func (s System) read(p string) ([]byte, error) { return os.ReadFile(s.path(p)) } // #nosec G304

func (s System) glob(pattern string) []string {
	matches, _ := filepath.Glob(s.path(pattern))

	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if s.Root != "" {
			m = strings.TrimPrefix(m, s.Root)
		}

		out = append(out, m)
	}

	sort.Strings(out)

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
		return "", errors.New("no runner")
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
func CollectBaseline(s System) Baseline {
	b := Baseline{CreatedAt: s.now().UTC(), SSHKeys: map[string][]string{}, Files: map[string]string{}}
	for _, u := range loginUsers(s) {
		b.Users = append(b.Users, u.key())
		if keys := authorizedKeys(s, u.home); len(keys) > 0 {
			b.SSHKeys[u.name] = keys
		}
	}

	b.Files = hashFiles(s, watchedFiles(s))

	b.Services = enabledServices(s)
	for _, l := range listeners(s) {
		if l.public && !slices.Contains(b.Listeners, l.baselineKey()) {
			b.Listeners = append(b.Listeners, l.baselineKey())
		}
	}

	sort.Strings(b.Listeners)

	return b
}

// LoadBaseline reads a baseline; ok=false when none exists yet.
func LoadBaseline(path string) (Baseline, bool, error) {
	data, err := os.ReadFile(path) // #nosec G304
	if os.IsNotExist(err) {
		return Baseline{}, false, nil
	}

	if err != nil {
		return Baseline{}, false, err
	}

	var b Baseline
	if err := json.Unmarshal(data, &b); err != nil {
		return Baseline{}, false, fmt.Errorf("corrupt baseline %s: %w", path, err)
	}

	return b, true, nil
}

// SaveBaseline writes it root-only and atomically.
func SaveBaseline(path string, b *Baseline) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}

	return os.Rename(tmp, path)
}

type user struct {
	name, uid, home, shell string
}

func (u user) key() string { return u.name + ":" + u.uid + ":" + u.shell }

var noLoginShells = []string{"/usr/sbin/nologin", "/sbin/nologin", "/bin/false", "/usr/bin/false", "/bin/sync", "/sbin/shutdown", "/sbin/halt", ""}

// loginUsers returns accounts that can log in (a real shell), plus root.
func loginUsers(s System) []user {
	data, err := s.read("/etc/passwd")
	if err != nil {
		return nil
	}

	var out []user

	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}

		u := user{name: f[0], uid: f[2], home: f[5], shell: f[6]}
		if u.name == "root" || !slices.Contains(noLoginShells, u.shell) {
			out = append(out, u)
		}
	}

	return out
}

// authorizedKeys returns "SHA256:<fp> <comment>" per key — the same
// fingerprint `ssh-keygen -lf` prints, so the operator can match it.
func authorizedKeys(s System, home string) []string {
	if home == "" {
		return nil
	}

	var out []string

	for _, name := range []string{"authorized_keys", "authorized_keys2"} {
		data, err := s.read(filepath.Join(home, ".ssh", name))
		if err != nil {
			continue
		}

		for line := range strings.SplitSeq(string(data), "\n") {
			if fp := keyFingerprint(line); fp != "" && !slices.Contains(out, fp) {
				out = append(out, fp)
			}
		}
	}

	sort.Strings(out)

	return out
}

func keyFingerprint(line string) string {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return ""
	}

	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		t := fields[i]
		if strings.HasPrefix(t, "ssh-") || strings.HasPrefix(t, "ecdsa-") || strings.HasPrefix(t, "sk-") {
			blob, err := base64.StdEncoding.DecodeString(fields[i+1])
			if err != nil {
				continue
			}

			sum := sha256.Sum256(blob)

			fp := "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
			if comment := strings.Join(fields[i+2:], " "); comment != "" {
				fp += " " + comment
			}

			return fp
		}
	}

	return "unparsed:" + shortHash([]byte(line))
}

// watchedFiles: sudo rules and every cron location.
func watchedFiles(s System) []string {
	var out []string

	for _, pat := range []string{
		"/etc/sudoers", "/etc/sudoers.d/*",
		"/etc/crontab", "/etc/cron.d/*", "/etc/cron.hourly/*", "/etc/cron.daily/*",
		"/etc/cron.weekly/*", "/etc/cron.monthly/*", "/var/spool/cron/*", "/var/spool/cron/crontabs/*",
	} {
		for _, p := range s.glob(pat) {
			if info, err := os.Stat(s.path(p)); err == nil && info.Mode().IsRegular() {
				out = append(out, p)
			}
		}
	}

	return out
}

func hashFiles(s System, paths []string) map[string]string {
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		if data, err := s.read(p); err == nil {
			out[p] = shortHash(data)
		}
	}

	return out
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

func enabledServices(s System) []string {
	out, err := s.run("systemctl", "list-unit-files", "--state=enabled", "--type=service,timer", "--no-legend", "--no-pager")
	if err != nil {
		return nil
	}

	var units []string

	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "nextdeploy") {
			units = append(units, f[0])
		}
	}

	sort.Strings(units)

	return units
}
