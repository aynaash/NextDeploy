package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// One developer, one source of secrets: the same nextdeploy.yml (key_path:
// ~/.ssh/id_ed25519) must deploy from the laptop, where the file exists, and
// from CI, where only SSH_PRIVATE_KEY does.

const missingKeyPath = "~/.ssh/id_ed25519"

// fakeServerKey returns the private key the fake server authorizes, as file
// bytes and as a raw key for an agent.
func fakeServerKey(t *testing.T, fake *fakeSSHServer) ([]byte, ed25519.PrivateKey) {
	t.Helper()

	pemBytes := readTestFile(t, fake.keyPath)

	raw, err := ssh.ParseRawPrivateKey(pemBytes)
	if err != nil {
		t.Fatalf("parse fake server key: %v", err)
	}

	priv, ok := raw.(*ed25519.PrivateKey)
	if !ok {
		t.Fatalf("fake server key is %T, want *ed25519.PrivateKey", raw)
	}

	return pemBytes, *priv
}

// connectWith connects to fake as a server entry with keyPath and sshKey.
func connectWith(t *testing.T, fake *fakeSSHServer, keyPath, sshKey string) error {
	t.Helper()

	cfg := testServerConfig(testServerName, fakeLoopback, fake.port, keyPath)
	cfg.SSHKey = sshKey

	client, err := connectSSH(&cfg)
	if err == nil {
		closeAll(t, client)
	}

	return err
}

func TestInlineKeyWhenKeyFileMissing(t *testing.T) {
	fake := startFakeSSHServer(t)
	pemBytes, _ := fakeServerKey(t, fake)
	wrongPEM := readTestFile(t, writeTestPrivateKey(t, newTestEd25519(t), ""))

	t.Run("SSH_PRIVATE_KEY", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, string(pemBytes))

		err := connectWith(t, fake, missingKeyPath, "")
		if err != nil {
			t.Fatalf("connect with SSH_PRIVATE_KEY: %v", err)
		}
	})

	t.Run("per-server variable wins over the shared one", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, string(wrongPEM))
		t.Setenv(sshPrivateKeyEnv+"_PROD", string(pemBytes))

		err := connectWith(t, fake, missingKeyPath, "")
		if err != nil {
			t.Fatalf("connect with SSH_PRIVATE_KEY_PROD: %v", err)
		}
	})

	t.Run("ssh_key in nextdeploy.yml wins over the environment", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, string(wrongPEM))

		err := connectWith(t, fake, "", string(pemBytes))
		if err != nil {
			t.Fatalf("connect with ssh_key: %v", err)
		}
	})

	t.Run("one-line key with literal \\n", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, strings.ReplaceAll(string(pemBytes), "\n", `\n`))

		err := connectWith(t, fake, missingKeyPath, "")
		if err != nil {
			t.Fatalf("connect with an escaped key: %v", err)
		}
	})

	t.Run("an existing key file wins over the environment", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, string(wrongPEM))

		err := connectWith(t, fake, fake.keyPath, "")
		if err != nil {
			t.Fatalf("connect with key file: %v", err)
		}
	})
}

func TestInlineKeyErrors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	t.Run("garbage names the variable, not the value", func(t *testing.T) {
		t.Setenv(sshPrivateKeyEnv, "hunter2-not-a-key")

		cfg := testServerConfig(testServerName, fakeLoopback, 0, missingKeyPath)

		_, err := getAuthMethods(t.Context(), &cfg)
		if err == nil || !strings.Contains(err.Error(), sshPrivateKeyEnv) {
			t.Fatalf("error = %v, want one naming %s", err, sshPrivateKeyEnv)
		}

		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error leaks the variable's value: %v", err)
		}
	})

	t.Run("nothing at all is errNoKeyPath", func(t *testing.T) {
		cfg := testServerConfig(testServerName, fakeLoopback, 0, "")

		_, err := getAuthMethods(t.Context(), &cfg)
		if !errors.Is(err, errNoKeyPath) {
			t.Fatalf("error = %v, want errNoKeyPath", err)
		}
	})

	t.Run("an ssh_key whose variable is unset counts as unset", func(t *testing.T) {
		cfg := testServerConfig(testServerName, fakeLoopback, 0, "")
		cfg.SSHKey = "${NEXTDEPLOY_TEST_UNSET_KEY}"

		_, err := getAuthMethods(t.Context(), &cfg)
		if !errors.Is(err, errNoKeyPath) {
			t.Fatalf("error = %v, want errNoKeyPath", err)
		}
	})
}

