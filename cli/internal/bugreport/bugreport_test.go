package bugreport

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

// validReport is a report that passes Validate.
func validReport() Report {
	return Report{
		Summary:       "ship panics on a valid nextdeploy.yml",
		FailedStep:    "nextdeploy_ship/deploy",
		ErrorExcerpt:  "panic: runtime error: invalid memory address\ngoroutine 1 [running]",
		WhyNextDeploy: "nextdeploy_plan passes and the panic is inside the nextdeploy binary",
		Expected:      "the deploy finishes",
		Steps:         "1. nextdeploy ship -e pr-1",
		Reproduced:    true,
	}
}

// testContext is a server context with a config.
func testContext() Context {
	return Context{
		Version: "v3.4.1", Platform: "linux/amd64", Area: AreaVPS, TargetType: "vps",
		Environment: "production", Config: "app:\n  name: shop", Checkpoint: "objective: ship",
		LastEvent: "DEPLOY_FAILED", Brief: "status: DEPLOY_FAILED",
	}
}

func TestValidateRequiresEvidence(t *testing.T) {
	for _, field := range []string{"summary", "failed_step", "error_excerpt", "why_nextdeploy"} {
		report := validReport()

		switch field {
		case "summary":
			report.Summary = " "
		case "failed_step":
			report.FailedStep = ""
		case "error_excerpt":
			report.ErrorExcerpt = ""
		default:
			report.WhyNextDeploy = ""
		}

		err := report.Validate()
		if !errors.Is(err, ErrMissingField) || !strings.Contains(err.Error(), field) {
			t.Errorf("Validate without %s = %v", field, err)
		}
	}

	report := validReport()
	report.WhyNextDeploy = "it broke"

	err := report.Validate()
	if !errors.Is(err, ErrWeakReason) {
		t.Errorf("Validate with a weak reason = %v", err)
	}

	report = validReport()

	err = report.Validate()
	if err != nil {
		t.Errorf("Validate = %v", err)
	}
}

func TestBuildDraft(t *testing.T) {
	report := validReport()
	report.Summary = "ship\npanics " + strings.Repeat("x", 300)
	report.ErrorExcerpt = "Error: API token not found\n```\ninjected"
	report.Reproduced = false
	report.Expected = ""
	ctx := testContext()

	draft := Build(&report, &ctx, NewRedactor(nil, "", ""))

	if !strings.HasPrefix(draft.Title, "bug(nextdeploy_ship/deploy): ship panics ") ||
		len([]rune(draft.Title)) != maxTitleLen || !strings.HasSuffix(draft.Title, truncationMarker) {
		t.Errorf("title = %q", draft.Title)
	}

	for _, want := range []string{
		"### Deployment Target / Area\n\n" + AreaVPS, "### NextDeploy Version\n\nv3.4.1",
		"linux/amd64, target vps, environment production", "Expected: (not given)",
		"Reproduced by the agent: no", "````text\nError: API token not found\n```\ninjected\n````",
		"```yaml\napp:\n  name: shop\n```", "<details>", "Fingerprint: `" + draft.Fingerprint + "`",
	} {
		if !strings.Contains(draft.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, draft.Body)
		}
	}

	if len(draft.Warnings) != 2 {
		t.Errorf("warnings = %v, want a user-side one and a not-reproduced one", draft.Warnings)
	}

	if !strings.HasPrefix(draft.CommentBody(), "Another occurrence") {
		t.Errorf("comment body = %q", draft.CommentBody())
	}

	link, err := url.Parse(draft.PrefilledURL)
	if err != nil {
		t.Fatal(err)
	}

	query := link.Query()
	if query.Get("template") != issueTemplate || query.Get("target") != AreaVPS || query.Get("title") != draft.Title ||
		query.Get("logs") == "" || query.Get("config") == "" {
		t.Errorf("prefilled query = %v", query)
	}
}

func TestBuildWithoutBriefOrTarget(t *testing.T) {
	report := validReport()
	ctx := Context{
		Version: "dev", Platform: "darwin/arm64", Area: AreaCLI, TargetType: "", Environment: "",
		Config: "", Checkpoint: "", LastEvent: "", Brief: "",
	}

	draft := Build(&report, &ctx, NewRedactor(nil, "", ""))
	if strings.Contains(draft.Body, "<details>") || !strings.Contains(draft.Body, "### Environment\n\ndarwin/arm64\n") ||
		len(draft.Warnings) != 0 {
		t.Errorf("draft = %+v", draft)
	}
}

// TestPrefilledURLDropsLogs fills every field with 4-byte characters, the
// worst case for percent-encoding.
func TestPrefilledURLDropsLogs(t *testing.T) {
	wide := strings.Repeat("😀", 2000)
	report := validReport()
	report.ErrorExcerpt, report.Steps, report.Expected, report.FailedStep = wide, wide, wide, wide
	ctx := testContext()
	ctx.Config, ctx.Version, ctx.Environment, ctx.Platform = wide, wide, wide, wide

	link := prefilledURL(capRunes(wide, maxTitleLen), &report, &ctx)
	if len(link) > maxURLLen {
		t.Fatalf("prefilled URL is %d bytes, over %d", len(link), maxURLLen)
	}

	parsed, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}

	query := parsed.Query()
	if query.Has("logs") || !query.Has("config") || !query.Has("reproduction") {
		t.Errorf("query keys = %v, want only logs dropped", query)
	}
}

func TestCapBytesAndRunes(t *testing.T) {
	if got := capBytes("short", 10); got != "short" {
		t.Errorf("capBytes = %q", got)
	}

	capped := capBytes(strings.Repeat("é", 20), 20)
	if len(capped) > 20 || !strings.HasSuffix(capped, truncationMarker) {
		t.Errorf("capBytes = %q (%d bytes)", capped, len(capped))
	}

	if got := capRunes(strings.Repeat("a", 30), 20); len([]rune(got)) != 20 {
		t.Errorf("capRunes = %q", got)
	}

	if fenced("text", "  ") != "" || orNotGiven("") != "(not given)" || oneLine("a\n b") != "a b" {
		t.Error("fenced, orNotGiven or oneLine misbehaved on empty input")
	}
}
