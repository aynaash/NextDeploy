//go:build sim

package sim

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

const (
	// Images the harness builds. ndsim-vps-node is test/stress's node image
	// unchanged; ndsim-node extends it (test/sim/docker/Dockerfile.node).
	imageVPSNode = "ndsim-vps-node"
	imageNode    = "ndsim-node"
	imageTool    = "ndsim-tool"

	// mirrorTag is the release tag the GitHub mirror advertises, so prepare
	// installs the nextdeployd built from this tree.
	mirrorTag = "v2.99.0-sim"

	// daemonLDFlags stamps mirrorTag into nextdeployd the way the release
	// build stamps its tag (.goreleaser.yml, magefile.go ldflags). Unstamped,
	// the daemon reports "dev", sees the mirror's release as newer, and
	// reinstalls and restarts itself on every ship. The CLI stays "dev": a
	// stamped CLI would ask the real GitHub for updates on every run.
	daemonLDFlags = "-X github.com/aynaash/nextdeploy/v2/shared.Version=" + mirrorTag

	privateFilePerm = 0o600
	publicFilePerm  = 0o644
	execFilePerm    = 0o755
	dirPerm         = 0o755
	caValidity      = 24 * time.Hour
	buildTimeout    = 20 * time.Minute

	archARM64 = "arm64"
	archAMD64 = "amd64"
	pemCert   = "CERTIFICATE"

	githubHost   = "github.com"
	caSerial     = 1
	serverSerial = 2
	cmdBuild     = "build"
)

var (
	errUnknownArch = errors.New("unsupported Docker architecture")
	errNoSource    = errors.New("cannot locate the simulator source")
)

// Env is what every scenario shares: built binaries, images, the SSH key
// and the CA the GitHub mirror's certificate chains to.
type Env struct {
	Repo      string // repository root.
	Out       string // test/sim/out, where metrics JSON lands.
	Cache     string // persistent cache: app workdirs with node_modules.
	Dir       string // per-process temp dir: keys, certs, binaries.
	Arch      string // amd64 or arm64, matching the Docker host.
	CLI       string // nextdeploy built from this tree, for the host.
	Daemon    string // nextdeployd built from this tree, for the nodes.
	Simnet    string // edge + static server, for the tool image.
	KeyPath   string // private SSH key the CLI logs in with.
	PubKey    string // authorized_keys line for the nodes.
	CACert    string // PEM path the nodes trust.
	MirrorDir string // tree the GitHub mirror serves.
	CertDir   string // the mirror's server certificate and key.
}

// newEnv builds everything once per test process.
func newEnv(ctx context.Context, dir string) (*Env, error) {
	repo, err := repoRoot()
	if err != nil {
		return nil, err
	}

	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("user cache dir: %w", err)
	}

	env := &Env{
		Repo: repo, Out: filepath.Join(repo, "test", "sim", "out"),
		Cache: filepath.Join(cache, "nextdeploy-sim"), Dir: dir,
		Arch: "", CLI: "", Daemon: "", Simnet: "", KeyPath: "", PubKey: "", CACert: "", MirrorDir: "", CertDir: "",
	}

	steps := []func(context.Context) error{
		env.makeDirs, env.detectArch, env.buildBinaries, env.makeSSHKey, env.makeCA,
		env.makeMirror, env.buildImages,
	}

	for _, step := range steps {
		err = step(ctx)
		if err != nil {
			return nil, err
		}
	}

	return env, nil
}

func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errNoSource
	}

	root, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", ".."))
	if err != nil {
		return "", fmt.Errorf("repository root: %w", err)
	}

	return root, nil
}

func (e *Env) makeDirs(context.Context) error {
	for _, dir := range []string{e.Out, e.Cache, filepath.Join(e.Dir, "bin")} {
		err := os.MkdirAll(dir, dirPerm)
		if err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}

	return nil
}

func (e *Env) detectArch(ctx context.Context) error {
	arch, err := docker(ctx, "info", "--format", "{{.Architecture}}")
	if err != nil {
		return err
	}

	switch arch {
	case "aarch64", archARM64:
		e.Arch = archARM64
	case "x86_64", archAMD64:
		e.Arch = archAMD64
	default:
		return fmt.Errorf("%w: %q", errUnknownArch, arch)
	}

	return nil
}

// goBuild runs go build in the repository with extra environment and, when
// set, linker flags.
func (e *Env) goBuild(ctx context.Context, out, pkg string, env []string, ldflags string, tags ...string) error {
	args := []string{cmdBuild, "-o", out}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}

	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}

	args = append(args, pkg)

	// #nosec G204 -- fixed go invocation on this repository's packages.
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = e.Repo

	cmd.Env = append(os.Environ(), env...)

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build %s: %w\n%s", pkg, err, output)
	}

	return nil
}

