package daemon

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"syscall"
)

const (
	// releaseTreeDirPerm is u=rwx,g=rx for every directory of a fresh release.
	releaseTreeDirPerm fs.FileMode = 0o750
	// releaseTreeFilePerm is u=rw,g=r for a file with no execute bit.
	releaseTreeFilePerm fs.FileMode = 0o640
	// releaseTreeExecPerm is u=rwx,g=rx for a file that had any execute bit
	// (node_modules/.bin/next, esbuild, prisma engines).
	releaseTreeExecPerm fs.FileMode = 0o750
	// releaseTreeAnyExec is every execute bit.
	releaseTreeAnyExec fs.FileMode = 0o111
	// appDirsPerm is the app dir and its releases dir: root-owned, the
	// service group may traverse and list, nobody else may.
	appDirsPerm fs.FileMode = 0o750
)

// serviceOwner is the uid and gid of the nextdeploy service account.
type serviceOwner struct {
	uid, gid int
}

// lookupServiceOwner resolves the nextdeploy service account.
func lookupServiceOwner() (serviceOwner, error) {
	account, err := user.Lookup(envFileOwner)
	if err != nil {
		return serviceOwner{}, fmt.Errorf("look up user %s: %w", envFileOwner, err)
	}

	uid, gid, err := numericOwner(account)
	if err != nil {
		return serviceOwner{}, err
	}

	return serviceOwner{uid: uid, gid: gid}, nil
}

// releaseTreeMode is the mode a release entry gets: u+rwX,g+rX,o-rwx. Files
// keep execute permission when they had any execute bit, so binaries in
// node_modules still run; nothing is world-readable.
func releaseTreeMode(info fs.FileInfo) fs.FileMode {
	switch {
	case info.IsDir():
		return releaseTreeDirPerm
	case info.Mode().Perm()&releaseTreeAnyExec != 0:
		return releaseTreeExecPerm
	default:
		return releaseTreeFilePerm
	}
}

// ensureReleasePermissions gives a freshly extracted release to the service
// account and normalises its modes. It runs before the app has ever run in
// releaseDir, and only there: never over older releases, which the app could
// write while they were live.
//
// Every step goes through an os.Root on releaseDir and never follows a
// symlink: links are re-owned with Lchown and not chmod-ed, so a link to
// /etc/shadow stays a link and /etc/shadow keeps its owner. The old pass ran
// `find -exec chown` as root over the whole app dir, which follows symlinks.
// Errors are logged: off-server (no nextdeploy user, not root) the walk
// still normalises modes.
// owner nil (no nextdeploy account, e.g. off-server) keeps the owner and
// still normalises modes.
func ensureReleasePermissions(releaseDir string, owner *serviceOwner) {
	root, err := os.OpenRoot(releaseDir)
	if err != nil {
		log.Printf("[ship] Warning: open release %s for permissions: %v", releaseDir, err)

		return
	}
	defer func() {
		closeErr := root.Close()
		if closeErr != nil {
			log.Printf("[ship] Warning: close %s: %v", releaseDir, closeErr)
		}
	}()

	walkErr := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		fixReleaseEntry(root, name, entry, owner)

		return nil
	})
	if walkErr != nil {
		log.Printf("[ship] Warning: walk release %s for permissions: %v", releaseDir, walkErr)
	}
}

// fixReleaseEntry re-owns and re-modes one entry of the release. fs.WalkDir
// does not descend into symlinked directories, and Lchown/the symlink check
// keep the link's target untouched.
func fixReleaseEntry(root *os.Root, name string, entry fs.DirEntry, owner *serviceOwner) {
	if owner != nil {
		err := root.Lchown(name, owner.uid, owner.gid)
		if err != nil {
			log.Printf("[ship] Warning: chown %s: %v", name, err)
		}
	}

	if !entry.IsDir() && !entry.Type().IsRegular() {
		return
	}

	info, err := entry.Info()
	if err != nil {
		log.Printf("[ship] Warning: stat %s: %v", name, err)

		return
	}

	want := releaseTreeMode(info)
	if info.Mode().Perm() == want {
		return
	}

	err = root.Chmod(name, want)
	if err != nil {
		log.Printf("[ship] Warning: chmod %s: %v", name, err)
	}
}

// secureAppDirs makes the app dir and its releases dir root-owned, group
// nextdeploy, mode 0750. Only those two directories are touched, never the
// trees below them. Older installs gave both to nextdeploy, so the app user
// could rename `releases` or swap `current` for a symlink and steer the root
// daemon's next write. Each directory is opened with O_NOFOLLOW and changed
// through the descriptor: a symlink in its place is refused, and nothing can
// be swapped between the check and the change.
func secureAppDirs(appDir string, owner *serviceOwner) error {
	for _, dir := range []string{appDir, filepath.Join(appDir, "releases")} {
		err := secureAppDir(dir, owner)
		if err != nil {
			return err
		}
	}

	return nil
}

// secureAppDir applies secureAppDirs to one directory.
func secureAppDir(dir string, owner *serviceOwner) error {
	// #nosec G304 -- dir is built from the daemon's apps dir and a validated app name.
	handle, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return fmt.Errorf("open %s without following links: %w", dir, err)
	}

	if owner != nil {
		err = handle.Chown(0, owner.gid)
		if err != nil {
			log.Printf("[ship] Warning: chown %s to root:%s: %v", dir, envFileOwner, err)
		}
	}

	err = handle.Chmod(appDirsPerm)
	if err != nil {
		return closeFileAfterError(handle, fmt.Errorf("chmod %s: %w", dir, err))
	}

	err = handle.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", dir, err)
	}

	return nil
}

// releaseOwner is the account fresh releases are given to: the handler's
// override in tests, else the nextdeploy account. nil (logged) when the
// account cannot be resolved, so ownership is left alone.
func (ch *CommandHandler) releaseOwner() *serviceOwner {
	if ch.serviceOwner != nil {
		return ch.serviceOwner
	}

	owner, err := lookupServiceOwner()
	if err != nil {
		log.Printf("[ship] Warning: release files keep their owner: %v", err)

		return nil
	}

	return &owner
}
