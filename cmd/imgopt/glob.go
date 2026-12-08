package main

import "strings"

// globber matches globs the way picomatch's makeRe(pattern, {dot}).test does
// for the subset Next.js documents for images.remotePatterns and
// images.localPatterns: "*" (any run of characters inside one "/"-separated
// segment), "**" as a whole segment (any number of segments, none included)
// and "?" (one character). Inside a segment "**" is the same as "*". Without
// dot, a wildcard at the start of a segment never matches a leading ".".
//
// Next matches hostnames with dot off and pathnames with dot on; a hostname
// has no "/", so "*.example.com" matches "a.example.com" and
// "a.b.example.com" but not "example.com" (picomatch semantics, checked
// against next/dist/compiled/picomatch).
type globber struct {
	dot bool
}

// matchHost matches a hostname pattern (dot off, as Next calls picomatch).
func matchHost(pattern, hostname string) bool {
	return globber{dot: false}.match(pattern, hostname)
}

// matchPath matches a pathname pattern (dot on).
func matchPath(pattern, pathname string) bool {
	return globber{dot: true}.match(pattern, pathname)
}

// match reports whether subject matches pattern.
func (g globber) match(pattern, subject string) bool {
	return g.segments(strings.Split(pattern, "/"), strings.Split(subject, "/"))
}

// segments matches "/"-separated segments, expanding "**" segments.
func (g globber) segments(pattern, subject []string) bool {
	if len(pattern) == 0 {
		return len(subject) == 0
	}

	if pattern[0] == "**" {
		return g.globstar(pattern[1:], subject)
	}

	if len(subject) == 0 || !g.segment(pattern[0], subject[0]) {
		return false
	}

	return g.segments(pattern[1:], subject[1:])
}

// globstar matches rest after a "**" segment against subject, letting the
// "**" take any number of leading segments. A trailing "**" also matches
// the parent itself ("/a/**" ~ "/a").
func (g globber) globstar(rest, subject []string) bool {
	if len(rest) == 0 && len(subject) == 0 {
		return true
	}

	for skip := 0; skip <= len(subject); skip++ {
		if skip > 0 && g.hidden(subject[skip-1]) {
			return false
		}

		if g.segments(rest, subject[skip:]) {
			return true
		}
	}

	return false
}

// hidden reports whether a wildcard must not match segment: without dot, a
// segment starting with ".".
func (g globber) hidden(segment string) bool {
	return !g.dot && strings.HasPrefix(segment, ".")
}

// segment matches one segment: "*" runs, "?" and literal characters.
func (g globber) segment(pattern, subject string) bool {
	if pattern != subject && (strings.HasPrefix(pattern, "*") || strings.HasPrefix(pattern, "?")) {
		// picomatch's (?!\.)(?=.) at a segment-leading wildcard: the
		// segment is not empty and, without dot, does not start with ".".
		if subject == "" || g.hidden(subject) {
			return false
		}
	}

	return wildcard([]rune(pattern), []rune(subject))
}

// wildcard is a backtracking match of "*" and "?" within one segment.
func wildcard(pattern, subject []rune) bool {
	for len(pattern) > 0 {
		if pattern[0] == '*' {
			return starMatch(pattern, subject)
		}

		if len(subject) == 0 || (pattern[0] != '?' && subject[0] != pattern[0]) {
			return false
		}

		pattern, subject = pattern[1:], subject[1:]
	}

	return len(subject) == 0
}

// starMatch matches a pattern that starts with "*".
func starMatch(pattern, subject []rune) bool {
	for len(pattern) > 0 && pattern[0] == '*' {
		pattern = pattern[1:]
	}

	for skip := 0; skip <= len(subject); skip++ {
		if wildcard(pattern, subject[skip:]) {
			return true
		}
	}

	return false
}
