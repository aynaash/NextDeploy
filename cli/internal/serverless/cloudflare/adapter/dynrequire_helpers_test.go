package adapter

import (
	"errors"
	"strings"
	"testing"
)

func TestPatchDynamicRequires_SentinelErrors(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    error
		wantMsg string
	}{
		{
			name:    "require paren",
			in:      `x; require(modPath`,
			want:    errUnbalancedRequireParen,
			wantMsg: "unbalanced '(' in require call at byte offset 3",
		},
		{
			name:    "template interpolation",
			in:      "`${require(a)`",
			want:    errUnbalancedInterpolation,
			wantMsg: "unbalanced '${' in template literal at byte offset 1",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := patchDynamicRequires(testCase.in)
			if !errors.Is(err, testCase.want) {
				t.Fatalf("errors.Is(%v, %v) = false", err, testCase.want)
			}

			if err.Error() != testCase.wantMsg {
				t.Fatalf("message = %q, want %q", err.Error(), testCase.wantMsg)
			}
		})
	}
}

func TestPatchDynamicRequires_ShadowingEdgeCases(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "catch binding shadows require in its block",
			in:   `try {} catch (require) { require(a); } require(b);`,
			want: `try {} catch (require) { require(a); } __ndDynRequire(b);`,
		},
		{
			name: "named generator parameter shadows require",
			in:   `function* gen(require) { require(a); } require(b);`,
			want: `function* gen(require) { require(a); } __ndDynRequire(b);`,
		},
		{
			name: "unparenthesized arrow parameter shadows require",
			in:   `list.map(require => { return require(a); }); require(b);`,
			want: `list.map(require => { return require(a); }); __ndDynRequire(b);`,
		},
		{
			name: "expression arrow shadow ends at comma",
			in:   `f((require) => require(a), require(b));`,
			want: `f((require) => require(a), __ndDynRequire(b));`,
		},
		{
			name: "default value named require does not shadow",
			in:   `function f(x = require) { require(a); }`,
			want: `function f(x = require) { __ndDynRequire(a); }`,
		},
		{
			name: "class named require is not a call",
			in:   `class require {} require(b);`,
			want: `class require {} __ndDynRequire(b);`,
		},
		{
			name: "empty argument is left alone",
			in:   `require(  )`,
			want: `require(  )`,
		},
		{
			name: "dynamicImportEsmDefault without await is left alone",
			in:   `dynamicImportEsmDefault(m)`,
			want: `dynamicImportEsmDefault(m)`,
		},
		{
			name: "member dynamicImportEsmDefault is left alone",
			in:   `await obj.dynamicImportEsmDefault(m)`,
			want: `await obj.dynamicImportEsmDefault(m)`,
		},
		{
			name: "numbers and division are not regexes",
			in:   `const q = 1.5e3 / 2 / require(a);`,
			want: `const q = 1.5e3 / 2 / __ndDynRequire(a);`,
		},
		{
			name: "unterminated block comment swallows the rest",
			in:   `/* require(a)`,
			want: `/* require(a)`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := patchDynamicRequires(testCase.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != testCase.want {
				t.Fatalf("got  %q\nwant %q", got, testCase.want)
			}
		})
	}
}

func TestSkipComment(t *testing.T) {
	cases := []struct {
		name   string
		src    string
		pos    int
		want   int
		wantOK bool
	}{
		{name: "line comment stops at newline", src: "// hi\nx", pos: 0, want: 5, wantOK: true},
		{name: "line comment stops at CR", src: "// hi\rx", pos: 0, want: 5, wantOK: true},
		{name: "block comment", src: "/* a */x", pos: 0, want: 7, wantOK: true},
		{name: "unterminated block comment", src: "/* a", pos: 0, want: 4, wantOK: true},
		{name: "division is not a comment", src: "a / b", pos: 2, want: 2, wantOK: false},
		{name: "slash at end", src: "/", pos: 0, want: 0, wantOK: false},
		{name: "not a slash", src: "ab", pos: 0, want: 0, wantOK: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, gotOK := skipComment(testCase.src, testCase.pos)
			if got != testCase.want || gotOK != testCase.wantOK {
				t.Fatalf("skipComment(%q, %d) = (%d, %v), want (%d, %v)",
					testCase.src, testCase.pos, got, gotOK, testCase.want, testCase.wantOK)
			}
		})
	}
}

