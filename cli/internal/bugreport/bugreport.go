// Package bugreport drafts bug reports about NextDeploy itself, for coding
// agents that saw NextDeploy's own logic fail, and files them on GitHub with
// the user's gh CLI once the user approved.
//
// Everything that leaves the machine goes through a Redactor first: the
// project's secret values, credential shapes, IPv4 addresses, the hosts and
// domains it deploys to, and local paths are replaced. A fingerprint of the
// failed step and the normalized error lets the same bug be found again, so
// a second report becomes a comment and a project files a bug only once.
package bugreport

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Where reports go.
const (
	Repo               = "aynaash/nextdeploy"
	LabelAgentReported = "agent-reported"
	LabelNeedsTriage   = "needs-triage"
	newIssueURL        = "https://github.com/" + Repo + "/issues/new"
	issueTemplate      = "bug_report.yml"
	// maxURLLen keeps the prefilled link under what browsers and GitHub
	// accept.
	maxURLLen = 8000
)

// Caps on what the agent writes, in characters. Longer text is cut.
const (
	maxTitleLen    = 120
	maxSummaryLen  = 200
	maxStepLen     = 80
	maxExcerptLen  = 6000
	maxReasonLen   = 2000
	maxExpectedLen = 2000
	maxStepsLen    = 3000
	// maxURLFieldBytes caps each long field of the prefilled link. Even
	// with every byte percent-encoded, the link without the logs stays
	// under maxURLLen.
	maxURLFieldBytes = 600
	maxURLShortBytes = 100
	minReasonLen     = 20
	truncationMarker = "…(truncated)"
)

var (
	// ErrMissingField is a required report field left empty.
	ErrMissingField = errors.New("missing required field")
	// ErrWeakReason is a why_nextdeploy too short to be evidence.
	ErrWeakReason = errors.New("why_nextdeploy must give the evidence that NextDeploy's own logic failed " +
		"(not the user's config, network or credentials), in at least 20 characters")
)

// Report is what the agent says about the failure.
type Report struct {
	Summary       string
	FailedStep    string
	ErrorExcerpt  string
	WhyNextDeploy string
	Expected      string
	Steps         string
	Reproduced    bool
}

// Draft is a report ready to show the user and, once they approve, to file.
type Draft struct {
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	Fingerprint  string   `json:"fingerprint"`
	PrefilledURL string   `json:"prefilled_url"`
	Warnings     []string `json:"warnings,omitempty"`
}

// Validate checks the fields a report must have, so an agent has to say what
// failed and why it is NextDeploy's fault before anything is drafted.
func (r *Report) Validate() error {
	for _, field := range []struct{ name, value string }{
		{"summary", r.Summary},
		{"failed_step", r.FailedStep},
		{"error_excerpt", r.ErrorExcerpt},
		{"why_nextdeploy", r.WhyNextDeploy},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%w: %s", ErrMissingField, field.name)
		}
	}

	if utf8.RuneCountInString(strings.TrimSpace(r.WhyNextDeploy)) < minReasonLen {
		return ErrWeakReason
	}

	return nil
}

// Build drafts the issue: every field scrubbed by redactor, the server's
// context attached, the fingerprint computed, and the prefilled new-issue
// link built.
func Build(report *Report, ctx *Context, redactor *Redactor) Draft {
	clean := Report{
		Summary:       oneLine(redactor.Scrub(capRunes(report.Summary, maxSummaryLen))),
		FailedStep:    oneLine(redactor.Scrub(capRunes(report.FailedStep, maxStepLen))),
		ErrorExcerpt:  redactor.Scrub(capRunes(report.ErrorExcerpt, maxExcerptLen)),
		WhyNextDeploy: redactor.Scrub(capRunes(report.WhyNextDeploy, maxReasonLen)),
		Expected:      redactor.Scrub(capRunes(report.Expected, maxExpectedLen)),
		Steps:         redactor.Scrub(capRunes(report.Steps, maxStepsLen)),
		Reproduced:    report.Reproduced,
	}

	fingerprint := Fingerprint(clean.FailedStep, clean.ErrorExcerpt, ctx.Version)
	title := capRunes("bug("+clean.FailedStep+"): "+clean.Summary, maxTitleLen)

	return Draft{
		Title:        title,
		Body:         renderBody(&clean, ctx, fingerprint),
		Fingerprint:  fingerprint,
		PrefilledURL: prefilledURL(title, &clean, ctx),
		Warnings:     warnings(&clean),
	}
}

// CommentBody is the comment added to an open issue with the same
// fingerprint, instead of filing a duplicate.
func (d *Draft) CommentBody() string {
	return "Another occurrence of this bug, reported by a coding agent with the user's approval.\n\n" + d.Body
}