// startTestAgent serves an in-memory ssh-agent holding keys and points
// SSH_AUTH_SOCK at it for the rest of the test.
func startTestAgent(t *testing.T, keys ...agent.AddedKey) {
	t.Helper()

	keyring := agent.NewKeyring()

	for _, key := range keys {
		err := keyring.Add(key)
		if err != nil {
			t.Fatalf("add key to agent: %v", err)
		}
	}

	// t.TempDir() puts the test name in the path, which overruns macOS's
	// 104-byte limit for a unix socket path; a short temp dir does not.
	dir, err := os.MkdirTemp("", "nda") //nolint:usetesting // see above: t.TempDir paths are too long for a socket.
	if err != nil {
		t.Fatalf("socket dir: %v", err)
	}

	t.Cleanup(func() {
		removeErr := os.RemoveAll(dir)
		if removeErr != nil {
			t.Errorf("remove socket dir: %v", removeErr)
		}
	})

	sock := filepath.Join(dir, "a")

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "unix", sock)
	if err != nil {
		t.Fatalf("listen on agent socket: %v", err)
	}

	t.Cleanup(func() { closeQuietly("agent listener", listener) })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			go func() {
				_ = agent.ServeAgent(keyring, conn) //nolint:errcheck // the client hanging up ends ServeAgent with an error.
			}()
		}
	}()

	t.Setenv(sshAuthSockEnv, sock)
}

func newTestEd25519(t *testing.T) ed25519.PrivateKey {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	return priv
}

func TestAgentAuth(t *testing.T) {
	fake := startFakeSSHServer(t)
	_, deployKey := fakeServerKey(t, fake)

	t.Run("no key_path uses the agent", func(t *testing.T) {
		startTestAgent(t, agent.AddedKey{PrivateKey: deployKey})

		err := connectWith(t, fake, "", "")
		if err != nil {
			t.Fatalf("connect through agent: %v", err)
		}
	})

	t.Run("a .pub key_path offers only its key, under MaxAuthTries", func(t *testing.T) {
		others := make([]agent.AddedKey, 0, maxAgentAttempts+2)
		for range maxAgentAttempts + 1 {
			others = append(others, agent.AddedKey{PrivateKey: newTestEd25519(t)})
		}

		startTestAgent(t, append(others, agent.AddedKey{PrivateKey: deployKey})...)

		pubPath := writePublicKeyFile(t, deployKey)
		cfg := testServerConfig(testServerName, fakeLoopback, fake.port, pubPath)

		signers, err := authSigners(t.Context(), &cfg)
		if err != nil || len(signers) != 1 {
			t.Fatalf("authSigners = %d signers, %v; want exactly the deploy key", len(signers), err)
		}

		err = connectWith(t, fake, pubPath, "")
		if err != nil {
			t.Fatalf("connect with .pub key_path: %v", err)
		}
	})

	t.Run("a .pub whose key is not loaded", func(t *testing.T) {
		startTestAgent(t, agent.AddedKey{PrivateKey: newTestEd25519(t)})

		cfg := testServerConfig(testServerName, fakeLoopback, 0, writePublicKeyFile(t, deployKey))

		_, err := authSigners(t.Context(), &cfg)
		if !errors.Is(err, errAgentKeyNotLoaded) {
			t.Fatalf("error = %v, want errAgentKeyNotLoaded", err)
		}
	})

	t.Run("an empty agent", func(t *testing.T) {
		startTestAgent(t)

		cfg := testServerConfig(testServerName, fakeLoopback, 0, "")

		_, err := authSigners(t.Context(), &cfg)
		if !errors.Is(err, errAgentEmpty) {
			t.Fatalf("error = %v, want errAgentEmpty", err)
		}
	})
}

// writePublicKeyFile writes priv's public key as an id_*.pub line.
func writePublicKeyFile(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()

	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatalf("public key: %v", err)
	}

	pubPath := filepath.Join(t.TempDir(), "id_ed25519.pub")
	writeFile(t, pubPath, string(ssh.MarshalAuthorizedKey(pub)))

	return pubPath
}

// trustOnlyCA makes fake accept certificates signed by ca and nothing else,
// so a passing connection proves the certificate was used.
func trustOnlyCA(fake *fakeSSHServer, caSigner ssh.Signer) {
	checker := &ssh.CertChecker{
		IsUserAuthority: func(auth ssh.PublicKey) bool {
			return bytes.Equal(auth.Marshal(), caSigner.PublicKey().Marshal())
		},
	}
	fake.setPublicKeyCallback(checker.Authenticate)
}

