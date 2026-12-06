package nextcompile

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/shared/protection"
)

// EmitProtectionConfig writes <outDir>/_nextdeploy/protection.json — the policy
// the runtime guard reads. When policy is nil the file holds the JSON literal
// `null` so worker_entry.mjs's static `import protection from "./protection.json"`
// always resolves and the dispatcher treats it as "no guard". The file is
// written owner-only (compilerOutputFilePerm). Returns the path.
func EmitProtectionConfig(policy *protection.Runtime, outDir string) (string, error) {
	dir := filepath.Join(outDir, "_nextdeploy")

	err := os.MkdirAll(dir, compilerOutputDirPerm)
	if err != nil {
		return "", fmt.Errorf("mkdir _nextdeploy: %w", err)
	}

	data, err := protectionConfigBytes(policy)
	if err != nil {
		return "", err
	}

	path := filepath.Join(dir, "protection.json")

	err = os.WriteFile(path, data, compilerOutputFilePerm)
	if err != nil {
		return "", fmt.Errorf("write protection.json: %w", err)
	}

	return path, nil
}

// protectionConfigBytes renders the protection.json body: the policy JSON
// plus a trailing newline, or "null\n" when there is no policy.
func protectionConfigBytes(policy *protection.Runtime) ([]byte, error) {
	if policy == nil {
		return []byte("null\n"), nil
	}

	encoded, err := policy.JSON()
	if err != nil {
		return nil, fmt.Errorf("marshal protection: %w", err)
	}

	return append(encoded, '\n'), nil
}