// renderBody lays the report out in the bug report template's sections, so a
// filed issue reads like one a person filed through the form.
func renderBody(report *Report, ctx *Context, fingerprint string) string {
	var body strings.Builder

	section := func(heading, text string) {
		body.WriteString("### " + heading + "\n\n" + orNotGiven(text) + "\n\n")
	}

	section("Deployment Target / Area", ctx.Area)
	section("NextDeploy Version", ctx.Version)
	section("Environment", environmentLine(ctx))
	section("Steps to Reproduce", reproductionText(report))
	section("Expected vs Actual Behavior", expectedText(report))
	section("Why this looks like a NextDeploy bug", report.WhyNextDeploy)
	section("Sanitized nextdeploy.yml", fenced("yaml", ctx.Config))
	section("Logs / Error Output", fenced("text", report.ErrorExcerpt))

	body.WriteString("### Context attached by the NextDeploy MCP server\n\n")
	body.WriteString("- Latest checkpoint: " + orNotGiven(ctx.Checkpoint) + "\n")
	body.WriteString("- Last trace event: " + orNotGiven(ctx.LastEvent) + "\n")

	if ctx.Brief != "" {
		body.WriteString("\n<details><summary>Latest takeover brief</summary>\n\n" +
			fenced("markdown", ctx.Brief) + "\n\n</details>\n")
	}

	body.WriteString("\n---\nReported by a coding agent through the NextDeploy MCP tool " +
		"`nextdeploy_report_issue` after the user approved it. Secrets, tokens, IP addresses, " +
		"configured hosts and local paths were redacted before sending.\n\n" +
		"Fingerprint: `" + fingerprint + "`\n")

	return body.String()
}

// environmentLine is the template's Environment field.
func environmentLine(ctx *Context) string {
	line := ctx.Platform
	if ctx.TargetType != "" {
		line += ", target " + ctx.TargetType
	}

	if ctx.Environment != "" {
		line += ", environment " + ctx.Environment
	}

	return line
}

// reproductionText is the template's Steps to Reproduce field.
func reproductionText(report *Report) string {
	reproduced := "no"
	if report.Reproduced {
		reproduced = "yes"
	}

	return orNotGiven(report.Steps) + "\n\nFailed step: `" + report.FailedStep +
		"`. Reproduced by the agent: " + reproduced + "."
}

// expectedText is the template's Expected vs Actual Behavior field.
func expectedText(report *Report) string {
	return "Expected: " + orNotGiven(report.Expected) + "\n\nActual: " + report.Summary
}

// prefilledURL is a link to the new-issue form with every field filled, for
// a user without gh, or to file it by hand. The logs are left out when the
// link would be too long; the body has them in full.
func prefilledURL(title string, report *Report, ctx *Context) string {
	query := url.Values{}
	query.Set("template", issueTemplate)
	query.Set("title", title)
	query.Set("target", ctx.Area)
	query.Set("version", capBytes(ctx.Version, maxURLShortBytes))
	query.Set("environment", capBytes(environmentLine(ctx), maxURLShortBytes))
	query.Set("reproduction", capBytes(reproductionText(report), maxURLFieldBytes))
	query.Set("expected", capBytes(expectedText(report), maxURLFieldBytes))
	query.Set("config", capBytes(ctx.Config, maxURLFieldBytes))
	query.Set("logs", capBytes(report.ErrorExcerpt, maxURLFieldBytes))

	link := newIssueURL + "?" + query.Encode()
	if len(link) > maxURLLen {
		query.Del("logs")
		link = newIssueURL + "?" + query.Encode()
	}

	return link
}

// Hints for errors that point at the user's setup.
const (
	hintCredentials = "missing cloud credentials: ask the user to run `nextdeploy creds set`"
	hintDNS         = "DNS does not resolve the name"
)

// userSideSigns are error texts that usually mean the user's setup, not
// NextDeploy, is at fault, with what to check instead.
func userSideSigns() [][2]string {
	return [][2]string{
		{"api token not found", hintCredentials},
		{"credentials not found", hintCredentials},
		{"authentication error", "the provider rejected the credentials"},
		{"permission denied (publickey)", "the server rejected the SSH key"},
		{"no such host", hintDNS},
		{"enotfound", hintDNS},
		{"i/o timeout", "the network or a firewall blocked the connection"},
		{"connection refused", "nothing listens there, or a firewall refused it"},
		{"missing secret", "a secret the app needs is not set: `nextdeploy secrets set`"},
		{"module not found", "the app's own code or dependencies fail to build"},
		{"type error:", "the app's own code fails to type-check"},
	}
}

// warnings lists reasons to doubt the report: an error that looks like the
// user's setup, or a failure nobody reproduced.
func warnings(report *Report) []string {
	var out []string

	lower := strings.ToLower(report.ErrorExcerpt)
	for _, sign := range userSideSigns() {
		if strings.Contains(lower, sign[0]) {
			out = append(out, "the error looks like a user-side problem ("+sign[1]+"); "+
				"report it only if NextDeploy's own logic is still at fault")
		}
	}

	if !report.Reproduced {
		out = append(out, "not reproduced: filing is refused until the failure is reproduced "+
			"(or nextdeploy_plan passes and the failure is in NextDeploy's own step)")
	}

	return out
}

// fenced wraps text in a code fence longer than any backtick run inside it,
// so a log cannot close the fence and inject markdown.
func fenced(lang, text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}

	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}

	return fence + lang + "\n" + strings.TrimSpace(text) + "\n" + fence
}

// orNotGiven stands in for an empty field.
func orNotGiven(text string) string {
	if strings.TrimSpace(text) == "" {
		return "(not given)"
	}

	return strings.TrimSpace(text)
}

// oneLine joins the lines of text with spaces.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// capRunes cuts text to at most limit characters, marking the cut.
func capRunes(text string, limit int) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= limit {
		return text
	}

	runes := []rune(text)

	return string(runes[:limit-utf8.RuneCountInString(truncationMarker)]) + truncationMarker
}

// capBytes cuts text to at most limit bytes on a character boundary, marking
// the cut.
func capBytes(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) <= limit {
		return text
	}

	return strings.ToValidUTF8(text[:limit-len(truncationMarker)], "") + truncationMarker
}
