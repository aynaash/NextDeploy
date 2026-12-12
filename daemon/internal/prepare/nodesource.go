package prepare

import (
	_ "embed"
	"fmt"
	"path"
)

// NodeSource's repository signing keys, shipped inside the binary.
//
// prepare used to run NodeSource's setup_<major>.x script as root straight
// from curl. Nothing verified that script: whoever controlled
// deb.nodesource.com, its CDN or the connection to it got a root shell on
// every server NextDeploy prepares. All the script does is fetch this key and
// write a repo file, so prepare now does both itself, with the key pinned
// here. apt and dnf then verify every package against it, and a key swapped
// upstream makes the install fail instead of being trusted.
//
// Fingerprints, for checking a new copy before replacing either file:
//   - deb: 6F71 F525 2828 41EE DAF8  51B4 2F59 B5F9 9B1B E0B4
//     (https://deb.nodesource.com/gpgkey/nodesource-repo.gpg.key)
//   - rpm: 242B 8138 31AF 0956 2B6C  46F7 6B88 DA4E 3AF2 8A14
//     (https://rpm.nodesource.com/gpgkey/ns-operations-public.key)
var (
	//go:embed nodesource/deb-repo.asc
	nodeSourceDebKey []byte
	//go:embed nodesource/rpm-repo.asc
	nodeSourceRPMKey []byte
)

// Where the pinned keys are installed. Signed-By accepts an armored key when
// the file name ends in .asc (apt 1.4 and later).
const (
	nodeSourceDebKeyPath = "/usr/share/keyrings/nodesource.asc"
	nodeSourceRPMKeyPath = "/etc/pki/rpm-gpg/RPM-GPG-KEY-nodesource"
)

// nodeSourceKey returns the key and the path it is installed at for manager.
func nodeSourceKey(manager PackageManager) (key []byte, keyPath string) {
	if manager == PkgApt {
		return nodeSourceDebKey, nodeSourceDebKeyPath
	}

	return nodeSourceRPMKey, nodeSourceRPMKeyPath
}

// installNodeSourceKey writes the pinned key where the repo file points.
func installNodeSourceKey(host Host, manager PackageManager) error {
	key, keyPath := nodeSourceKey(manager)

	err := mkdirAll(host, path.Dir(keyPath), publicDirPerm)
	if err != nil {
		return err
	}

	return writeFile(host, keyPath, string(key), configFilePerm)
}

// nodeInstallScript renders the NodeSource install for manager: the repo file
// NodeSource's setup script would write, pointing at the pinned key, then the
// install. Run installNodeSourceKey first.
//
// It writes the same repo files the setup script does (and removes the
// script's older nodesource.list), so a host that once ran the script ends up
// with one NodeSource source, not two that disagree on Signed-By.
func nodeInstallScript(manager PackageManager) string {
	if manager == PkgApt {
		return fmt.Sprintf(`set -e
ARCH="$(dpkg --print-architecture)"
case "$ARCH" in
  amd64|arm64) ;;
  *) echo "NodeSource publishes Node.js for amd64 and arm64 only, not $ARCH" >&2; exit 1 ;;
esac
rm -f /etc/apt/sources.list.d/nodesource.list
cat > /etc/apt/sources.list.d/nodesource.sources <<EOF
Types: deb
URIs: https://deb.nodesource.com/node_%s.x
Suites: nodistro
Components: main
Architectures: $ARCH
Signed-By: %s
EOF
printf 'Package: nodejs\nPin: origin deb.nodesource.com\nPin-Priority: 600\n' > /etc/apt/preferences.d/nodejs
%s update -qq
%s install -y -qq nodejs
`, NodeMajor, nodeSourceDebKeyPath, aptGet, aptGet)
	}

	return fmt.Sprintf(`set -e
case "$(uname -m)" in
  x86_64|aarch64) ;;
  *) echo "NodeSource publishes Node.js for x86_64 and aarch64 only, not $(uname -m)" >&2; exit 1 ;;
esac
rm -f /etc/yum.repos.d/nodesource*.repo
cat > /etc/yum.repos.d/nodesource-nodejs.repo <<'EOF'
[nodesource-nodejs]
name=Node.js Packages for Linux RPM based distros - $basearch
baseurl=https://rpm.nodesource.com/pub_%s.x/nodistro/nodejs/$basearch
priority=9
enabled=1
gpgcheck=1
gpgkey=file://%s
module_hotfixes=1
EOF
%s install -y -q %s nodejs
`, NodeMajor, nodeSourceRPMKeyPath, string(manager), rpmNetworkOptions)
}