// Certificate validity ends: never, or long ago.
const (
	certNeverExpires = uint64(ssh.CertTimeInfinity)
	certExpired      = uint64(1) // 1970-01-01T00:00:01Z.
)

// signUserCert issues a certificate for priv, signed by caSigner and valid
// until validBefore (unix seconds).
func signUserCert(t *testing.T, caSigner ssh.Signer, priv ed25519.PrivateKey, validBefore uint64) *ssh.Certificate {
	t.Helper()

	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatalf("public key: %v", err)
	}

	cert := &ssh.Certificate{
		Key:             pub,
		CertType:        ssh.UserCert,
		KeyId:           "ci",
		ValidPrincipals: []string{fakeUser},
		ValidAfter:      0,
		ValidBefore:     validBefore,
	}

	err = cert.SignCert(rand.Reader, caSigner)
	if err != nil {
		t.Fatalf("sign certificate: %v", err)
	}

	return cert
}

func TestCertificateAuth(t *testing.T) {
	fake := startFakeSSHServer(t)
	caSigner := newTestKeyPair(t).signer

	trustOnlyCA(fake, caSigner)

	writeCert := func(t *testing.T, keyPath string, cert *ssh.Certificate) {
		t.Helper()

		writeFile(t, keyPath+certFileSuffix, string(ssh.MarshalAuthorizedKey(cert)))
	}

	t.Run("key file with a -cert.pub next to it", func(t *testing.T) {
		priv := newTestEd25519(t)
		keyPath := writeTestPrivateKey(t, priv, "")
		writeCert(t, keyPath, signUserCert(t, caSigner, priv, certNeverExpires))

		err := connectWith(t, fake, keyPath, "")
		if err != nil {
			t.Fatalf("connect with certificate: %v", err)
		}
	})

	t.Run("an expired certificate is refused by the server", func(t *testing.T) {
		priv := newTestEd25519(t)
		keyPath := writeTestPrivateKey(t, priv, "")
		writeCert(t, keyPath, signUserCert(t, caSigner, priv, certExpired))

		err := connectWith(t, fake, keyPath, "")
		if err == nil {
			t.Fatal("connected with an expired certificate")
		}
	})

	t.Run("a certificate for another key is a local error", func(t *testing.T) {
		keyPath := writeTestPrivateKey(t, newTestEd25519(t), "")
		writeCert(t, keyPath, signUserCert(t, caSigner, newTestEd25519(t), certNeverExpires))

		cfg := testServerConfig(testServerName, fakeLoopback, fake.port, keyPath)

		_, err := authSigners(t.Context(), &cfg)
		if !errors.Is(err, errCertNotForKey) {
			t.Fatalf("error = %v, want errCertNotForKey", err)
		}
	})

	t.Run("a certificate held by the agent", func(t *testing.T) {
		priv := newTestEd25519(t)
		startTestAgent(t, agent.AddedKey{PrivateKey: priv, Certificate: signUserCert(t, caSigner, priv, certNeverExpires)})

		err := connectWith(t, fake, "", "")
		if err != nil {
			t.Fatalf("connect with agent certificate: %v", err)
		}
	})
}

func TestCertificatesFirst(t *testing.T) {
	t.Parallel()

	caSigner := newTestKeyPair(t).signer
	priv := newTestEd25519(t)

	plain, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}

	certSigner, err := ssh.NewCertSigner(signUserCert(t, caSigner, priv, certNeverExpires), plain)
	if err != nil {
		t.Fatalf("cert signer: %v", err)
	}

	got := certificatesFirst([]ssh.Signer{plain, certSigner})
	if certRank(got[0]) != 0 || certRank(got[1]) != 1 {
		t.Error("certificate not ordered before the plain key")
	}
}

func TestUnescapeNewlines(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]string{
		`a\nb`:       "a\nb",
		"a\nb":       "a\nb",
		"a\nb\\nc":   "a\nb\\nc", // Real newlines present: left alone.
		"no escapes": "no escapes",
	} {
		if got := unescapeNewlines(input); got != want {
			t.Errorf("unescapeNewlines(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestServerEnvNames pins the per-server variable names the docs promise.
func TestServerEnvNames(t *testing.T) {
	t.Parallel()

	got := strings.Join(config.ServerEnvNames("web-01", sshPrivateKeyEnv), ",")
	if got != "SSH_PRIVATE_KEY_WEB_01,SSH_PRIVATE_KEY" {
		t.Errorf("ServerEnvNames = %s", got)
	}
}
