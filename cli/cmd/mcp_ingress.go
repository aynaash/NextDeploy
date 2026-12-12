package cmd

import (
	"context"
	"errors"
)

// ─── Load balancer tools (ingress.type: cloudflare_lb) ───────────────────────.
//
// The load balancer serves production: there is one per app.domain, with no
// preview environments. So every tool that changes it needs an explicit
// confirmation, and drain/undrain take their server through the same
// validation as every other VPS tool before it reaches argv.

const (
	mcpToolIngressStatus = "nextdeploy_ingress_status"
	mcpToolIngressApply  = "nextdeploy_ingress_apply"
	mcpToolDrain         = "nextdeploy_drain"
	mcpToolUndrain       = "nextdeploy_undrain"

	mcpArgDryRun     = "dry_run"
	mcpArgConfirm    = "confirm"
	mcpArgRotateCert = "rotate_cert"
)

var (
	errMCPIngressDryRun = errors.New("dry_run is required: pass dry_run=true to preview the changes, " +
		"or dry_run=false with confirm=true once the user approved them")
	errMCPIngressConfirm = errors.New("refusing to change the production load balancer without confirm=true; " +
		"run with dry_run=true and show the user the changes first")
	errMCPRotationServer = errors.New("server is required: the server's name or host from nextdeploy.yml")
	errMCPRotationProd   = errors.New("refusing to change which servers get production traffic " +
		"without confirm_production=true; ask the user first")
)

const lbOnlyDesc = "VPS with ingress.type: cloudflare_lb only. "

func mcpIngressStatusTool() mcpTool {
	return mcpTool{
		Name: mcpToolIngressStatus,
		Description: lbOnlyDesc + "Reads the Cloudflare load balancer by running `nextdeploy ingress status --json`: " +
			"{zone, monitor, pool, load_balancer}. pool.origins lists every server with enabled=false " +
			"for a drained one; a null resource hasn't been created yet (run nextdeploy_ingress_apply).",
		InputSchema: objSchema(map[string]any{mcpArgProjectDir: strProp(projectDirDesc)}),
		Annotations: &mcpToolAnnotations{
			Title:           "Load balancer status",
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  true,
			OpenWorldHint:   true,
		},
	}
}

func mcpIngressApplyTool() mcpTool {
	return mcpTool{
		Name: mcpToolIngressApply,
		Description: lbOnlyDesc + "Makes the Cloudflare load balancer match nextdeploy.yml (health monitor, " +
			"pool with every server, proxied load balancer; with tls_challenge: origin_ca the Origin CA certificate " +
			"on each server) by running `nextdeploy ingress apply --json`. Returns {dry_run, zone, changes, " +
			"certificates, error}. Always run dry_run=true first and show the user the changes; " +
			"dry_run=false also needs confirm=true.",
		InputSchema: objSchema(map[string]any{
			mcpArgDryRun: boolProp("Required. true: only report what would change. " +
				"false: apply (needs confirm=true)."),
			mcpArgConfirm: boolProp("Must be true when dry_run is false. " +
				"Only set it after the user approved the changes the dry run showed."),
			mcpArgRotateCert: boolProp("Issue a new Origin CA certificate and install it on every server."),
			mcpArgProjectDir: strProp(projectDirDesc),
		}, mcpArgDryRun),
		Annotations: &mcpToolAnnotations{
			Title:           "Apply load balancer",
			ReadOnlyHint:    false,
			DestructiveHint: true, // it changes the load balancer that serves production.
			IdempotentHint:  true,
			OpenWorldHint:   true,
		},
	}
}

func mcpRotationTool(name, title, description string) mcpTool {
	return mcpTool{
		Name:        name,
		Description: description,
		InputSchema: objSchema(map[string]any{
			mcpArgServer: strProp("The server, by its name or host in nextdeploy.yml."),
			mcpArgConfirmProduction: boolProp("Must be true: the load balancer serves production. " +
				"Only set it after the user approved this."),
			mcpArgProjectDir: strProp(projectDirDesc),
		}, mcpArgServer, mcpArgConfirmProduction),
		Annotations: &mcpToolAnnotations{
			Title:           title,
			ReadOnlyHint:    false,
			DestructiveHint: true, // it changes which servers get production traffic.
			IdempotentHint:  true,
			OpenWorldHint:   true,
		},
	}
}

