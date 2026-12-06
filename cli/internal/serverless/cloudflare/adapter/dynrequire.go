package adapter

import (
	"fmt"
	"strings"
)

// patchDynamicRequires rewrites dynamic `require(expr)` calls, optional-chained
// `require?.(expr)` calls, and `await dynamicImportEsmDefault(...)` calls in
// Next.js server internals and Turbopack's server chunk runtime so they resolve
// synchronously against the build-time static chunk registry and Node built-in
// registry.
//
// Supported dynamic-loading patterns:
//   - `require(expr)` where `expr` is not a single static string literal
//   - `require?.(expr)` where `expr` is not a single static string literal
//   - `await dynamicImportEsmDefault(expr)`
//
// Preserved without modification:
//   - Static literal requires (`require("fs")`, `require('node:path')`, “require(`crypto`)“)
//   - Member calls (`obj.require(x)`) and declarations (`function require(id) {}`)
//   - Calls where `require` is shadowed by a parameter (`function f(require) { ... }`,
//     `(require) => ...`) or local binding (`const/let/var require = ...`, `catch (require)`)
//   - Any text inside strings, comments, template literal text, or regex literals
//     (including regexes after control-flow parens like `if (x) /require(a)/.test(y)`)
//
// Returns an error if an encountered `require(` call or template interpolation
// has unbalanced delimiters, so malformed inputs produce a build diagnostic
// instead of silently passing through.
func patchDynamicRequires(src string) (string, error) {
	var out strings.Builder
	out.Grow(len(src))

	changed, err := scanJS(src, &out, 0)
	if err != nil {
		return "", err
	}

	if !changed {
		return src, nil
	}

	return out.String(), nil
}

type jsTokKind uint8

const (
	tokStart jsTokKind = iota
	tokPunct
	tokDot
	tokClose
	tokControlClose // closing `)` of `if (...)`, `while (...)`, `for (...)`, `with (...)`.
	tokBlockClose   // closing `}` of a block.
	tokIdent
	tokValue
)

