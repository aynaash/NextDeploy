package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	// requiredServerFilesName is the resolved next.config `next build` saves
	// in the distDir (and copies into the standalone tree).
	requiredServerFilesName = "required-server-files.json"
	// maxRequiredServerFilesBytes caps the read; the file is a few KiB.
	maxRequiredServerFilesBytes = 8 << 20
	// defaultNextDistDir is Next's distDir when next.config sets none.
	defaultNextDistDir = ".next"

	// imgOptSafeModeWarning is printed when next.config turns on
	// experimental.imgOptSafeMode for a Cloudflare deploy.
	imgOptSafeModeWarning = "next.config sets experimental.imgOptSafeMode, which loads " +
		"@next/safe-image-optimization: native or WASM image code that can't run in a Cloudflare Worker. " +
		"On Cloudflare, /_next/image goes through Cloudflare Images instead, so the setting does nothing there."
)

// resolvedExperimentalFlags is the resolved next.config `experimental` this
// file reads.
type resolvedExperimentalFlags struct {
	ImgOptSafeMode bool `json:"imgOptSafeMode"`
}

// resolvedNextConfig is the resolved next.config in required-server-files.json.
type resolvedNextConfig struct {
	Experimental resolvedExperimentalFlags `json:"experimental"`
}

// resolvedExperimental is the part of required-server-files.json this file reads.
type resolvedExperimental struct {
	Config resolvedNextConfig `json:"config"`
}

// imgOptSafeModeOn reports whether the build in appDir/distDir ("" is .next)
// resolved experimental.imgOptSafeMode to true. Next 16.5+ then requires
// @next/safe-image-optimization, which a Worker can't load (it is left
// external, see optionalExternalPackages). An unreadable file reads as off.
func imgOptSafeModeOn(appDir, distDir string) bool {
	if distDir == "" {
		distDir = defaultNextDistDir
	}

	path := filepath.Join(appDir, distDir, requiredServerFilesName)

	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRequiredServerFilesBytes {
		return false
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return false
	}

	var doc resolvedExperimental

	err = json.Unmarshal(data, &doc)

	return err == nil && doc.Config.Experimental.ImgOptSafeMode
}

// warnImgOptSafeMode warns when the build in appDir/distDir turned on
// experimental.imgOptSafeMode.
func warnImgOptSafeMode(log *shared.Logger, appDir, distDir string) {
	if imgOptSafeModeOn(appDir, distDir) {
		log.Warn("%s", imgOptSafeModeWarning)
	}
}
