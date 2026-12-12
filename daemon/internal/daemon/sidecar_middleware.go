package daemon

import (
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func (s *SidecarHandler) middlewareMayMatch(req *http.Request, requestPath string) bool {
	if !s.hasMiddleware {
		return false
	}

	if s.meta.Middleware == nil || len(s.meta.Middleware.Matchers) == 0 {
		return true
	}

	matchers := s.meta.Middleware.Matchers
	for i := range matchers {
		route := &matchers[i]

		matches, known := middlewarePathMatches(route.Pathname, route.Pattern, requestPath)
		if !known {
			return true
		}

		if !matches {
			continue
		}

		conditionsMatch, supported := middlewareRouteConditionsMatch(route, req)
		if !supported || conditionsMatch {
			return true
		}
	}

	return false
}

// middlewareRouteConditionsMatch evaluates a matcher's has/missing conditions
// against req. supported is false when any condition cannot be evaluated, in
// which case the caller must assume the middleware runs.
func middlewareRouteConditionsMatch(
	route *nextcore.MiddlewareRoute, req *http.Request,
) (matched, supported bool) {
	matched = true

	for _, condition := range route.Has {
		present, known := middlewareConditionMatches(condition, req)
		if !known {
			return false, false
		}

		matched = matched && present
	}

	for _, condition := range route.Missing {
		present, known := middlewareConditionMatches(condition, req)
		if !known {
			return false, false
		}

		matched = matched && !present
	}

	return matched, true
}

func middlewarePathMatches(pathname, pattern, requestPath string) (matches, known bool) {
	if pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return true, false
		}

		return re.MatchString(requestPath), true
	}

	if pathname == "" {
		return true, false
	}

	if lookaheadMatches, lookaheadKnown := nextNegativeLookaheadMatches(pathname, requestPath); lookaheadKnown {
		return lookaheadMatches, true
	}

	expr := regexp.QuoteMeta(pathname)
	param := regexp.MustCompile(`:[^/\\]+(?:\\[?*+])?`)
	expr = param.ReplaceAllStringFunc(expr, func(token string) string {
		token = strings.ReplaceAll(token, `\`, "")
		switch {
		case strings.HasSuffix(token, "*"):
			return `[^/]+(?:/.*)?`
		case strings.HasSuffix(token, "+"):
			return `[^/]+(?:/[^/]+)*`
		case strings.HasSuffix(token, "?"):
			return `[^/]*`
		default:
			return `[^/]+`
		}
	})
	expr = strings.ReplaceAll(expr, `\*\*`, `.*`)
	expr = strings.ReplaceAll(expr, `\*`, `[^/]*`)

	re, err := regexp.Compile("^" + expr + "$")
	if err != nil {
		return true, false
	}

	return re.MatchString(requestPath), true
}

func nextNegativeLookaheadMatches(pathname, requestPath string) (matches, known bool) {
	const (
		prefix = "/((?!"
		suffix = ").*)"
	)
	if !strings.HasPrefix(pathname, prefix) || !strings.HasSuffix(pathname, suffix) {
		return false, false
	}

	expression := strings.TrimSuffix(strings.TrimPrefix(pathname, prefix), suffix)

	alternatives, balanced := splitRegexAlternatives(expression)
	if !balanced || len(alternatives) == 0 {
		return true, false
	}

	path := strings.TrimPrefix(requestPath, "/")

	for _, alternative := range alternatives {
		exclusion, err := regexp.Compile("^(?:" + alternative + ")")
		if err != nil {
			return true, false
		}

		if exclusion.MatchString(path) {
			return false, true
		}
	}

	return true, true
}

// splitRegexAlternatives splits expression on its top-level "|" bars. ok is
// false when the expression is unbalanced or has an empty alternative.
func splitRegexAlternatives(expression string) (alternatives []string, ok bool) {
	var (
		scanner regexAlternativeScanner
		start   int
	)

	for index, char := range expression {
		if scanner.isTopLevelBar(char) {
			alternatives = append(alternatives, expression[start:index])
			start = index + 1
		}
	}

	if !scanner.balanced() {
		return nil, false
	}

	alternatives = append(alternatives, expression[start:])
	if slices.Contains(alternatives, "") {
		return nil, false
	}

	return alternatives, true
}

// regexAlternativeScanner tracks escapes, character classes and groups while
// walking a regular expression one rune at a time.
type regexAlternativeScanner struct {
	groupDepth int
	classDepth int
	escaped    bool
}

// isTopLevelBar advances over char and reports whether it is a "|" outside
// every group and character class.
func (scanner *regexAlternativeScanner) isTopLevelBar(char rune) bool {
	if scanner.escaped {
		scanner.escaped = false

		return false
	}

	if char == '\\' {
		scanner.escaped = true

		return false
	}

	if scanner.consumedByClass(char) {
		return false
	}

	return scanner.trackGroup(char)
}

// consumedByClass updates class depth and reports whether char is part of a
// character class (and so cannot open a group or split alternatives).
func (scanner *regexAlternativeScanner) consumedByClass(char rune) bool {
	switch {
	case char == '[':
		scanner.classDepth++

		return true
	case char == ']' && scanner.classDepth > 0:
		scanner.classDepth--

		return true
	default:
		return scanner.classDepth > 0
	}
}

// trackGroup updates group depth and reports whether char is a top-level bar.
func (scanner *regexAlternativeScanner) trackGroup(char rune) bool {
	switch {
	case char == '(':
		scanner.groupDepth++
	case char == ')' && scanner.groupDepth > 0:
		scanner.groupDepth--
	case char == '|':
		return scanner.groupDepth == 0
	default:
	}

	return false
}

// balanced reports whether every escape, class and group was closed.
func (scanner *regexAlternativeScanner) balanced() bool {
	return !scanner.escaped && scanner.classDepth == 0 && scanner.groupDepth == 0
}

func middlewareConditionMatches(
	condition nextcore.MiddlewareCondition, req *http.Request,
) (matched, supported bool) {
	var value string

	switch strings.ToLower(condition.Type) {
	case routeConditionHeader:
		value = req.Header.Get(condition.Key)
	case "cookie":
		cookie, err := req.Cookie(condition.Key)
		if err != nil {
			return false, true
		}

		value = cookie.Value
	case "query":
		value = req.URL.Query().Get(condition.Key)
	case "host":
		value = req.Host
	default:
		return false, false
	}

	if condition.Value == "" {
		return value != "", true
	}

	re, err := regexp.Compile(condition.Value)
	if err == nil {
		return re.MatchString(value), true
	}

	return false, false
}
