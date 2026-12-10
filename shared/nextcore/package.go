package nextcore

import (
	"encoding/json"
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
	pmScoreLockfile   = 100
	pmScoreConfigFile = 40
	pmScoreStoreDir   = 30
	// pmScoreEnvVar only breaks ties: an installer variable describes the
	// machine, not the project, so it is added only to managers the project
	// already voted for and must stay below every project signal.
	pmScoreEnvVar = 1
	// pmScorePackageJSONWord is a manager named as a dependency or engine.
	pmScorePackageJSONWord = 20
	// pmScorePackageJSONName is the manager in the packageManager field.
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

// DetectPackageManager scores lockfiles, config files and the managers
// package.json names, breaks ties with installer env vars, and returns the
// highest-scoring manager. With no project signal at all it looks for manager
// binaries in node_modules/.bin and finally defaults to npm.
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

// packageJSONManagerFields is the part of package.json that names a package
// manager outright.
type packageJSONManagerFields struct {
	PackageManager  string            `json:"packageManager"`
	Engines         map[string]string `json:"engines"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
}

// addPackageJSONScores votes for managers package.json names exactly: the
// Corepack packageManager field ("pnpm@9.1.0") scores most, and a manager
// listed by its exact name in engines, dependencies or devDependencies scores
// a little. Substrings never count, so "@next/bundle-analyzer" or a
// "bunx" script is not a vote for bun. Unparseable JSON adds nothing.
func addPackageJSONScores(scores map[PackageManager]int, content string) {
	var pkg packageJSONManagerFields

	err := json.Unmarshal([]byte(content), &pkg)
	if err != nil {
		return
	}

	declared, _, _ := strings.Cut(strings.TrimSpace(pkg.PackageManager), "@")

	for _, manager := range []PackageManager{BUN, PNPM, Yarn, NPM} {
		name := string(manager)
		if declared == name {
			scores[manager] += pmScorePackageJSONName
		}

		if hasKey(pkg.Engines, name) || hasKey(pkg.Dependencies, name) || hasKey(pkg.DevDependencies, name) {
			scores[manager] += pmScorePackageJSONWord
		}
	}
}

// hasKey reports whether m has key.
func hasKey(m map[string]string, key string) bool {
	_, ok := m[key]

	return ok
}

// addEnvVarScores breaks ties with installer environment variables. It only
// adds to managers the project already scored, so a PNPM_HOME on the
// developer's machine never picks pnpm for a project that shows no sign of it.
func addEnvVarScores(scores map[PackageManager]int) {
	for _, envVar := range packageManagerEnvVars() {
		if os.Getenv(envVar.name) != "" && scores[envVar.manager] > 0 {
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