func mcpDrainTool() mcpTool {
	return mcpRotationTool(mcpToolDrain, "Drain a server", lbOnlyDesc+
		"Takes one server out of the Cloudflare load balancer (it gets no new requests) by running "+
		"`nextdeploy drain <server> --json`: {server, in_rotation}. Refuses to drain the last server in rotation. "+
		"Put it back with nextdeploy_undrain.")
}

func mcpUndrainTool() mcpTool {
	return mcpRotationTool(mcpToolUndrain, "Undrain a server", lbOnlyDesc+
		"Puts a drained server back into the Cloudflare load balancer by running "+
		"`nextdeploy undrain <server> --json`: {server, in_rotation}.")
}

func (s *mcpServer) runIngressStatusTool(ctx context.Context, dir string, _ toolArgs) (payload any, isErr bool) {
	res := s.runCLI(ctx, dir, mcpQueryTimeout, ingressCmdName, cmdStatus, flagJSON)
	if res.ExitCode == 0 {
		if status, ok := extractJSON(res.Stdout); ok {
			return status, false
		}
	}

	return res.toPayload(), true
}

func (s *mcpServer) runIngressApplyTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	argv, err := mcpIngressApplyArgv(args)
	if err != nil {
		return toolError(err.Error())
	}

	if !args.boolean(mcpArgDryRun, true) {
		err = s.confirmWithUser(ctx, "An agent wants to change the PRODUCTION Cloudflare load balancer "+
			"(project "+dir+"). Allow it?")
		if err != nil {
			return toolError(err.Error())
		}
	}

	res := s.runCLI(ctx, dir, mcpRollbackTimeout, argv...)
	// A failed apply still prints its report (what changed, which
	// certificate failed): return it, flagged as an error.
	if report, ok := extractJSON(res.Stdout); ok {
		return report, res.ExitCode != 0
	}

	return res.toPayload(), true
}

// mcpIngressApplyArgv requires an explicit dry_run, and confirm to apply.
func mcpIngressApplyArgv(args toolArgs) ([]string, error) {
	dryRun, set := args[mcpArgDryRun].(bool)
	if !set {
		return nil, errMCPIngressDryRun
	}

	argv := []string{ingressCmdName, applyCmdName, flagJSON}
	if dryRun {
		argv = append(argv, "--dry-run")
	} else if !args.boolean(mcpArgConfirm, false) {
		return nil, errMCPIngressConfirm
	}

	if args.boolean(mcpArgRotateCert, false) {
		argv = append(argv, "--rotate-cert")
	}

	return argv, nil
}

func (s *mcpServer) runDrainTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	return s.runRotation(ctx, dir, args, drainCmdName)
}

func (s *mcpServer) runUndrainTool(ctx context.Context, dir string, args toolArgs) (payload any, isErr bool) {
	return s.runRotation(ctx, dir, args, undrainCmdName)
}

// runRotation runs `drain` or `undrain` for one validated server.
func (s *mcpServer) runRotation(ctx context.Context, dir string, args toolArgs, action string) (any, bool) {
	server, err := serverArg(args)
	if err != nil {
		return toolError(err.Error())
	}

	if server == "" {
		return toolError(errMCPRotationServer.Error())
	}

	if !args.boolean(mcpArgConfirmProduction, false) {
		return toolError(errMCPRotationProd.Error())
	}

	err = s.confirmWithUser(ctx, "An agent wants to "+action+" server "+server+
		" in the PRODUCTION load balancer (project "+dir+"). Allow it?")
	if err != nil {
		return toolError(err.Error())
	}

	// "--" ends the flags: the server is a positional argument.
	res := s.runCLI(ctx, dir, mcpQueryTimeout, action, flagJSON, "--", server)
	if res.ExitCode == 0 {
		if report, ok := extractJSON(res.Stdout); ok {
			return report, false
		}
	}

	return res.toPayload(), true
}