// scanJS copies src into out while applying dynamic-require rewrites.
// shadowDepth > 0 indicates `require` is already shadowed by an enclosing scope.
func scanJS(src string, out *strings.Builder, initialShadowCount int) (bool, error) {
	n := len(src)
	i := 0
	lastEmit := 0
	changed := false

	prevKind := tokStart
	prevWord := ""

	// Paren stack tracks whether each `(` belongs to a control-flow keyword
	// (`if`, `while`, `for`, `with`) so `if (x) /regex/` is lexed as a regex.
	var parenIsControl []bool

	// Lightweight lexical scope stack for detecting shadowed `require` bindings:
	//   - `function f(require) { ... }` / `function(require) { ... }`
	//   - `(require) => { ... }` / `require => ...`
	//   - `catch (require) { ... }`
	//   - `const/let/var require = ...`
	braceDepth := 0
	// Each entry records the braceDepth at which a `require` shadow expires.
	var shadowScopes []int
	if initialShadowCount > 0 {
		shadowScopes = append(shadowScopes, -1) // shadowed for entire slice.
	}

	pendingBlockShadow := false
	// Expression-body arrow `(require) => require(x)` without `{}`:.
	exprArrowShadow := false
	exprArrowParenDepth := 0

	isRequireShadowed := func() bool {
		return len(shadowScopes) > 0 || exprArrowShadow
	}

	for i < n {
		c := src[i]

		// Whitespace.
		if isJSWhitespace(c) {
			i++

			continue
		}

		// Line comment.
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' && src[i] != '\r' {
				i++
			}

			continue
		}

		// Block comment.
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && (src[i] != '*' || src[i+1] != '/') {
				i++
			}

			if i+1 < n {
				i += 2
			} else {
				i = n
			}

			continue
		}

		// String literals.
		if c == '\'' || c == '"' {
			i = skipQuotedString(src, i)
			prevKind = tokValue
			prevWord = ""

			continue
		}

		// Template literal (scan inside ${...} interpolations).
		if c == '`' {
			end, subChanged, err := scanTemplateLiteral(src, i, &lastEmit, out, len(shadowScopes))
			if err != nil {
				return false, err
			}

			if subChanged {
				changed = true
			}

			i = end
			prevKind = tokValue
			prevWord = ""

			continue
		}

		// Regex literal (only when `/` can start an expression).
		if c == '/' && canStartRegex(prevKind, prevWord) {
			i = skipRegexLiteral(src, i)
			prevKind = tokValue
			prevWord = ""

			continue
		}

		// Arrow `=>` operator (may start an expression-bodied arrow with shadowed `require`).
		if c == '=' && i+1 < n && src[i+1] == '>' {
			i += 2
			if pendingBlockShadow {
				next := skipTrivia(src, i)
				if next < n && src[next] != '{' {
					// Expression-bodied arrow: `(require) => require(x)`.
					pendingBlockShadow = false
					exprArrowShadow = true
					exprArrowParenDepth = len(parenIsControl)
				}
			}

			prevKind = tokPunct
			prevWord = ""

			continue
		}

		// Identifier / keyword.
		if isIdentStart(c) {
			start := i

			i++
			for i < n && isIdentPart(src[i]) {
				i++
			}

			word := src[start:i]

			// Check for `function ...(...require...)` or `catch (require)`.
			if (word == "function" || word == "catch") && prevKind != tokDot {
				next := skipTrivia(src, i)
				// Optional function name (and generator `*`).
				if word == "function" && next < n && src[next] == '*' {
					next = skipTrivia(src, next+1)
				}

				if word == "function" && next < n && isIdentStart(src[next]) {
					for next < n && isIdentPart(src[next]) {
						next++
					}

					next = skipTrivia(src, next)
				}

				if next < n && src[next] == '(' {
					closeP := findMatchingParen(src, next)
					if closeP > next && paramListDeclaresIdent(src[next+1:closeP], "require") {
						pendingBlockShadow = true
					}
				}
			}

			// Check for `const require`, `let require`, `var require`.
			if (word == "const" || word == "let" || word == "var") && prevKind != tokDot {
				next := skipTrivia(src, i)
				if next < n && isIdentStart(src[next]) {
					idEnd := next + 1
					for idEnd < n && isIdentPart(src[idEnd]) {
						idEnd++
					}

					if src[next:idEnd] == "require" {
						shadowScopes = append(shadowScopes, braceDepth)
					}
				}
			}

			// Single-param unparenthesized arrow: `require => ...`.
			if word == "require" && prevKind != tokDot {
				next := skipTrivia(src, i)
				if next+1 < n && src[next] == '=' && src[next+1] == '>' {
					pendingBlockShadow = true
					prevKind = tokIdent
					prevWord = word

					continue
				}
			}

			// Dynamic `require(expr)` or `require?.(expr)`.
			if word == "require" && !isRequireShadowed() && prevKind != tokDot && prevWord != "function" && prevWord != "class" {
				after := skipTrivia(src, i)
				if after+1 < n && src[after] == '?' && src[after+1] == '.' {
					after = skipTrivia(src, after+2)
				}

				if after < n && src[after] == '(' {
					closeParen := findMatchingParen(src, after)
					if closeParen < 0 {
						return false, fmt.Errorf("unbalanced '(' in require call at byte offset %d", start)
					}

					argSrc := src[after+1 : closeParen]
					if !isStaticStringArg(argSrc) && strings.TrimSpace(argSrc) != "" {
						out.WriteString(src[lastEmit:start])
						out.WriteString("__ndDynRequire(")

						var inner strings.Builder

						subChanged, err := scanJS(argSrc, &inner, len(shadowScopes))
						if err != nil {
							return false, err
						}

						if subChanged {
							out.WriteString(inner.String())
						} else {
							out.WriteString(argSrc)
						}

						out.WriteByte(')')

						changed = true
						i = closeParen + 1
						lastEmit = i
						prevKind = tokValue
						prevWord = ""

						continue
					}
				}
			}

			// `await dynamicImportEsmDefault(...)`.
			if word == "dynamicImportEsmDefault" && prevKind != tokDot && prevWord == "await" {
				openParen := skipTrivia(src, i)
				if openParen < n && src[openParen] == '(' {
					out.WriteString(src[lastEmit:start])
					out.WriteString("__ndDynImport")

					changed = true
					lastEmit = i
					prevKind = tokIdent
					prevWord = "__ndDynImport"

					continue
				}
			}

			prevKind = tokIdent
			prevWord = word

			continue
		}

		// Numbers.
		if c >= '0' && c <= '9' {
			i++
			for i < n && (isIdentPart(src[i]) || src[i] == '.') {
				i++
			}

			prevKind = tokValue
			prevWord = ""

			continue
		}

		// Punctuation & delimiter tracking.
		switch c {
		case '(':
			isCtrl := prevKind == tokIdent && isControlFlowKeyword(prevWord)
			parenIsControl = append(parenIsControl, isCtrl)
			// Check for parenthesized arrow params `(..., require, ...) =>`.
			if !isCtrl {
				if closeP := findMatchingParen(src, i); closeP > i {
					afterClose := skipTrivia(src, closeP+1)
					if afterClose+1 < n && src[afterClose] == '=' && src[afterClose+1] == '>' {
						if paramListDeclaresIdent(src[i+1:closeP], "require") {
							pendingBlockShadow = true
						}
					}
				}
			}

			prevKind = tokPunct
		case ')':
			if exprArrowShadow && len(parenIsControl) == exprArrowParenDepth {
				exprArrowShadow = false
			}

			if len(parenIsControl) > 0 {
				isCtrl := parenIsControl[len(parenIsControl)-1]
				parenIsControl = parenIsControl[:len(parenIsControl)-1]

				if isCtrl {
					prevKind = tokControlClose
				} else {
					prevKind = tokClose
				}
			} else {
				prevKind = tokClose
			}
		case '{':
			braceDepth++
			if pendingBlockShadow {
				shadowScopes = append(shadowScopes, braceDepth)
				pendingBlockShadow = false
			}

			prevKind = tokPunct
		case '}':
			if exprArrowShadow && len(parenIsControl) <= exprArrowParenDepth {
				exprArrowShadow = false
			}

			for len(shadowScopes) > 0 && shadowScopes[len(shadowScopes)-1] >= braceDepth {
				shadowScopes = shadowScopes[:len(shadowScopes)-1]
			}

			if braceDepth > 0 {
				braceDepth--
			}

			prevKind = tokBlockClose
		case ';', ',':
			if exprArrowShadow && len(parenIsControl) <= exprArrowParenDepth {
				exprArrowShadow = false
			}

			prevKind = tokPunct
		case '.':
			prevKind = tokDot
		case ']':
			prevKind = tokClose
		default:
			prevKind = tokPunct
		}

		prevWord = ""
		i++
	}

	if changed {
		out.WriteString(src[lastEmit:])
	}

	return changed, nil
}