func (e *Env) buildBinaries(ctx context.Context) error {
	bin := filepath.Join(e.Dir, "bin")
	linux := []string{"GOOS=linux", "GOARCH=" + e.Arch, "CGO_ENABLED=0"}

	e.CLI = filepath.Join(bin, "nextdeploy")
	e.Daemon = filepath.Join(bin, "nextdeployd")
	e.Simnet = filepath.Join(bin, "simnet")

	// The sim tag makes the CLI trust the simulator's throwaway release key
	// (shared/updater/key_sim.go), so it accepts the mirror's signed
	// checksums.txt. The daemon is built like a release.
	err := e.goBuild(ctx, e.CLI, "./cli", nil, "", "sim")
	if err != nil {
		return err
	}

	err = e.goBuild(ctx, e.Daemon, "./daemon/cmd/nextdeployd", linux, daemonLDFlags)
	if err != nil {
		return err
	}

	return e.goBuild(ctx, e.Simnet, "./test/sim/cmd/simnet", linux, "", "sim")
}

// makeSSHKey writes a throwaway ed25519 key pair; it lives only in Dir.
func (e *Env) makeSSHKey(context.Context) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("generate ssh key: %w", err)
	}

	block, err := ssh.MarshalPrivateKey(priv, "ndsim")
	if err != nil {
		return fmt.Errorf("marshal ssh key: %w", err)
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return fmt.Errorf("ssh public key: %w", err)
	}

	e.KeyPath = filepath.Join(e.Dir, "id_ed25519")
	e.PubKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " ndsim"

	return writeFile(e.KeyPath, pem.EncodeToMemory(block), privateFilePerm)
}

// makeCA creates a CA the nodes trust and a certificate for the GitHub
// hosts the prepare bootstrap downloads nextdeployd from.
func (e *Env) makeCA(context.Context) error {
	authority, err := newCA()
	if err != nil {
		return err
	}

	serverDER, keyDER, err := issueServerCert(authority.key, authority.cert)
	if err != nil {
		return err
	}

	e.CertDir = filepath.Join(e.Dir, "certs")
	e.CACert = filepath.Join(e.CertDir, "ca.pem")

	files := map[string][]byte{
		e.CACert: pem.EncodeToMemory(&pem.Block{Type: pemCert, Bytes: authority.der}),
		filepath.Join(e.CertDir, "server.pem"): pem.EncodeToMemory(
			&pem.Block{Type: pemCert, Bytes: serverDER}),
		filepath.Join(e.CertDir, "server-key.pem"): pem.EncodeToMemory(
			&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}

	for path, data := range files {
		err = writeFile(path, data, privateFilePerm)
		if err != nil {
			return err
		}
	}

	return nil
}

// certAuthority is the simulator's CA: its key, certificate and DER bytes.
type certAuthority struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	der  []byte
}

// newCA returns a fresh self-signed CA valid for caValidity.
func newCA() (*certAuthority, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ca key: %w", err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(caSerial),
		Subject:               pkix.Name{CommonName: "ndsim CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(caValidity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("ca cert: %w", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse ca cert: %w", err)
	}

	return &certAuthority{key: caKey, cert: cert, der: der}, nil
}

// issueServerCert signs a certificate for the mirror's hostnames and returns
// it with its private key, both DER.
func issueServerCert(caKey *ecdsa.PrivateKey, caCert *x509.Certificate) (certDER, keyDER []byte, err error) {
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("server key: %w", err)
	}

	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serverSerial),
		Subject:      pkix.Name{CommonName: githubHost},
		DNSNames:     mirrorHosts(),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(caValidity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	certDER, err = x509.CreateCertificate(rand.Reader, template, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, fmt.Errorf("server cert: %w", err)
	}

	keyDER, err = x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal server key: %w", err)
	}

	return certDER, keyDER, nil
}

// mirrorHosts are the hostnames the GitHub mirror answers for.
func mirrorHosts() []string {
	return []string{"api." + githubHost, githubHost}
}

