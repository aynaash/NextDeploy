package cloudflare

import "strings"

// splitSQLStatements splits a migration file into its SQL statements, without
// the terminating semicolons. A semicolon ends a statement only outside
// string literals ('…', "…", `…`, […]), comments (-- and /* */) and the
// BEGIN…END body of a CREATE TRIGGER. Statements that hold nothing but
// whitespace and comments are dropped. Comments inside a statement are kept.
func splitSQLStatements(src string) []string {
	splitter := sqlSplitter{src: src, statements: nil, start: 0, hasCode: false, words: nil, triggerDepth: 0}

	return splitter.split()
}

const (
	// sqlTriggerHeaderWords is how many leading words of a statement are kept
	// to recognize CREATE [TEMP|TEMPORARY] TRIGGER.
	sqlTriggerHeaderWords = 3

	sqlKeywordTrigger   = "TRIGGER"
	sqlLineComment      = "--"
	sqlBlockCommentOpen = "/*"
)

// sqlSplitter is the state of one splitSQLStatements pass.
type sqlSplitter struct {
	src        string
	statements []string
	start      int  // offset of the current statement.
	hasCode    bool // the current statement has more than whitespace and comments.
	// words holds the first upper-cased words of the current statement.
	words []string
	// triggerDepth counts the open BEGIN/CASE blocks of a trigger body.
	triggerDepth int
}

func (s *sqlSplitter) split() []string {
	for pos := 0; pos < len(s.src); {
		pos = s.step(pos)
	}

	s.emit(len(s.src))

	return s.statements
}

// step consumes the token at pos and returns the offset after it.
func (s *sqlSplitter) step(pos int) int {
	if next, skipped := s.skipNonCode(pos); skipped {
		return next
	}

	char := s.src[pos]

	switch {
	case char == ';':
		if s.triggerDepth == 0 {
			s.emit(pos)
			s.start = pos + 1
		}

		return pos + 1
	case isSQLWordByte(char):
		return s.readWord(pos)
	default:
		if char != ' ' && char != '\t' && char != '\n' && char != '\r' {
			s.hasCode = true
		}

		return pos + 1
	}
}

// skipNonCode skips the comment or quoted token at pos, if there is one.
func (s *sqlSplitter) skipNonCode(pos int) (int, bool) {
	rest := s.src[pos:]

	switch {
	case strings.HasPrefix(rest, sqlLineComment):
		return skipPast(s.src, pos+len(sqlLineComment), "\n"), true
	case strings.HasPrefix(rest, sqlBlockCommentOpen):
		return skipPast(s.src, pos+len(sqlBlockCommentOpen), "*/"), true
	default:
	}

	switch char := s.src[pos]; char {
	case '\'', '"', '`':
		s.hasCode = true

		return skipQuoted(s.src, pos, char), true
	case '[':
		s.hasCode = true

		return skipPast(s.src, pos+1, "]"), true
	default:
		return pos, false
	}
}

// readWord consumes the keyword or name at pos.
func (s *sqlSplitter) readWord(pos int) int {
	s.hasCode = true

	end := pos
	for end < len(s.src) && isSQLWordByte(s.src[end]) {
		end++
	}

	s.word(strings.ToUpper(s.src[pos:end]))

	return end
}

// word tracks the statement's leading words and, inside a trigger, its
// BEGIN/CASE … END nesting.
func (s *sqlSplitter) word(upper string) {
	if len(s.words) < sqlTriggerHeaderWords {
		s.words = append(s.words, upper)
	}

	if !s.isTrigger() {
		return
	}

	switch {
	case upper == "BEGIN":
		s.triggerDepth++
	case upper == "CASE" && s.triggerDepth > 0:
		s.triggerDepth++
	case upper == "END" && s.triggerDepth > 0:
		s.triggerDepth--
	default:
	}
}

// isTrigger reports whether the current statement is CREATE [TEMP] TRIGGER.
func (s *sqlSplitter) isTrigger() bool {
	if len(s.words) < 2 || s.words[0] != "CREATE" {
		return false
	}

	if s.words[1] == sqlKeywordTrigger {
		return true
	}

	return len(s.words) == sqlTriggerHeaderWords &&
		(s.words[1] == "TEMP" || s.words[1] == "TEMPORARY") && s.words[2] == sqlKeywordTrigger
}

// emit closes the current statement at end, keeping it if it holds code.
func (s *sqlSplitter) emit(end int) {
	if s.hasCode {
		s.statements = append(s.statements, strings.TrimSpace(s.src[s.start:end]))
	}

	s.hasCode = false
	s.words = nil
	s.triggerDepth = 0
}

// skipPast returns the offset just after the first closer at or after pos,
// or the end of src when there is none.
func skipPast(src string, pos int, closer string) int {
	idx := strings.Index(src[pos:], closer)
	if idx < 0 {
		return len(src)
	}

	return pos + idx + len(closer)
}

// skipQuoted returns the offset just after the quoted token opening at pos;
// a doubled quote inside it is an escaped quote.
func skipQuoted(src string, pos int, quote byte) int {
	for idx := pos + 1; idx < len(src); idx++ {
		if src[idx] != quote {
			continue
		}

		if idx+1 < len(src) && src[idx+1] == quote {
			idx++

			continue
		}

		return idx + 1
	}

	return len(src)
}

// isSQLWordByte reports whether b can be part of an SQL keyword or name.
func isSQLWordByte(b byte) bool {
	return b == '_' || b == '$' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}
