package packaging

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// maxTopOffenders caps how many node_modules packages the report lists.
const maxTopOffenders = 10

const nodeModulesSegment = "node_modules/"

type SizeReport struct {
	TotalMB       float64
	NodeModulesMB float64
	ServerCodeMB  float64
	TopOffenders  []OffenderEntry
}

type OffenderEntry struct {
	Package string
	SizeMB  float64
}

func AuditStandaloneSize(standaloneDir string) (*SizeReport, error) {
	report := &SizeReport{TotalMB: 0, NodeModulesMB: 0, ServerCodeMB: 0, TopOffenders: nil}
	moduleSizes := map[string]int64{}

	err := filepath.Walk(standaloneDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() {
			return walkErr
		}

		rel, relErr := filepath.Rel(standaloneDir, path)
		if relErr != nil {
			return fmt.Errorf("relative path of %s: %w", path, relErr)
		}

		sizeMB := float64(info.Size()) / bytesPerMB
		report.TotalMB += sizeMB

		if !strings.Contains(rel, nodeModulesSegment) {
			report.ServerCodeMB += sizeMB

			return nil
		}

		report.NodeModulesMB += sizeMB

		if pkg, ok := nodeModulePackage(rel); ok {
			moduleSizes[pkg] += info.Size()
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("audit %s: %w", standaloneDir, err)
	}

	report.TopOffenders = topOffenders(moduleSizes)

	return report, nil
}

// nodeModulePackage returns the package name owning a path that contains
// node_modules/, including the scope for @scope/name packages.
func nodeModulePackage(rel string) (string, bool) {
	_, afterModules, found := strings.Cut(rel, nodeModulesSegment)
	if !found {
		return "", false
	}

	pkgParts := strings.Split(afterModules, string(os.PathSeparator))
	pkg := pkgParts[0]
	// Handle scoped packages.
	if strings.HasPrefix(pkg, "@") && len(pkgParts) > 1 {
		pkg = pkg + "/" + pkgParts[1]
	}

	return pkg, true
}

// topOffenders sorts packages by size, largest first, keeping at most
// maxTopOffenders.
func topOffenders(moduleSizes map[string]int64) []OffenderEntry {
	var offenders []OffenderEntry
	for pkg, size := range moduleSizes {
		offenders = append(offenders, OffenderEntry{
			Package: pkg,
			SizeMB:  float64(size) / bytesPerMB,
		})
	}

	slices.SortFunc(offenders, func(a, b OffenderEntry) int {
		return cmp.Compare(b.SizeMB, a.SizeMB)
	})

	if len(offenders) > maxTopOffenders {
		offenders = offenders[:maxTopOffenders]
	}

	return offenders
}
