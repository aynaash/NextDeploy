package prepare

import (
	"testing"
)

// withBasePackages gives host everything basePackagesStep installs.
func withBasePackages(host *fakeHost) {
	for _, bin := range []string{"curl", "tar", "unzip"} {
		host.bins[bin] = "/usr/bin/" + bin
	}

	host.files[caBundlePaths()[0]] = []byte("bundle")
}

func TestBasePackagesDoneChecksAllFour(t *testing.T) {
	t.Parallel()

	step := basePackagesStep(PkgApt)

	host := newFakeHost()
	withBasePackages(host)

	if !step.Done(host) {
		t.Fatal("Done = false with curl, tar, unzip and a CA bundle present")
	}

	// A host prepared before unzip joined the list: curl and tar only.
	noUnzip := newFakeHost()
	withBasePackages(noUnzip)
	delete(noUnzip.bins, "unzip")

	if step.Done(noUnzip) {
		t.Error("Done = true on a host without unzip; it would never be installed")
	}

	noCA := newFakeHost()
	withBasePackages(noCA)
	delete(noCA.files, caBundlePaths()[0])

	if step.Done(noCA) {
		t.Error("Done = true on a host without a CA bundle")
	}

	// The RHEL family keeps its bundle somewhere else.
	rhel := newFakeHost()
	withBasePackages(rhel)
	delete(rhel.files, caBundlePaths()[0])
	rhel.files["/etc/pki/tls/certs/ca-bundle.crt"] = []byte("bundle")

	if !step.Done(rhel) {
		t.Error("Done = false with the RHEL CA bundle present")
	}
}

func TestLogrotateDoneComparesContent(t *testing.T) {
	t.Parallel()

	const path = "/etc/logrotate.d/caddy"

	step := logrotateStep(CaddyLogDir, path, logrotateCaddy)

	host := newFakeHost()
	if step.Done(host) {
		t.Error("Done = true with no policy installed")
	}

	host.files[path] = []byte("/var/log/caddy/*.log {\n  weekly\n}\n")
	if step.Done(host) {
		t.Error("Done = true with an older policy; the new one would never reach this host")
	}

	err := step.Apply(host)
	if err != nil {
		t.Fatal(err)
	}

	if !step.Done(host) {
		t.Error("Done = false right after Apply wrote the policy")
	}
}

func TestHasAuthorizedKeysReadsSSHDConfig(t *testing.T) {
	t.Parallel()

	const deployEntry = "deploy:x:1001:1001::/home/deploy:/bin/bash"

	for _, testCase := range []struct {
		name, sshdT string
		files       map[string]string
		failMatch   bool
		want        bool
	}{
		{
			name:      "keys in a central file",
			sshdT:     "port 22\nauthorizedkeysfile /etc/ssh/authorized_keys/%u\n",
			files:     map[string]string{"/etc/ssh/authorized_keys/deploy": "ssh-ed25519 AAAA me\n"},
			failMatch: false,
			want:      true,
		},
		{
			name:      "home file sshd does not read",
			sshdT:     "port 22\nauthorizedkeysfile /etc/ssh/authorized_keys/%u\n",
			files:     map[string]string{"/home/deploy/.ssh/authorized_keys": "ssh-ed25519 AAAA me\n"},
			failMatch: false,
			want:      false,
		},
		{
			name:      "second file in the list",
			sshdT:     "authorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2\n",
			files:     map[string]string{"/home/deploy/.ssh/authorized_keys2": "ssh-ed25519 AAAA me\n"},
			failMatch: false,
			want:      true,
		},
		{
			name:      "uid token",
			sshdT:     "authorizedkeysfile /var/keys/%U\n",
			files:     map[string]string{"/var/keys/1001": "ssh-ed25519 AAAA me\n"},
			failMatch: false,
			want:      true,
		},
		{
			name:      "none",
			sshdT:     "authorizedkeysfile none\n",
			files:     map[string]string{"/home/deploy/.ssh/authorized_keys": "ssh-ed25519 AAAA me\n"},
			failMatch: false,
			want:      false,
		},
		{
			name:      "old sshd refuses -C user= alone",
			sshdT:     "authorizedkeysfile /etc/ssh/keys/%u\n",
			files:     map[string]string{"/etc/ssh/keys/deploy": "ssh-ed25519 AAAA me\n"},
			failMatch: true,
			want:      true,
		},
	} {
		host := newFakeHost()
		host.outputs["getent passwd deploy"] = deployEntry
		host.outputs["sshd -T"] = testCase.sshdT

		if testCase.failMatch {
			host.failCmd["-C user="] = errInjected
		}

		for path, content := range testCase.files {
			host.files[path] = []byte(content)
		}

		if got := hasAuthorizedKeys(host, "deploy"); got != testCase.want {
			t.Errorf("%s: hasAuthorizedKeys = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestAuthorizedKeysFilesDefault(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["sshd"] = errInjected

	got := authorizedKeysFiles(host, "deploy")
	if len(got) != 2 || got[0] != ".ssh/authorized_keys" || got[1] != ".ssh/authorized_keys2" {
		t.Errorf("authorizedKeysFiles without sshd = %q, want sshd's default", got)
	}
}

func TestExpandAuthorizedKeysPath(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct{ pattern, want string }{
		{".ssh/authorized_keys", "/home/deploy/.ssh/authorized_keys"},
		{"%h/.ssh/keys", "/home/deploy/.ssh/keys"},
		{"/etc/ssh/keys/%u", "/etc/ssh/keys/deploy"},
		{"/etc/ssh/keys/%U", "/etc/ssh/keys/1001"},
		{"/etc/ssh/100%%/%u", "/etc/ssh/100%/deploy"},
		{"/etc/ssh/keys/%", "/etc/ssh/keys/%"},
		{"/etc/ssh/keys/%x", ""},
		{"NONE", ""},
		{"/etc/ssh/keys/*", ""},
	} {
		if got := expandAuthorizedKeysPath(testCase.pattern, "deploy", "1001", "/home/deploy"); got != testCase.want {
			t.Errorf("expandAuthorizedKeysPath(%q) = %q, want %q", testCase.pattern, got, testCase.want)
		}
	}
}