func isControlFlowKeyword(word string) bool {
	switch word {
	case "if", "while", "for", "with":
		return true
	}

	return false
}

// paramListDeclaresIdent reports whether a parameter list slice (the text
// between `(` and `)`) binds an identifier with the given name (supports plain
// params, defaults like `require = fn`, rest `...require`, and destructuring).
func paramListDeclaresIdent(params, target string) bool {
	i := 0
	n := len(params)
	inDefault := false
	depth := 0

	for i < n {
		c := params[i]
		if isJSWhitespace(c) {
			i++

			continue
		}

		if c == '\'' || c == '"' {
			i = skipQuotedString(params, i)

			continue
		}

		if c == '(' || c == '[' || c == '{' {
			depth++
			i++

			continue
		}

		if c == ')' || c == ']' || c == '}' {
			if depth > 0 {
				depth--
			}

			i++

			continue
		}

		if c == '=' && depth == 0 {
			inDefault = true
			i++

			continue
		}

		if c == ',' && depth == 0 {
			inDefault = false
			i++

			continue
		}

		if isIdentStart(c) {
			start := i

			i++
			for i < n && isIdentPart(params[i]) {
				i++
			}

			if !inDefault && params[start:i] == target {
				return true
			}

			continue
		}

		i++
	}

	return false
}

func canStartRegex(prevKind jsTokKind, prevWord string) bool {
	switch prevKind {
	case tokStart, tokPunct, tokControlClose, tokBlockClose:
		return true
	case tokIdent:
		switch prevWord {
		case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "new", "yield", "await", "else", "do":
			return true
		}
	}

	return false
}

func isJSWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$' || c >= 0x80
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func skipTrivia(src string, i int) int {
	n := len(src)
	for i < n {
		c := src[i]
		if isJSWhitespace(c) {
			i++

			continue
		}

		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' && src[i] != '\r' {
				i++
			}

			continue
		}

		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && (src[i] != '*' || src[i+1] != '/') {
				i++
			}

			if i+1 < n {
				i += 2
			} else {
				i = n
			}

			continue
		}

		break
	}

	return i
}

func skipQuotedString(src string, start int) int {
	quote := src[start]
	i := start + 1

	n := len(src)
	for i < n {
		if src[i] == '\\' {
			i += 2

			continue
		}

		if src[i] == quote {
			return i + 1
		}

		if src[i] == '\n' || src[i] == '\r' {
			return i
		}

		i++
	}

	return n
}

func skipRegexLiteral(src string, start int) int {
	i := start + 1
	n := len(src)
	inClass := false

	for i < n {
		c := src[i]
		if c == '\\' {
			i += 2

			continue
		}

		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		} else if c == '/' && !inClass {
			i++
			for i < n && isIdentPart(src[i]) {
				i++
			}

			return i
		} else if c == '\n' || src[i] == '\r' {
			return i
		}

		i++
	}

	return n
}

