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

// middlewareConditionMatches is Next's matchHas for one has/missing item
// (shared/lib/router/utils/prepare-destination.ts): no match for an empty
// value, and the pattern anchored as new RegExp('^' + value + '$'), with no
// group, exactly as JS builds it.
func middlewareConditionMatches(
	condition nextcore.MiddlewareCondition, req *http.Request,
) (matched, supported bool) {
	value, supported := middlewareConditionValue(condition, req)
	if !supported {
		return false, false
	}

	if value == "" {
		return false, true
	}

	if condition.Value == "" {
		return true, true
	}

	re, err := regexp.Compile("^" + condition.Value + "$")
	if err == nil {
		return re.MatchString(value), true
	}

	return false, false
}

// middlewareConditionValue is the value matchHas reads for condition's type,
// "" when absent. supported is false for a type it does not know.
func middlewareConditionValue(
	condition nextcore.MiddlewareCondition, req *http.Request,
) (value string, supported bool) {
	switch strings.ToLower(condition.Type) {
	case routeConditionHeader:
		// Node joins a repeated header with ", ".
		return strings.Join(req.Header.Values(condition.Key), ", "), true
	case "cookie":
		cookie, err := req.Cookie(condition.Key)
		if err != nil {
			return "", true
		}

		return cookie.Value, true
	case "query":
		// A repeated parameter is an array; matchHas tests its last item.
		values := req.URL.Query()[condition.Key]
		if len(values) == 0 {
			return "", true
		}

		return values[len(values)-1], true
	case "host":
		// The hostname: the Host header without its port, lowercased.
		host, _, _ := strings.Cut(req.Host, ":")

		return strings.ToLower(host), true
	default:
		return "", false
	}
}
