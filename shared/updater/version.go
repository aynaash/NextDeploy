package updater

import "strings"

const decimalBase = 10

// isNewer reports whether candidate is a higher version than current.
func isNewer(candidate, current string) bool {
	return compareVersions(candidate, current) > 0
}

func stripV(v string) string {
	return strings.TrimPrefix(v, "v")
}

// compareVersions compares dotted versions numerically, ignoring a leading
// "v" and any "-prerelease" suffix. It returns 1, 0 or -1.
func compareVersions(v1, v2 string) int {
	v1Parts := splitVer(stripV(strings.Split(v1, "-")[0]))
	v2Parts := splitVer(stripV(strings.Split(v2, "-")[0]))

	for idx := 0; idx < len(v1Parts) || idx < len(v2Parts); idx++ {
		v1Val := partAt(v1Parts, idx)
		v2Val := partAt(v2Parts, idx)

		if v1Val > v2Val {
			return 1
		}

		if v1Val < v2Val {
			return -1
		}
	}

	return 0
}

// partAt returns parts[idx], or 0 past the end (so "1.2" == "1.2.0").
func partAt(parts []int, idx int) int {
	if idx < len(parts) {
		return parts[idx]
	}

	return 0
}

// splitVer parses the leading "1.2.3" of v into numbers, stopping at the
// first character that is neither a digit nor a dot.
func splitVer(v string) []int {
	parts := []int{}
	cur := 0
	hasDigit := false

	for _, char := range v {
		switch {
		case char == '.':
			parts = append(parts, cur)
			cur = 0
			hasDigit = false
		case char >= '0' && char <= '9':
			cur = cur*decimalBase + int(char-'0')
			hasDigit = true
		default:
			if hasDigit {
				parts = append(parts, cur)
			}

			return parts
		}
	}

	if hasDigit {
		parts = append(parts, cur)
	}

	return parts
}
