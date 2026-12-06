package adapter

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors for malformed JavaScript the dynamic-require rewriter
// refuses to pass through. Callers match them with errors.Is; the wrapped
// message keeps the byte offset of the offending delimiter.
var (
	errUnbalancedRequireParen  = errors.New("unbalanced '('")
	errUnbalancedInterpolation = errors.New("unbalanced '${'")
)

// JavaScript identifiers and keywords the scanner reacts to.
const (
	jsRequire             = "require"
	jsFunction            = "function"
	jsCatch               = "catch"
	jsClass               = "class"
	jsAwait               = "await"
	jsDynImportEsmDefault = "dynamicImportEsmDefault"

	dynRequireCall   = "__ndDynRequire("
	dynImportCallee  = "__ndDynImport"
	optionalChainLen = len("?.")
	interpolationLen = len("${")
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

// jsScanner is the state of one scanJS pass over a slice of JavaScript.
//
// It tracks just enough lexical context to tell code from strings, comments,
// regex literals and template text, and to know whether `require` is
// shadowed by an enclosing binding:
//   - `function f(require) { ... }` / `function(require) { ... }`
//   - `(require) => { ... }` / `require => ...`
//   - `catch (require) { ... }`
//   - `const/let/var require = ...`
type jsScanner struct {
	src      string
	out      *strings.Builder
	pos      int
	lastEmit int
	changed  bool

	prevKind jsTokKind
	prevWord string

	// parenIsControl records, per open `(`, whether it belongs to a
	// control-flow keyword (`if`, `while`, `for`, `with`) so `if (x) /regex/`
	// is lexed as a regex.
	parenIsControl []bool

	braceDepth int
	// shadowScopes records the braceDepth at which each `require` shadow
	// expires; -1 means shadowed for the entire slice.
	shadowScopes []int

	pendingBlockShadow bool
	// exprArrowShadow covers an expression-body arrow `(require) => require(x)`
	// without `{}`; it ends when the enclosing paren depth closes.
	exprArrowShadow     bool
	exprArrowParenDepth int
}

func newJSScanner(src string, out *strings.Builder, initialShadowCount int) *jsScanner {
	scanner := &jsScanner{
		src:                 src,
		out:                 out,
		pos:                 0,
		lastEmit:            0,
		changed:             false,
		prevKind:            tokStart,
		prevWord:            "",
		parenIsControl:      nil,
		braceDepth:          0,
		shadowScopes:        nil,
		pendingBlockShadow:  false,
		exprArrowShadow:     false,
		exprArrowParenDepth: 0,
	}
	if initialShadowCount > 0 {
		scanner.shadowScopes = append(scanner.shadowScopes, -1)
	}

	return scanner
}

// scanJS copies src into out while applying dynamic-require rewrites.
// initialShadowCount > 0 indicates `require` is already shadowed by an
// enclosing scope.
func scanJS(src string, out *strings.Builder, initialShadowCount int) (bool, error) {
	scanner := newJSScanner(src, out, initialShadowCount)

	for scanner.pos < len(src) {
		err := scanner.step()
		if err != nil {
			return false, err
		}
	}

	if scanner.changed {
		out.WriteString(src[scanner.lastEmit:])
	}

	return scanner.changed, nil
}

// step consumes one token (or one piece of trivia) at the current position.
func (s *jsScanner) step() error {
	cur := s.src[s.pos]

	if isJSWhitespace(cur) {
		s.pos++

		return nil
	}

	next, isComment := skipComment(s.src, s.pos)
	if isComment {
		s.pos = next

		return nil
	}

	return s.scanToken(cur)
}

// scanToken consumes the literal, identifier or punctuation starting with cur.
func (s *jsScanner) scanToken(cur byte) error {
	switch {
	case cur == '\'' || cur == '"':
		s.pos = skipQuotedString(s.src, s.pos)
		s.setPrev(tokValue, "")
	case cur == '`':
		return s.scanTemplate()
	case cur == '/' && canStartRegex(s.prevKind, s.prevWord):
		s.pos = skipRegexLiteral(s.src, s.pos)
		s.setPrev(tokValue, "")
	case isArrowAt(s.src, s.pos):
		s.scanArrow()
	case isIdentStart(cur):
		return s.scanIdent()
	case isASCIIDigit(cur):
		s.pos = skipNumber(s.src, s.pos)
		s.setPrev(tokValue, "")
	default:
		s.scanPunct(cur)
	}

	return nil
}

func (s *jsScanner) setPrev(kind jsTokKind, word string) {
	s.prevKind = kind
	s.prevWord = word
}

func (s *jsScanner) isRequireShadowed() bool {
	return len(s.shadowScopes) > 0 || s.exprArrowShadow
}

// scanTemplate scans a template literal, rewriting inside `${...}`.
func (s *jsScanner) scanTemplate() error {
	end, subChanged, err := scanTemplateLiteral(s.src, s.pos, &s.lastEmit, s.out, len(s.shadowScopes))
	if err != nil {
		return err
	}

	if subChanged {
		s.changed = true
	}

	s.pos = end
	s.setPrev(tokValue, "")

	return nil
}

// scanArrow consumes `=>`. An arrow that follows a parameter list binding
// `require` and has an expression body shadows `require` until that
// expression ends.
func (s *jsScanner) scanArrow() {
	s.pos += len("=>")

	if s.pendingBlockShadow {
		next := skipTrivia(s.src, s.pos)
		if next < len(s.src) && s.src[next] != '{' {
			s.pendingBlockShadow = false
			s.exprArrowShadow = true
			s.exprArrowParenDepth = len(s.parenIsControl)
		}
	}

	s.setPrev(tokPunct, "")
}

// scanIdent consumes an identifier or keyword and applies the rewrites and
// shadow tracking that depend on it. Nothing applies after a `.` (member
// access such as `obj.require(x)`).
func (s *jsScanner) scanIdent() error {
	start := s.pos
	s.pos = identEnd(s.src, s.pos+1)
	word := s.src[start:s.pos]

	if s.prevKind != tokDot {
		handled, err := s.handleKeyword(word, start)
		if err != nil || handled {
			return err
		}
	}

	s.setPrev(tokIdent, word)

	return nil
}

// handleKeyword reacts to the identifiers the scanner cares about. It reports
// handled=true when it already consumed input and set the previous token.
func (s *jsScanner) handleKeyword(word string, start int) (bool, error) {
	switch word {
	case jsFunction, jsCatch:
		s.noteParamShadow(word)
	case "const", "let", "var":
		s.noteDeclShadow()
	case jsRequire:
		return s.handleRequire(start)
	case jsDynImportEsmDefault:
		return s.rewriteDynImport(start), nil
	default:
	}

	return false, nil
}

// noteParamShadow marks the next block as shadowing `require` when a
// `function ...(...)` or `catch (...)` parameter list binds it.
func (s *jsScanner) noteParamShadow(word string) {
	next := skipTrivia(s.src, s.pos)
	if word == jsFunction {
		next = skipFunctionName(s.src, next)
	}

	if next >= len(s.src) || s.src[next] != '(' {
		return
	}

	closeParen := findMatchingParen(s.src, next)
	if closeParen > next && paramListDeclaresRequire(s.src[next+1:closeParen]) {
		s.pendingBlockShadow = true
	}
}

// noteDeclShadow records `const require` / `let require` / `var require` as a
// shadow lasting until the enclosing block closes.
func (s *jsScanner) noteDeclShadow() {
	next := skipTrivia(s.src, s.pos)
	if next >= len(s.src) || !isIdentStart(s.src[next]) {
		return
	}

	if s.src[next:identEnd(s.src, next+1)] == jsRequire {
		s.shadowScopes = append(s.shadowScopes, s.braceDepth)
	}
}

// handleRequire processes a bare `require` identifier: either the single
// parameter of an unparenthesized arrow (`require => ...`) or a candidate
// dynamic call.
func (s *jsScanner) handleRequire(start int) (bool, error) {
	if isArrowAt(s.src, skipTrivia(s.src, s.pos)) {
		s.pendingBlockShadow = true

		return false, nil
	}

	if s.isRequireShadowed() || s.prevWord == jsFunction || s.prevWord == jsClass {
		return false, nil
	}

	return s.rewriteRequireCall(start)
}

// rewriteRequireCall rewrites `require(expr)` / `require?.(expr)` to
// `__ndDynRequire(expr)` when expr is not a single static string literal.
func (s *jsScanner) rewriteRequireCall(start int) (bool, error) {
	after := skipTrivia(s.src, s.pos)
	if strings.HasPrefix(s.src[after:], "?.") {
		after = skipTrivia(s.src, after+optionalChainLen)
	}

	if after >= len(s.src) || s.src[after] != '(' {
		return false, nil
	}

	closeParen := findMatchingParen(s.src, after)
	if closeParen < 0 {
		return false, fmt.Errorf("%w in require call at byte offset %d", errUnbalancedRequireParen, start)
	}

	argSrc := s.src[after+1 : closeParen]
	if isStaticStringArg(argSrc) || strings.TrimSpace(argSrc) == "" {
		return false, nil
	}

	s.out.WriteString(s.src[s.lastEmit:start])
	s.out.WriteString(dynRequireCall)

	var inner strings.Builder

	subChanged, err := scanJS(argSrc, &inner, len(s.shadowScopes))
	if err != nil {
		return false, err
	}

	if subChanged {
		s.out.WriteString(inner.String())
	} else {
		s.out.WriteString(argSrc)
	}

	s.out.WriteByte(')')

	s.changed = true
	s.pos = closeParen + 1
	s.lastEmit = s.pos
	s.setPrev(tokValue, "")

	return true, nil
}

// rewriteDynImport rewrites the callee of `await dynamicImportEsmDefault(...)`
// to `__ndDynImport`.
func (s *jsScanner) rewriteDynImport(start int) bool {
	if s.prevWord != jsAwait {
		return false
	}

	openParen := skipTrivia(s.src, s.pos)
	if openParen >= len(s.src) || s.src[openParen] != '(' {
		return false
	}

	s.out.WriteString(s.src[s.lastEmit:start])
	s.out.WriteString(dynImportCallee)

	s.changed = true
	s.lastEmit = s.pos
	s.setPrev(tokIdent, dynImportCallee)

	return true
}

// scanPunct tracks delimiters and other punctuation.
func (s *jsScanner) scanPunct(cur byte) {
	switch cur {
	case '(':
		s.openParen()
	case ')':
		s.closeParen()
	case '{':
		s.openBrace()
	case '}':
		s.closeBrace()
	case ';', ',':
		s.endExprArrowShadow()
		s.prevKind = tokPunct
	case '.':
		s.prevKind = tokDot
	case ']':
		s.prevKind = tokClose
	default:
		s.prevKind = tokPunct
	}

	s.prevWord = ""
	s.pos++
}

func (s *jsScanner) openParen() {
	isCtrl := s.prevKind == tokIdent && isControlFlowKeyword(s.prevWord)
	s.parenIsControl = append(s.parenIsControl, isCtrl)

	if !isCtrl && s.parenOpensRequireArrowParams() {
		s.pendingBlockShadow = true
	}

	s.prevKind = tokPunct
}

// parenOpensRequireArrowParams reports whether the `(` at the current
// position starts arrow parameters that bind `require`: `(..., require) =>`.
func (s *jsScanner) parenOpensRequireArrowParams() bool {
	closeParen := findMatchingParen(s.src, s.pos)
	if closeParen <= s.pos {
		return false
	}

	return isArrowAt(s.src, skipTrivia(s.src, closeParen+1)) &&
		paramListDeclaresRequire(s.src[s.pos+1:closeParen])
}

func (s *jsScanner) closeParen() {
	if s.exprArrowShadow && len(s.parenIsControl) == s.exprArrowParenDepth {
		s.exprArrowShadow = false
	}

	s.prevKind = tokClose

	last := len(s.parenIsControl) - 1
	if last < 0 {
		return
	}

	if s.parenIsControl[last] {
		s.prevKind = tokControlClose
	}

	s.parenIsControl = s.parenIsControl[:last]
}

func (s *jsScanner) openBrace() {
	s.braceDepth++
	if s.pendingBlockShadow {
		s.shadowScopes = append(s.shadowScopes, s.braceDepth)
		s.pendingBlockShadow = false
	}

	s.prevKind = tokPunct
}

func (s *jsScanner) closeBrace() {
	s.endExprArrowShadow()

	for len(s.shadowScopes) > 0 && s.shadowScopes[len(s.shadowScopes)-1] >= s.braceDepth {
		s.shadowScopes = s.shadowScopes[:len(s.shadowScopes)-1]
	}

	if s.braceDepth > 0 {
		s.braceDepth--
	}

	s.prevKind = tokBlockClose
}

func (s *jsScanner) endExprArrowShadow() {
	if s.exprArrowShadow && len(s.parenIsControl) <= s.exprArrowParenDepth {
		s.exprArrowShadow = false
	}
}

func isControlFlowKeyword(word string) bool {
	switch word {
	case "if", "while", "for", "with":
		return true
	default:
		return false
	}
}

// paramList tracks nesting and default-value context while scanning a
// parameter list.
type paramList struct {
	depth     int
	inDefault bool
}

func (p *paramList) punct(cur byte) {
	switch cur {
	case '(', '[', '{':
		p.depth++
	case ')', ']', '}':
		if p.depth > 0 {
			p.depth--
		}
	case '=':
		if p.depth == 0 {
			p.inDefault = true
		}
	case ',':
		if p.depth == 0 {
			p.inDefault = false
		}
	default:
	}
}

// paramListDeclaresRequire reports whether a parameter list slice (the text
// between `(` and `)`) binds `require` (supports plain
// params, defaults like `require = fn`, rest `...require`, and destructuring).
func paramListDeclaresRequire(params string) bool {
	state := paramList{depth: 0, inDefault: false}

	for pos := 0; pos < len(params); {
		cur := params[pos]

		switch {
		case cur == '\'' || cur == '"':
			pos = skipQuotedString(params, pos)
		case isIdentStart(cur):
			end := identEnd(params, pos+1)
			if !state.inDefault && params[pos:end] == jsRequire {
				return true
			}

			pos = end
		default:
			state.punct(cur)

			pos++
		}
	}

	return false
}

func canStartRegex(prevKind jsTokKind, prevWord string) bool {
	if prevKind == tokIdent {
		return isRegexPrefixKeyword(prevWord)
	}

	return prevKind == tokStart || prevKind == tokPunct || prevKind == tokControlClose || prevKind == tokBlockClose
}

// isRegexPrefixKeyword reports whether a `/` after this keyword starts a
// regex literal rather than a division.
func isRegexPrefixKeyword(word string) bool {
	switch word {
	case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "new", "yield", jsAwait, "else", "do":
		return true
	default:
		return false
	}
}

func isJSWhitespace(cur byte) bool {
	return cur == ' ' || cur == '\t' || cur == '\n' || cur == '\r' || cur == '\f' || cur == '\v'
}

func isASCIIDigit(cur byte) bool {
	return cur >= '0' && cur <= '9'
}

func isIdentStart(cur byte) bool {
	return (cur >= 'a' && cur <= 'z') || (cur >= 'A' && cur <= 'Z') || cur == '_' || cur == '$' || cur >= 0x80
}

func isIdentPart(cur byte) bool {
	return isIdentStart(cur) || isASCIIDigit(cur)
}

// isArrowAt reports whether src has `=>` at pos.
func isArrowAt(src string, pos int) bool {
	return pos+1 < len(src) && src[pos] == '=' && src[pos+1] == '>'
}

// identEnd returns the index just past the identifier characters starting
// at pos.
func identEnd(src string, pos int) int {
	for pos < len(src) && isIdentPart(src[pos]) {
		pos++
	}

	return pos
}

// skipNumber returns the index just past a numeric literal starting at pos.
func skipNumber(src string, pos int) int {
	pos++
	for pos < len(src) && (isIdentPart(src[pos]) || src[pos] == '.') {
		pos++
	}

	return pos
}

// skipFunctionName skips an optional generator `*` and function name after
// the `function` keyword, returning the position of what follows.
func skipFunctionName(src string, pos int) int {
	if pos < len(src) && src[pos] == '*' {
		pos = skipTrivia(src, pos+1)
	}

	if pos < len(src) && isIdentStart(src[pos]) {
		pos = skipTrivia(src, identEnd(src, pos))
	}

	return pos
}

// skipComment returns the index just past a `//` or `/*` comment starting at
// pos, and whether there was one.
func skipComment(src string, pos int) (next int, ok bool) {
	if pos+1 >= len(src) || src[pos] != '/' {
		return pos, false
	}

	switch src[pos+1] {
	case '/':
		return skipLineComment(src, pos+len("//")), true
	case '*':
		return skipBlockComment(src, pos+len("/*")), true
	default:
		return pos, false
	}
}

func skipLineComment(src string, pos int) int {
	for pos < len(src) && src[pos] != '\n' && src[pos] != '\r' {
		pos++
	}

	return pos
}

func skipBlockComment(src string, pos int) int {
	end := strings.Index(src[pos:], "*/")
	if end < 0 {
		return len(src)
	}

	return pos + end + len("*/")
}

func skipTrivia(src string, pos int) int {
	for pos < len(src) {
		if isJSWhitespace(src[pos]) {
			pos++

			continue
		}

		next, isComment := skipComment(src, pos)
		if !isComment {
			break
		}

		pos = next
	}

	return pos
}

func skipQuotedString(src string, start int) int {
	quote := src[start]

	for pos := start + 1; pos < len(src); pos++ {
		switch src[pos] {
		case '\\':
			pos++
		case quote:
			return pos + 1
		case '\n', '\r':
			return pos
		default:
		}
	}

	return len(src)
}

func skipRegexLiteral(src string, start int) int {
	inClass := false

	for pos := start + 1; pos < len(src); pos++ {
		switch cur := src[pos]; {
		case cur == '\\':
			pos++
		case cur == '[':
			inClass = true
		case cur == ']':
			inClass = false
		case cur == '/' && !inClass:
			return identEnd(src, pos+1)
		case cur == '\n' || cur == '\r':
			return pos
		default:
		}
	}

	return len(src)
}

// scanTemplateLiteral advances past a template literal starting at start (`).
// Any `${...}` interpolation expressions inside it are scanned for dynamic
// require rewrites while literal text is left untouched.
func scanTemplateLiteral(
	src string, start int, lastEmit *int, out *strings.Builder, shadowCount int,
) (end int, changed bool, err error) {
	pos := start + 1

	for pos < len(src) {
		switch {
		case src[pos] == '\\':
			pos += len(`\x`)
		case src[pos] == '`':
			return pos + 1, changed, nil
		case strings.HasPrefix(src[pos:], "${"):
			next, subChanged, interpErr := scanInterpolation(src, pos, lastEmit, out, shadowCount)
			if interpErr != nil {
				return len(src), false, interpErr
			}

			changed = changed || subChanged
			pos = next
		default:
			pos++
		}
	}

	return len(src), changed, nil
}

// scanInterpolation rewrites the expression of a `${...}` starting at dollar
// and returns the index just past its closing `}`.
func scanInterpolation(
	src string, dollar int, lastEmit *int, out *strings.Builder, shadowCount int,
) (next int, changed bool, err error) {
	exprStart := dollar + interpolationLen

	exprEnd := findMatchingBrace(src, dollar+1)
	if exprEnd < 0 {
		return 0, false, fmt.Errorf("%w in template literal at byte offset %d", errUnbalancedInterpolation, dollar)
	}

	var rewritten strings.Builder

	subChanged, err := scanJS(src[exprStart:exprEnd], &rewritten, shadowCount)
	if err != nil {
		return 0, false, err
	}

	if subChanged {
		out.WriteString(src[*lastEmit:exprStart])
		out.WriteString(rewritten.String())

		*lastEmit = exprEnd
	}

	return exprEnd + 1, subChanged, nil
}

func findMatchingParen(src string, openIdx int) int {
	return findMatchingDelim(src, openIdx, '(', ')')
}

func findMatchingBrace(src string, openIdx int) int {
	return findMatchingDelim(src, openIdx, '{', '}')
}

// delimLexer skips over the tokens that can hide delimiters (strings,
// templates, regexes, comments) while looking for a matching delimiter.
type delimLexer struct {
	src      string
	prevKind jsTokKind
	prevWord string
}

// skipOpaque skips whitespace, comments, literals and identifiers at pos.
// It reports ok=false when the byte at pos is punctuation.
func (lx *delimLexer) skipOpaque(pos int) (next int, ok bool) {
	cur := lx.src[pos]

	if isJSWhitespace(cur) {
		return pos + 1, true
	}

	next, isComment := skipComment(lx.src, pos)
	if isComment {
		return next, true
	}

	switch {
	case cur == '\'' || cur == '"':
		lx.prevKind, lx.prevWord = tokValue, ""

		return skipQuotedString(lx.src, pos), true
	case cur == '`':
		lx.prevKind, lx.prevWord = tokValue, ""

		return skipTemplateLiteral(lx.src, pos), true
	case cur == '/' && canStartRegex(lx.prevKind, lx.prevWord):
		lx.prevKind, lx.prevWord = tokValue, ""

		return skipRegexLiteral(lx.src, pos), true
	case isIdentStart(cur):
		end := identEnd(lx.src, pos+1)
		lx.prevKind, lx.prevWord = tokIdent, lx.src[pos:end]

		return end, true
	default:
		return pos, false
	}
}

func findMatchingDelim(src string, openIdx int, openCh, closeCh byte) int {
	lexer := delimLexer{src: src, prevKind: tokPunct, prevWord: ""}
	depth := 1

	for pos := openIdx + 1; pos < len(src); {
		next, skipped := lexer.skipOpaque(pos)
		if skipped {
			pos = next

			continue
		}

		switch cur := src[pos]; cur {
		case openCh:
			depth++
			lexer.prevKind = tokPunct
		case closeCh:
			depth--
			if depth == 0 {
				return pos
			}

			lexer.prevKind = tokClose
		default:
			lexer.prevKind = punctKind(cur)
		}

		lexer.prevWord = ""
		pos++
	}

	return -1
}

// punctKind classifies punctuation for regex-vs-division decisions while
// matching delimiters.
func punctKind(cur byte) jsTokKind {
	switch cur {
	case '.':
		return tokDot
	case ')', ']', '}':
		return tokClose
	default:
		return tokPunct
	}
}

func skipTemplateLiteral(src string, start int) int {
	pos := start + 1

	for pos < len(src) {
		switch {
		case src[pos] == '\\':
			pos += len(`\x`)
		case src[pos] == '`':
			return pos + 1
		case strings.HasPrefix(src[pos:], "${"):
			end := findMatchingBrace(src, pos+1)
			if end < 0 {
				return len(src)
			}

			pos = end + 1
		default:
			pos++
		}
	}

	return len(src)
}

// isStaticStringArg reports whether arg consists solely of a single static
// string literal (`"..."`, `'...'`, or a template literal without `${...}`),
// surrounded only by optional whitespace or comments.
func isStaticStringArg(arg string) bool {
	pos := skipTrivia(arg, 0)
	if pos >= len(arg) {
		return false
	}

	var end int

	switch arg[pos] {
	case '\'', '"':
		end = skipQuotedString(arg, pos)
	case '`':
		end = staticTemplateEnd(arg, pos)
		if end == 0 {
			return false
		}
	default:
		return false
	}

	return skipTrivia(arg, end) == len(arg)
}

// staticTemplateEnd returns the index just past a template literal starting
// at start, or 0 when it has a `${` interpolation or is unterminated.
func staticTemplateEnd(arg string, start int) int {
	for pos := start + 1; pos < len(arg); pos++ {
		switch {
		case arg[pos] == '\\':
			pos++
		case strings.HasPrefix(arg[pos:], "${"):
			return 0
		case arg[pos] == '`':
			return pos + 1
		default:
		}
	}

	return 0
}