// scanTemplateLiteral advances past a template literal starting at start (`).
// Any `${...}` interpolation expressions inside it are scanned for dynamic
// require rewrites while literal text is left untouched.
func scanTemplateLiteral(src string, start int, lastEmit *int, out *strings.Builder, shadowCount int) (int, bool, error) {
	i := start + 1
	n := len(src)
	changed := false

	for i < n {
		c := src[i]
		if c == '\\' {
			i += 2

			continue
		}

		if c == '`' {
			return i + 1, changed, nil
		}

		if c == '$' && i+1 < n && src[i+1] == '{' {
			exprStart := i + 2

			exprEnd := findMatchingBrace(src, i+1)
			if exprEnd < 0 {
				return n, false, fmt.Errorf("unbalanced '${' in template literal at byte offset %d", i)
			}

			exprSrc := src[exprStart:exprEnd]

			var rewritten strings.Builder

			subChanged, err := scanJS(exprSrc, &rewritten, shadowCount)
			if err != nil {
				return n, false, err
			}

			if subChanged {
				out.WriteString(src[*lastEmit:exprStart])
				out.WriteString(rewritten.String())

				*lastEmit = exprEnd
				changed = true
			}

			i = exprEnd + 1

			continue
		}

		i++
	}

	return n, changed, nil
}

func findMatchingParen(src string, openIdx int) int {
	return findMatchingDelim(src, openIdx, '(', ')')
}

func findMatchingBrace(src string, openIdx int) int {
	return findMatchingDelim(src, openIdx, '{', '}')
}

func findMatchingDelim(src string, openIdx int, openCh, closeCh byte) int {
	n := len(src)
	depth := 1
	i := openIdx + 1
	prevKind := tokPunct
	prevWord := ""

	for i < n && depth > 0 {
		c := src[i]
		if isJSWhitespace(c) {
			i++

			continue
		}

		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' && src[i] != '\r' {
				i++
			}

			continue
		}

		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && (src[i] != '*' || src[i+1] != '/') {
				i++
			}

			if i+1 < n {
				i += 2
			} else {
				i = n
			}

			continue
		}

		if c == '\'' || c == '"' {
			i = skipQuotedString(src, i)
			prevKind = tokValue
			prevWord = ""

			continue
		}

		if c == '`' {
			i = skipTemplateLiteral(src, i)
			prevKind = tokValue
			prevWord = ""

			continue
		}

		if c == '/' && canStartRegex(prevKind, prevWord) {
			i = skipRegexLiteral(src, i)
			prevKind = tokValue
			prevWord = ""

			continue
		}

		if isIdentStart(c) {
			start := i

			i++
			for i < n && isIdentPart(src[i]) {
				i++
			}

			prevKind = tokIdent
			prevWord = src[start:i]

			continue
		}

		if c == openCh {
			depth++
			prevKind = tokPunct
			prevWord = ""
			i++

			continue
		}

		if c == closeCh {
			depth--
			if depth == 0 {
				return i
			}

			prevKind = tokClose
			prevWord = ""
			i++

			continue
		}

		switch c {
		case '.':
			prevKind = tokDot
		case ')', ']', '}':
			prevKind = tokClose
		default:
			prevKind = tokPunct
		}

		prevWord = ""
		i++
	}

	return -1
}

func skipTemplateLiteral(src string, start int) int {
	i := start + 1

	n := len(src)
	for i < n {
		c := src[i]
		if c == '\\' {
			i += 2

			continue
		}

		if c == '`' {
			return i + 1
		}

		if c == '$' && i+1 < n && src[i+1] == '{' {
			end := findMatchingBrace(src, i+1)
			if end < 0 {
				return n
			}

			i = end + 1

			continue
		}

		i++
	}

	return n
}

// isStaticStringArg reports whether arg consists solely of a single static
// string literal (`"..."`, `'...'`, or a template literal without `${...}`),
// surrounded only by optional whitespace or comments.
func isStaticStringArg(arg string) bool {
	i := skipTrivia(arg, 0)
	if i >= len(arg) {
		return false
	}

	c := arg[i]

	var end int

	switch c {
	case '\'', '"':
		end = skipQuotedString(arg, i)
	case '`':
		// A template literal is static only if it contains no `${` interpolation.
		j := i + 1
		for j < len(arg) {
			if arg[j] == '\\' {
				j += 2

				continue
			}

			if arg[j] == '$' && j+1 < len(arg) && arg[j+1] == '{' {
				return false
			}

			if arg[j] == '`' {
				end = j + 1

				break
			}

			j++
		}

		if end == 0 {
			return false
		}
	default:
		return false
	}

	return skipTrivia(arg, end) == len(arg)
}
