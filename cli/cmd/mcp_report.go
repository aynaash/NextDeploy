package cmd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/bugreport"
)

// ─── Reporting bugs in NextDeploy itself ─────────────────────────────────────.
//
// nextdeploy_report_issue lets an agent report a failure of NextDeploy's own
// logic to github.com/aynaash/nextdeploy. It is two calls: the first returns
// a scrubbed draft to show the user, the second (confirm=true) files it with
// the user's own gh CLI after the server asked the user itself through
// elicitation. Unlike a production change, --trust-client-approval never
// stands in for that question: the tool is not marked destructive, so a
// client that only prompts before destructive tools would let an agent post
// as the user unasked. A client without elicitation gets the prefilled
// new-issue link for the user to file by hand. One issue per bug per
// project: a fingerprint already filed from this project returns the issue it went to,
// and an open issue with the same fingerprint gets a comment instead of a
// duplicate.

const mcpToolReportIssue = "nextdeploy_report_issue"

// Arguments of nextdeploy_report_issue.
const (
	mcpArgSummary       = "summary"
	mcpArgFailedStep    = "failed_step"
	mcpArgErrorExcerpt  = "error_excerpt"
	mcpArgWhyNextDeploy = "why_nextdeploy"
	mcpArgReproduced    = "reproduced"
	mcpArgExpected      = "expected"
	mcpArgSteps         = "steps"
)

// Statuses nextdeploy_report_issue returns.
const (
	mcpReportDraft           = "draft"
	mcpReportFiled           = "filed"
	mcpReportCommented       = "commented"
	mcpReportAlreadyReported = "already_reported"
	mcpReportGHUnavailable   = "gh_unavailable"
	mcpReportManualFiling    = "needs_manual_filing"
)

// Keys of the nextdeploy_report_issue result.
const (
	mcpKeyPrefilledURL = "prefilled_url"
	mcpKeyIssueURL     = "issue_url"
	mcpKeyFingerprint  = "fingerprint"
	mcpKeyWarnings     = "warnings"
	mcpKeyError        = "error"
)

var (
	errMCPReportReproduced = errors.New("reproduced is required: true or false")
	errMCPReportNotRepro   = errors.New("refusing to file a report nobody reproduced: run the failing step " +
		"again (or nextdeploy_plan, to rule out the config) and call again with reproduced=true")
	errMCPReportDeclined = errors.New("the user declined filing this issue in the confirmation prompt; " +
		"nothing was sent")
	// errMCPReportCannotAsk is askUser's answer for a client that cannot be
	// asked. fileReport checks for elicitation first and returns
	// needs_manual_filing, so the report flow never reaches it.
	errMCPReportCannotAsk = errors.New("this MCP client cannot show NextDeploy's confirmation prompt")
)

// mcpReportApproval is the prompt before an issue is filed.
func mcpReportApproval() mcpApproval {
	return mcpApproval{
		checkbox:  "Yes, file this issue on github.com/" + bugreport.Repo,
		declined:  errMCPReportDeclined,
		cannotAsk: errMCPReportCannotAsk,
	}
}

