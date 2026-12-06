package nextcore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
)

type PackageManager string

const (
	NPM     PackageManager = "npm"
	Yarn    PackageManager = "yarn"
	PNPM    PackageManager = "pnpm"
	BUN     PackageManager = "bun"
	Unknown PackageManager = "unknown"
)

// Scores DetectPackageManager adds per signal; the highest total wins.
const (
	pmScoreLockfile        = 100
	pmScoreConfigFile      = 40
	pmScoreStoreDir        = 30
	pmScoreEnvVar          = 30
	pmScorePackageJSONWord = 20
	pmScorePackageJSONName = 50
)

// errNotNodeProject is returned by DetectPackageManager when the project has
// no package.json.
var errNotNodeProject = errors.New("not a Node.js project")

// packageManagerIndicator is a file whose presence votes for a manager.
type packageManagerIndicator struct {
	file    string
	manager PackageManager
	weight  int
}

// packageManagerPriority orders managers for tie-breaking (earlier wins) and
// for deterministic iteration.
func packageManagerPriority() []PackageManager {
	return []PackageManager{PNPM, Yarn, NPM, BUN}
}

func packageManagerIndicators() []packageManagerIndicator {
	return []packageManagerIndicator{
		{file: "pnpm-lock.yaml", manager: PNPM, weight: pmScoreLockfile},
		{file: "yarn.lock", manager: Yarn, weight: pmScoreLockfile},
		{file: "package-lock.json", manager: NPM, weight: pmScoreLockfile},
		{file: "bun.lockb", manager: BUN, weight: pmScoreLockfile},
		{file: "bun.lock", manager: BUN, weight: pmScoreLockfile},
		{file: ".npmrc", manager: NPM, weight: pmScoreConfigFile},
		{file: ".yarnrc", manager: Yarn, weight: pmScoreConfigFile},
		{file: "pnpm-workspace.yaml", manager: PNPM, weight: pmScoreConfigFile},
		{file: "bunfig.toml", manager: BUN, weight: pmScoreConfigFile},
		{file: ".yarn", manager: Yarn, weight: pmScoreStoreDir},
		{file: ".pnpm-store", manager: PNPM, weight: pmScoreStoreDir},
		{file: "node_modules/.yarn", manager: Yarn, weight: pmScoreStoreDir},
	}
}

// packageManagerEnvVars maps an environment variable a manager's installer
// sets to that manager.
func packageManagerEnvVars() []struct {
	name    string
	manager PackageManager
} {
	return []struct {
		name    string
		manager PackageManager
	}{
		{name: "BUN_INSTALL", manager: BUN},
		{name: "PNPM_HOME", manager: PNPM},
		{name: "YARN_VERSION", manager: Yarn},
	}
}

// packageManagerLogger returns the logger DetectPackageManager reports to.
func packageManagerLogger() *shared.Logger {
	return shared.PackageLogger("cmd", "🚀 CMD")
}

func (pm PackageManager) String() string {
	return string(pm)
}

// DetectPackageManager scores lockfiles, config files, package.json mentions
// and installer env vars, and returns the highest-scoring manager. With no
// signal at all it looks for manager binaries in node_modules/.bin and
// finally defaults to npm.
func DetectPackageManager(projectPath string) (PackageManager, error) {
	logger := packageManagerLogger()
	logger.Debug("Detecting package manager in %s", projectPath)

	pkgPath := filepath.Join(projectPath, projectPackageJSONFileName)

	_, statErr := os.Stat(pkgPath)
	if os.IsNotExist(statErr) {
		logger.Error("No package.json found in %s", projectPath)

		return Unknown, errNotNodeProject
	}

	scores := make(map[PackageManager]int)
	addIndicatorFileScores(scores, projectPath, logger)

	// #nosec G304 -- pkgPath is projectPath/package.json.
	pkgJSON, readErr := os.ReadFile(pkgPath)
	if readErr == nil {
		addPackageJSONScores(scores, string(pkgJSON))
	}

	addEnvVarScores(scores)

	result, maxScore := highestScoringPackageManager(scores)
	if maxScore == 0 {
		logger.Debug("No clear package manager detected, checking binaries")

		return packageManagerFromBinaries(projectPath), nil
	}

	logger.Info("Detected package manager: %s", result)

	return result, nil
}

func addIndicatorFileScores(scores map[PackageManager]int, projectPath string, logger *shared.Logger) {
	for _, indicator := range packageManagerIndicators() {
		if pathExists(filepath.Join(projectPath, indicator.file)) {
			logger.Debug("Found indicator file: %s", indicator.file)

			scores[indicator.manager] += indicator.weight
		}
	}
}

// addPackageJSONScores votes for managers mentioned in package.json: any
// substring match scores a little, a quoted name (e.g. a "bun" key or
// value) scores more.
func addPackageJSONScores(scores map[PackageManager]int, content string) {
	for _, manager := range []PackageManager{BUN, PNPM, Yarn} {
		name := string(manager)
		if strings.Contains(content, name) {
			scores[manager] += pmScorePackageJSONWord
		}

		if strings.Contains(content, `"`+name+`"`) {
			scores[manager] += pmScorePackageJSONName
		}
	}
}

func addEnvVarScores(scores map[PackageManager]int) {
	for _, envVar := range packageManagerEnvVars() {
		if os.Getenv(envVar.name) != "" {
			scores[envVar.manager] += pmScoreEnvVar
		}
	}
}

// highestScoringPackageManager returns the manager with the strictly highest
// positive score; ties go to the manager earlier in packageManagerPriority.
// It returns ("", 0) when no manager scored.
func highestScoringPackageManager(scores map[PackageManager]int) (best PackageManager, maxScore int) {
	for _, manager := range packageManagerPriority() {
		if scores[manager] > maxScore {
			maxScore = scores[manager]
			best = manager
		}
	}

	return best, maxScore
}

// packageManagerFromBinaries picks a manager from node_modules/.bin, in the
// order bun, pnpm, yarn, defaulting to npm.
func packageManagerFromBinaries(projectPath string) PackageManager {
	for _, manager := range []PackageManager{BUN, PNPM, Yarn} {
		if pathExists(filepath.Join(projectPath, "node_modules", ".bin", string(manager))) {
			return manager
		}
	}

	return NPM
}