// makeMirror lays out the URLs the prepare bootstrap fetches: the
// latest-release API answer, the daemon archive, and the release's
// checksums.txt with its checksums.txt.minisig. The signature is made with
// the simulator's throwaway key (updater.SimSign), which only the sim-tagged
// CLI the harness builds trusts; a release build would refuse this mirror.
func (e *Env) makeMirror(context.Context) error {
	e.MirrorDir = filepath.Join(e.Dir, "mirror")

	version := strings.TrimPrefix(mirrorTag, "v")
	latest := filepath.Join(e.MirrorDir, "repos", "aynaash", "nextdeploy", "releases", "latest")
	release := filepath.Join(e.MirrorDir, "aynaash", "nextdeploy", "releases", "download", mirrorTag)
	archiveName := "nextdeployd_" + version + "_linux_" + e.Arch + ".tar.gz"
	archive := filepath.Join(release, archiveName)

	err := writeFile(latest, []byte(`{"tag_name": "`+mirrorTag+`"}`+"\n"), publicFilePerm)
	if err != nil {
		return err
	}

	err = writeTarGz(archive, "nextdeployd", e.Daemon)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(archive) // #nosec G304 -- the archive this harness just wrote.
	if err != nil {
		return fmt.Errorf("read %s: %w", archive, err)
	}

	sum := sha256.Sum256(data)
	checksums := []byte(hex.EncodeToString(sum[:]) + "  " + archiveName + "\n")

	err = writeFile(filepath.Join(release, "checksums.txt"), checksums, publicFilePerm)
	if err != nil {
		return err
	}

	return writeFile(filepath.Join(release, "checksums.txt.minisig"), updater.SimSign(checksums), publicFilePerm)
}

// writeTarGz writes a GoReleaser-style archive holding one executable.
func writeTarGz(archive, name, src string) (err error) {
	data, err := os.ReadFile(src) // #nosec G304 -- a binary this harness just built.
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}

	err = os.MkdirAll(filepath.Dir(archive), dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(archive), err)
	}

	file, err := os.Create(archive) // #nosec G304 -- path inside the harness temp dir.
	if err != nil {
		return fmt.Errorf("create %s: %w", archive, err)
	}

	defer func() { err = errors.Join(err, file.Close()) }()

	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)

	err = tarWriter.WriteHeader(&tar.Header{Name: name, Mode: execFilePerm, Size: int64(len(data)), ModTime: time.Now()})
	if err != nil {
		return fmt.Errorf("tar header: %w", err)
	}

	_, err = tarWriter.Write(data)
	if err != nil {
		return fmt.Errorf("tar body: %w", err)
	}

	err = tarWriter.Close()
	if err != nil {
		return fmt.Errorf("close tar: %w", err)
	}

	err = gzipWriter.Close()
	if err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}

	return nil
}

// buildImages builds the node images and the tool image. Docker's layer
// cache makes this a no-op when nothing changed.
func (e *Env) buildImages(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()

	// test/stress's Dockerfile copies an authorized key and a daemon in at
	// build time. The simulator installs its throwaway key at runtime and
	// prepare installs the daemon under test, so the build context carries
	// fixed placeholders and the image layers stay cached across runs.
	nodeCtx := filepath.Join(e.Dir, "nodectx")

	err := writeFile(filepath.Join(nodeCtx, "test_ed25519.pub"),
		[]byte("# replaced at runtime by the simulator\n"), publicFilePerm)
	if err != nil {
		return err
	}

	err = writeFile(filepath.Join(nodeCtx, "bin", "nextdeployd"),
		[]byte("#!/bin/sh\necho 'placeholder: nextdeploy prepare installs the real nextdeployd' >&2\nexit 1\n"),
		execFilePerm)
	if err != nil {
		return err
	}

	toolCtx := filepath.Join(e.Dir, "toolctx")

	err = copyFile(e.Simnet, filepath.Join(toolCtx, "simnet"), execFilePerm)
	if err != nil {
		return err
	}

	dockerDir := filepath.Join(e.Repo, "test", "sim", "docker")

	builds := [][]string{
		{cmdBuild, "-q", "-t", imageVPSNode, "-f", filepath.Join(e.Repo, "test", "stress", "Dockerfile.vps-node"), nodeCtx},
		{
			cmdBuild, "-q", "-t", imageNode, "--build-arg", "BASE=" + imageVPSNode, "-f",
			filepath.Join(dockerDir, "Dockerfile.node"), dockerDir,
		},
		{cmdBuild, "-q", "-t", imageTool, "-f", filepath.Join(dockerDir, "Dockerfile.tool"), toolCtx},
	}

	for _, args := range builds {
		_, err = docker(ctx, args...)
		if err != nil {
			return err
		}
	}

	return nil
}

func writeFile(path string, data []byte, perm os.FileMode) error {
	err := os.MkdirAll(filepath.Dir(path), dirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}

	err = os.WriteFile(path, data, perm) // #nosec G703 -- paths are the harness's own temp, cache and out dirs.
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	data, err := os.ReadFile(src) // #nosec G304 -- harness-built files.
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}

	return writeFile(dst, data, perm)
}