func mcpReportIssueTool() mcpTool {
	return mcpTool{
		Name: mcpToolReportIssue,
		Description: "Reports a bug in NextDeploy itself to github.com/" + bugreport.Repo + ". " +
			"Use it ONLY when NextDeploy's own logic failed: a panic or crash in nextdeploy, a wrong " +
			"generated config, a deploy step that breaks on a valid nextdeploy.yml, a JSON result that " +
			"contradicts what happened. NOT for missing secrets or credentials, bad DNS, wrong server " +
			"access, provider outages, network errors, or build errors in the app's own code: fix or report " +
			"those to the user instead. First reproduce the failure (or run nextdeploy_plan to rule out the " +
			"config). Without confirm it returns a draft {title, body, fingerprint, prefilled_url, warnings, " +
			"possible_duplicates}: show the user the title and body. Only after they approve, call again with " +
			"confirm=true: the server asks the user itself, then files it with their gh CLI (labels " +
			"agent-reported, needs-triage), or comments on an open issue with the same fingerprint. Filed " +
			"once per bug per project. Without gh, or when the client cannot show NextDeploy's confirmation " +
			"prompt (no elicitation; --trust-client-approval does not apply), it files nothing and returns " +
			"prefilled_url: give it to the user to file the issue themselves. Secrets, tokens, IPs, " +
			"configured hosts and local paths are redacted; the server attaches the version, platform, target, " +
			"sanitized nextdeploy.yml and the latest .nextdeploy/trace outcome.",
		InputSchema: objSchema(map[string]any{
			mcpArgSummary:    strProp("One line: what went wrong in NextDeploy."),
			mcpArgFailedStep: strProp("The tool or phase that failed, e.g. 'nextdeploy_ship/build' or 'deploy'."),
			mcpArgErrorExcerpt: strProp("The exact error output (the lines that show the failure). " +
				"Secrets are redacted, but don't paste .env contents."),
			mcpArgWhyNextDeploy: strProp("Evidence it is NextDeploy's fault and not the user's config, " +
				"network or credentials, e.g. 'nextdeploy_plan passes; the panic is inside nextdeploy'."),
			mcpArgReproduced: boolProp("true if the failure happened again when retried (or nextdeploy_plan " +
				"passes and the failure is in NextDeploy's own step). Filing needs true."),
			mcpArgExpected: strProp("What should have happened."),
			mcpArgSteps:    strProp("Steps to reproduce."),
			mcpArgConfirm: boolProp("false or absent: return the draft only. true: file it. Only set true " +
				"after the user has read the draft and said yes."),
			mcpArgProjectDir: strProp(projectDirDesc),
		}, mcpArgSummary, mcpArgFailedStep, mcpArgErrorExcerpt, mcpArgWhyNextDeploy, mcpArgReproduced),
		Annotations: &mcpToolAnnotations{
			Title:           "Report a NextDeploy bug",
			ReadOnlyHint:    false,
			DestructiveHint: false,
			IdempotentHint:  false,
			OpenWorldHint:   true,
		},
	}
}

// mcpReportArgs reads and checks the report the agent wrote.
func mcpReportArgs(args toolArgs) (bugreport.Report, error) {
	reproduced, isBool := args[mcpArgReproduced].(bool)

	report := bugreport.Report{
		Summary:       args.str(mcpArgSummary),
		FailedStep:    args.str(mcpArgFailedStep),
		ErrorExcerpt:  args.str(mcpArgErrorExcerpt),
		WhyNextDeploy: args.str(mcpArgWhyNextDeploy),
		Expected:      args.str(mcpArgExpected),
		Steps:         args.str(mcpArgSteps),
		Reproduced:    reproduced,
	}

	err := report.Validate()
	if err != nil {
		return report, fmt.Errorf("report: %w", err)
	}

	if !isBool {
		return report, errMCPReportReproduced
	}

	return report, nil
}

// mcpReportJob is one nextdeploy_report_issue call: the draft and the tools
// to file it.
type mcpReportJob struct {
	dir      string
	draft    bugreport.Draft
	redactor *bugreport.Redactor
	github   bugreport.GitHub
}

func (s *mcpServer) runReportIssueTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	report, err := mcpReportArgs(args)
	if err != nil {
		return toolError(err.Error())
	}

	reportCtx, redactor := bugreport.Collect(dir)
	job := &mcpReportJob{
		dir:      dir,
		draft:    bugreport.Build(&report, &reportCtx, redactor),
		redactor: redactor,
		github:   s.github(),
	}

	if !args.boolean(mcpArgConfirm, false) {
		return job.draftPayload(ctx), false
	}

	if !report.Reproduced {
		return job.failure(errMCPReportNotRepro)
	}

	return s.fileReport(ctx, job)
}

// draftPayload is the answer without confirm: the draft, open issues that
// may be the same bug, and what to do next.
func (j *mcpReportJob) draftPayload(ctx context.Context) map[string]any {
	out := map[string]any{
		mcpKeyStatus:       mcpReportDraft,
		"title":            j.draft.Title,
		"body":             j.draft.Body,
		mcpKeyFingerprint:  j.draft.Fingerprint,
		mcpKeyPrefilledURL: j.draft.PrefilledURL,
		mcpKeyWarnings:     j.draft.Warnings,
		"next_step": "Show the user the title and body. File it only if they approve: call again with " +
			"the same arguments and confirm=true.",
	}

	issues, err := j.github.FindOpen(ctx, j.draft.Fingerprint)
	if err != nil {
		out["duplicate_search"] = j.redactor.Scrub("not searched: " + err.Error())
	} else {
		out["possible_duplicates"] = issues
	}

	return out
}

