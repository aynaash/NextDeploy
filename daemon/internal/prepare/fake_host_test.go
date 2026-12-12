package prepare

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

var (
	// errFakeNoFile / errFakeNoPath are what the fake reports for paths it
	// doesn't have.
	errFakeNoFile = errors.New("no such file")
	errFakeNoPath = errors.New("chown: no such path")
	// errInjected is a command failure a test injects through failCmd.
	errInjected = errors.New("injected failure")
)

// defaultOptions is a full run: nothing skipped.
func defaultOptions() Options {
	return Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, WebAccess: WebAccessKeep, TrustedProxies: nil}
}

// fakeHost is an in-memory Host. It exists so the whole provisioning plan can
// be exercised without a machine — which is the point of moving provisioning
// into Go: hand-written idempotency is only trustworthy if it's tested.
type fakeHost struct {
	bins   map[string]string // name -> resolved path.
	files  map[string][]byte
	dirs   map[string]bool
	groups map[string]bool
	users  map[string]bool
	owners map[string]string // path -> "user:group".
	// memberships models secondary groups (user -> groups). Caddy's access to
	// /opt/nextdeploy depends entirely on this.
	memberships map[string][]string
	ran         []string         // every command/script, in order.
	failCmd     map[string]error // substring -> error to return.
	// outputs lets a command report something back (substring -> stdout), which
	// Done predicates that interrogate the host need — `caddy list-modules` is
	// only meaningful if the fake can answer it.
	outputs map[string]string
	// onRun lets a test mutate host state as a side effect of a command,
	// modeling what a real installer would do.
	onRun func(host *fakeHost, cmd string)
	// failPath makes WriteFile, MkdirAll and Chown fail for an exact path.
	failPath map[string]error
	// releases, when set, serves FetchReleaseAsset with real signature and
	// checksum verification; nil writes a stand-in archive.
	releases *updater.Source
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		bins:        map[string]string{},
		files:       map[string][]byte{},
		dirs:        map[string]bool{},
		groups:      map[string]bool{},
		users:       map[string]bool{},
		owners:      map[string]string{},
		memberships: map[string][]string{},
		ran:         nil,
		failCmd:     map[string]error{},
		outputs:     map[string]string{},
		onRun:       nil,
		failPath:    map[string]error{},
		releases:    nil,
	}
}

// aptHost is a plausible bare Debian box: a package manager and a shell, and
// nothing NextDeploy needs.
func aptHost() *fakeHost {
	host := newFakeHost()
	host.bins["apt-get"] = "/usr/bin/apt-get"
	host.bins["sh"] = "/bin/sh"
	withSSHD(host)

	return host
}

// withSSHD models what every real VPS has: sshd on port 22, with root logging
// in by key (how `nextdeploy` connects). The SSH/firewall steps key off this.
func withSSHD(host *fakeHost) {
	host.bins["sshd"] = "/usr/sbin/sshd"
	host.outputs["sshd -T"] = "port 22\npasswordauthentication yes\n"
	host.outputs["getent passwd root"] = "root:x:0:0:root:/root:/bin/bash"
	host.files["/root/.ssh/authorized_keys"] = []byte("ssh-ed25519 AAAAC3Nza operator@laptop\n")
}

func (host *fakeHost) Run(name string, args ...string) (string, error) {
	return host.record(strings.TrimSpace(name + " " + strings.Join(args, " ")))
}

func (host *fakeHost) RunShell(script string) (string, error) {
	return host.record(script)
}

func (host *fakeHost) LookPath(name string) (string, bool) {
	p, ok := host.bins[name]

	return p, ok
}

func (host *fakeHost) Exists(path string) bool {
	if host.dirs[path] {
		return true
	}

	_, ok := host.files[path]

	return ok
}

func (host *fakeHost) ReadFile(path string) ([]byte, error) {
	d, ok := host.files[path]
	if !ok {
		return nil, fmt.Errorf("%w: %s", errFakeNoFile, path)
	}

	return d, nil
}

func (host *fakeHost) WriteFile(path string, data []byte, _ os.FileMode) error {
	err := host.failPath[path]
	if err != nil {
		return err
	}

	host.files[path] = data

	return nil
}

func (host *fakeHost) MkdirAll(path string, _ os.FileMode) error {
	err := host.failPath[path]
	if err != nil {
		return err
	}

	host.dirs[path] = true

	return nil
}

func (host *fakeHost) Chown(path, owner, group string) error {
	err := host.failPath[path]
	if err != nil {
		return err
	}

	if !host.Exists(path) {
		return fmt.Errorf("%w: %s", errFakeNoPath, path)
	}

	host.owners[path] = owner + ":" + group

	return nil
}

func (host *fakeHost) GroupExists(name string) bool { return host.groups[name] }
func (host *fakeHost) UserExists(name string) bool  { return host.users[name] }

func (host *fakeHost) UserInGroup(username, group string) bool {
	return slices.Contains(host.memberships[username], group)
}

// FetchReleaseAsset records "fetch-release <tag> <asset>" like a command, so
// failCmd and onRun see it, then downloads through releases or writes a
// stand-in archive holding a caddy binary.
func (host *fakeHost) FetchReleaseAsset(tag, asset, destPath string) error {
	_, err := host.record("fetch-release " + tag + " " + asset)
	if err != nil {
		return err
	}

	if host.releases != nil {
		err = host.releases.Download(context.Background(), tag, asset, destPath)
	} else {
		err = os.WriteFile(destPath, tarGzOf(caddyAccount, []byte("\x7fELF fake caddy")), 0o600)
	}

	if err != nil {
		return fmt.Errorf("fake fetch %s: %w", asset, err)
	}

	return nil
}

func (host *fakeHost) record(cmd string) (string, error) {
	host.ran = append(host.ran, cmd)
	for frag, err := range host.failCmd {
		if strings.Contains(cmd, frag) {
			return "", err
		}
	}

	if host.onRun != nil {
		host.onRun(host, cmd)
	}

	for frag, out := range host.outputs {
		if strings.Contains(cmd, frag) {
			return out, nil
		}
	}

	return "", nil
}

// commandsMatching returns every recorded command containing frag.
func (host *fakeHost) commandsMatching(frag string) []string {
	var out []string

	for _, c := range host.ran {
		if strings.Contains(c, frag) {
			out = append(out, c)
		}
	}

	return out
}

// tarGzOf is a release-style archive holding one file.
func tarGzOf(name string, data []byte) []byte {
	var buf bytes.Buffer

	gzWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzWriter)

	header := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}
	if tarWriter.WriteHeader(header) != nil {
		panic("tarGzOf: write header")
	}

	_, err := tarWriter.Write(data)
	if err != nil || tarWriter.Close() != nil || gzWriter.Close() != nil {
		panic("tarGzOf: write archive")
	}

	return buf.Bytes()
}