func TestLexerHelpers(t *testing.T) {
	t.Parallel()

	if got := identEnd("abc_1$ x", 0); got != 6 {
		t.Errorf("identEnd = %d, want 6", got)
	}

	if got := skipNumber("12.5e3;", 0); got != 6 {
		t.Errorf("skipNumber = %d, want 6", got)
	}

	if got := skipFunctionName("* gen (x)", 0); got != 6 {
		t.Errorf("skipFunctionName generator = %d, want 6", got)
	}

	if got := skipFunctionName("(x)", 0); got != 0 {
		t.Errorf("skipFunctionName anonymous = %d, want 0", got)
	}

	if !isArrowAt("a => b", 2) || isArrowAt("a =", 2) || isArrowAt("a = b", 2) {
		t.Error("isArrowAt misclassified input")
	}

	if got := skipTrivia("  /* c */ // d\n  x", 0); got != 17 {
		t.Errorf("skipTrivia = %d, want 17", got)
	}

	if got := skipLineComment("abc\ndef", 0); got != 3 {
		t.Errorf("skipLineComment = %d, want 3", got)
	}

	if got := skipBlockComment("abc*/def", 0); got != 5 {
		t.Errorf("skipBlockComment = %d, want 5", got)
	}
}

func TestPunctKind(t *testing.T) {
	t.Parallel()

	cases := map[byte]jsTokKind{
		'.': tokDot,
		')': tokClose,
		']': tokClose,
		'}': tokClose,
		'+': tokPunct,
		'(': tokPunct,
	}
	for in, want := range cases {
		if got := punctKind(in); got != want {
			t.Errorf("punctKind(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestCanStartRegex(t *testing.T) {
	t.Parallel()

	cases := []struct {
		kind jsTokKind
		word string
		want bool
	}{
		{kind: tokStart, word: "", want: true},
		{kind: tokPunct, word: "", want: true},
		{kind: tokControlClose, word: "", want: true},
		{kind: tokBlockClose, word: "", want: true},
		{kind: tokIdent, word: "return", want: true},
		{kind: tokIdent, word: "await", want: true},
		{kind: tokIdent, word: "value", want: false},
		{kind: tokDot, word: "", want: false},
		{kind: tokClose, word: "", want: false},
		{kind: tokValue, word: "", want: false},
	}
	for _, testCase := range cases {
		if got := canStartRegex(testCase.kind, testCase.word); got != testCase.want {
			t.Errorf("canStartRegex(%d, %q) = %v, want %v", testCase.kind, testCase.word, got, testCase.want)
		}
	}
}

func TestIsControlFlowKeyword(t *testing.T) {
	t.Parallel()

	for _, word := range []string{"if", "while", "for", "with"} {
		if !isControlFlowKeyword(word) {
			t.Errorf("isControlFlowKeyword(%q) = false", word)
		}
	}

	if isControlFlowKeyword("switch") {
		t.Error("isControlFlowKeyword(switch) = true")
	}
}

func TestParamListDeclaresRequire(t *testing.T) {
	t.Parallel()

	cases := []struct {
		params string
		want   bool
	}{
		{params: "require", want: true},
		{params: "a, ...require", want: true},
		{params: "{ require }", want: true},
		{params: "[a, require]", want: true},
		{params: "a = require", want: false},
		{params: "a = f(1, require), require", want: true},
		{params: "a = 'require'", want: false},
		{params: "requireX", want: false},
		{params: "", want: false},
	}
	for _, testCase := range cases {
		if got := paramListDeclaresRequire(testCase.params); got != testCase.want {
			t.Errorf("paramListDeclaresRequire(%q) = %v, want %v", testCase.params, got, testCase.want)
		}
	}
}

func TestFindMatchingDelim(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want int
	}{
		{name: "simple", src: "(a)", want: 2},
		{name: "nested", src: "(a(b)c)", want: 6},
		{name: "string hides paren", src: `(")")`, want: 4},
		{name: "template hides paren", src: "(`)`)", want: 4},
		{name: "regex hides paren", src: "(/\\)/)", want: 5},
		{name: "comment hides paren", src: "(/* ) */)", want: 8},
		{name: "member access then close", src: "(a.b)", want: 4},
		{name: "unbalanced", src: "(a", want: -1},
	}
	for _, testCase := range cases {
		if got := findMatchingParen(testCase.src, 0); got != testCase.want {
			t.Errorf("%s: findMatchingParen(%q) = %d, want %d", testCase.name, testCase.src, got, testCase.want)
		}
	}

	if got := findMatchingBrace("{ a: { b } }", 0); got != 11 {
		t.Errorf("findMatchingBrace = %d, want 11", got)
	}
}

func TestSkipLiterals(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		got  int
		want int
	}{
		{name: "quoted with escape", got: skipQuotedString(`"a\"b" x`, 0), want: 6},
		{name: "quoted stops at newline", got: skipQuotedString("'ab\ncd'", 0), want: 3},
		{name: "quoted unterminated", got: skipQuotedString(`"abc`, 0), want: 4},
		{name: "regex with class and flags", got: skipRegexLiteral(`/[/]a/gi;`, 0), want: 8},
		{name: "regex with escape", got: skipRegexLiteral(`/\//;`, 0), want: 4},
		{name: "regex stops at newline", got: skipRegexLiteral("/ab\n", 0), want: 3},
		{name: "regex unterminated", got: skipRegexLiteral("/ab", 0), want: 3},
		{name: "template with interpolation", got: skipTemplateLiteral("`a${ {b} }c` x", 0), want: 12},
		{name: "template with escape", got: skipTemplateLiteral("`\\``x", 0), want: 4},
		{name: "template unbalanced interpolation", got: skipTemplateLiteral("`${", 0), want: 3},
		{name: "template unterminated", got: skipTemplateLiteral("`ab", 0), want: 3},
	}
	for _, testCase := range cases {
		if testCase.got != testCase.want {
			t.Errorf("%s: got %d, want %d", testCase.name, testCase.got, testCase.want)
		}
	}
}

func TestIsStaticStringArg(t *testing.T) {
	t.Parallel()

	cases := []struct {
		arg  string
		want bool
	}{
		{arg: `"fs"`, want: true},
		{arg: ` 'fs' /* c */ `, want: true},
		{arg: "`fs`", want: true},
		{arg: "`f\\`s`", want: true},
		{arg: "`f${s}`", want: false},
		{arg: "`unterminated", want: false},
		{arg: `"a" + b`, want: false},
		{arg: `name`, want: false},
		{arg: `   `, want: false},
	}
	for _, testCase := range cases {
		if got := isStaticStringArg(testCase.arg); got != testCase.want {
			t.Errorf("isStaticStringArg(%q) = %v, want %v", testCase.arg, got, testCase.want)
		}
	}

	if got := staticTemplateEnd("`ab`", 0); got != 4 {
		t.Errorf("staticTemplateEnd = %d, want 4", got)
	}
}

func TestScanTemplateLiteral_RewritesInterpolation(t *testing.T) {
	t.Parallel()

	src := "`a ${require(x)} b` rest"

	var out strings.Builder

	lastEmit := 0

	end, changed, err := scanTemplateLiteral(src, 0, &lastEmit, &out, 0)
	if err != nil {
		t.Fatalf("scanTemplateLiteral: %v", err)
	}

	if end != 19 || !changed {
		t.Fatalf("got end=%d changed=%v, want 19 true", end, changed)
	}

	if out.String() != "`a ${__ndDynRequire(x)" || lastEmit != 15 {
		t.Fatalf("out=%q lastEmit=%d", out.String(), lastEmit)
	}

	_, _, err = scanInterpolation("${a", 0, &lastEmit, &out, 0)
	if !errors.Is(err, errUnbalancedInterpolation) {
		t.Fatalf("scanInterpolation unbalanced err = %v", err)
	}
}