// fileReport files an approved report: once per fingerprint per project,
// with the user's gh, after the user approved it in the prompt.
func (s *mcpServer) fileReport(ctx context.Context, job *mcpReportJob) (payload any, isErr bool) {
	filed, found, err := bugreport.AlreadyFiled(job.dir, job.draft.Fingerprint)
	if err != nil {
		return job.failure(err)
	}

	if found {
		return map[string]any{
			mcpKeyStatus:      mcpReportAlreadyReported,
			mcpKeyIssueURL:    filed.URL,
			mcpKeyFingerprint: job.draft.Fingerprint,
			mcpKeyMessage:     "This project already reported this bug on " + filed.ReportedAt.Format(time.DateOnly) + ".",
		}, false
	}

	if !s.clientCanElicit() {
		return map[string]any{
			mcpKeyStatus:       mcpReportManualFiling,
			mcpKeyPrefilledURL: job.draft.PrefilledURL,
			mcpKeyFingerprint:  job.draft.Fingerprint,
			mcpKeyMessage: "Nothing was filed: this MCP client cannot show NextDeploy's confirmation prompt " +
				"(no elicitation), and filing a GitHub issue as the user always needs that prompt. Give the " +
				"user prefilled_url: it opens the bug report form with every field filled in, for them to " +
				"review and submit themselves.",
		}, false
	}

	err = job.github.Ready(ctx)
	if err != nil {
		return map[string]any{
			mcpKeyStatus:       mcpReportGHUnavailable,
			mcpKeyPrefilledURL: job.draft.PrefilledURL,
			mcpKeyFingerprint:  job.draft.Fingerprint,
			mcpKeyMessage: job.redactor.Scrub(err.Error()) + ". Nothing was filed: give the user " +
				"prefilled_url to open the filled-in issue form in a browser.",
		}, false
	}

	err = s.askUser(ctx, "An agent wants to file this bug report on github.com/"+bugreport.Repo+
		" with your GitHub account:\n\n"+job.draft.Title+"\n\nAllow it?", mcpReportApproval())
	if err != nil {
		return job.failure(err)
	}

	return job.send(ctx)
}

// send files the report, or comments on an open issue with the same
// fingerprint, and records it in the project's ledger.
func (j *mcpReportJob) send(ctx context.Context) (payload any, isErr bool) {
	status, labeled := mcpReportFiled, false

	var (
		issueURL string
		err      error
	)

	issues, findErr := j.github.FindOpen(ctx, j.draft.Fingerprint)
	if findErr == nil && len(issues) > 0 {
		status = mcpReportCommented
		issueURL, err = j.github.Comment(ctx, issues[0].Number, j.draft.CommentBody())
	} else {
		issueURL, labeled, err = j.github.Create(ctx, j.draft.Title, j.draft.Body)
	}

	if err != nil {
		return j.failure(err)
	}

	out := map[string]any{
		mcpKeyStatus:      status,
		mcpKeyIssueURL:    issueURL,
		mcpKeyFingerprint: j.draft.Fingerprint,
		"labeled":         labeled,
	}

	err = bugreport.RecordFiled(j.dir, j.draft.Fingerprint, issueURL, time.Now())
	if err != nil {
		out[mcpKeyWarnings] = []string{j.redactor.Scrub("filed, but not recorded: " + err.Error())}
	}

	return out, false
}

// failure is a tool error that still hands the agent the prefilled link, so
// the user can file the report by hand.
func (j *mcpReportJob) failure(err error) (payload any, isErr bool) {
	return map[string]any{
		mcpKeyError:        j.redactor.Scrub(err.Error()),
		mcpKeyPrefilledURL: j.draft.PrefilledURL,
		mcpKeyFingerprint:  j.draft.Fingerprint,
	}, true
}

// mcpDefaultGitHub finds the user's gh on PATH.
func mcpDefaultGitHub() bugreport.GitHub {
	return bugreport.NewGitHub(exec.LookPath)
}

// clientCanElicit reports whether the client declared elicitation, so the
// server can ask the user itself.
func (s *mcpServer) clientCanElicit() bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	return s.canElicit
}
