package nextcompile

import "os"

// Permissions for everything the compiler writes under <OutDir>/_nextdeploy.
//
// The tree ends up in a Worker bundle and may contain compiled
// secrets-by-reference, so directories are 0o750 (rwxr-x---) and files are
// 0o600: the only reader is the same user's esbuild/wrangler step. Other
// users on a shared build host cannot read the pre-bundle artifacts.
// Do not widen these.
const (
	compilerOutputDirPerm  os.FileMode = 0o750
	compilerOutputFilePerm os.FileMode = 0o600
)
