package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/credstore"
)

// Command names, shared by Use and the explain text.
const (
	ingressCmdName = "ingress"
	drainCmdName   = "drain"
	undrainCmdName = "undrain"
)

const (
	// ingressTimeout bounds one ingress, drain or undrain run.
	ingressTimeout = 5 * time.Minute
	// ingressTLSDir is where the daemon looks for <app>.crt and <app>.key
	// (daemon/internal/daemon caddy_manager.go defaultTLSDir).
	ingressTLSDir = "/etc/nextdeploy/tls"
	// ingressCredstoreProvider is the credstore entry shared with the
	// serverless Cloudflare target.
	ingressCredstoreProvider = "cloudflare"
)

// Certificate actions in the apply report.
const (
	certPresent      = "present"
	certInstalled    = "installed"
	certWouldInstall = "would_install"
	certFailed       = "failed"
)

var (
	errIngressNotLB = errors.New("ingress.type is not cloudflare_lb in nextdeploy.yml: there is no load balancer " +
		"for NextDeploy to manage")
	errIngressToken = errors.New("cloudflare API token not found: set CLOUDFLARE_API_TOKEN or run " +
		"`nextdeploy creds set --provider cloudflare`")
	errIngressAccount = errors.New("cloudflare account id not found: set CLOUDFLARE_ACCOUNT_ID, " +
		"ingress.account_id, or account_id with `nextdeploy creds set --provider cloudflare`")
	errCertInstalls = errors.New("the origin certificate could not be installed on every server")
)

// ingressAPI is what the commands need from Cloudflare.
type ingressAPI interface {
	ingress.API
	ingress.ZoneAPI
	UseZone(zoneID string)
	IssueOriginCert(ctx context.Context, hostnames []string) (*ingress.OriginCert, error)
}

// ingressDeps are the commands' outside world; tests replace them.
type ingressDeps struct {
	loadConfig func() (*config.NextDeployConfig, error)
	getenv     func(string) string
	loadCreds  func(provider string) (map[string]string, error)
	newAPI     func(token, accountID, zoneID string) ingressAPI
	openSSH    func(target string) (sshDeploySession, error)
	out        io.Writer
}

func defaultIngressDeps(out io.Writer) ingressDeps {
	return ingressDeps{
		loadConfig: config.Load,
		getenv:     os.Getenv,
		loadCreds:  credstore.Load,
		newAPI: func(token, accountID, zoneID string) ingressAPI {
			return ingress.NewCloudflare(token, accountID, zoneID)
		},
		openSSH: defaultRemoteCommandDeps().openSSH,
		out:     out,
	}
}

// ingressCreds are the Cloudflare credentials of one run.
type ingressCreds struct {
	token, accountID, zoneID string
}

// resolveIngressCreds finds the token and account id in the environment,
// then the credstore, then nextdeploy.yml (the same order as the
// serverless Cloudflare target), and the zone id in the environment, then
// nextdeploy.yml. No zone id is fine: the zone is then found from the
// domain (see loadBalancer.useZone).
func resolveIngressCreds(cfg *config.NextDeployConfig, deps ingressDeps) (ingressCreds, error) {
	creds := ingressCreds{
		token:     deps.getenv("CLOUDFLARE_API_TOKEN"),
		accountID: deps.getenv("CLOUDFLARE_ACCOUNT_ID"),
		zoneID:    deps.getenv("CLOUDFLARE_ZONE_ID"),
	}

	if creds.token == "" || creds.accountID == "" {
		stored, err := deps.loadCreds(ingressCredstoreProvider)
		if err == nil {
			setIfEmpty(&creds.token, stored["api_token"])
			setIfEmpty(&creds.accountID, stored["account_id"])
		}
	}

	setIfEmpty(&creds.accountID, cfg.Ingress.AccountID)
	setIfEmpty(&creds.zoneID, cfg.Ingress.ZoneID)

	switch {
	case creds.token == "":
		return creds, errIngressToken
	case creds.accountID == "":
		return creds, errIngressAccount
	default:
		return creds, nil
	}
}

func setIfEmpty(dst *string, value string) {
	if *dst == "" {
		*dst = value
	}
}

// loadBalancer is nextdeploy.yml and the Cloudflare API of one run.
type loadBalancer struct {
	cfg    *config.NextDeployConfig
	api    ingressAPI
	zoneID string
}

// useZone resolves the zone of app.domain (an explicit zone id wins) and
// points the load balancer calls at it. Draining doesn't need it: pools
// belong to the account.
func (b *loadBalancer) useZone(ctx context.Context) (*ingress.Zone, error) {
	zone, err := ingress.ResolveZone(ctx, b.api, b.cfg.App.Domain.Name, b.zoneID)
	if err != nil {
		return nil, fmt.Errorf("cloudflare zone: %w", err)
	}

	b.api.UseZone(zone.ID)

	return zone, nil
}

// loadBalancer loads nextdeploy.yml and connects to Cloudflare.
func (deps ingressDeps) loadBalancer() (*loadBalancer, error) {
	cfg, err := deps.loadConfig()
	if err != nil {
		return nil, fmt.Errorf("load nextdeploy.yml: %w", err)
	}

	if !cfg.Ingress.LoadBalanced() {
		return nil, errIngressNotLB
	}

	creds, err := resolveIngressCreds(cfg, deps)
	if err != nil {
		return nil, err
	}

	return &loadBalancer{cfg: cfg, api: deps.newAPI(creds.token, creds.accountID, creds.zoneID), zoneID: creds.zoneID}, nil
}

// ingressDesired is the load balancer nextdeploy.yml asks for: every server
// by its name, at its host, probed as the load balancer's zone.
func ingressDesired(cfg *config.NextDeployConfig, zone string) *ingress.Desired {
	desired := &ingress.Desired{
		App: cfg.App.Name, Hostname: cfg.App.Domain.Name, HealthPath: cfg.Ingress.Health(),
		Affinity: cfg.Ingress.Affinity(), Zone: zone, Servers: nil,
	}

	for i := range cfg.Servers {
		desired.Servers = append(desired.Servers, ingress.Origin{
			Name: config.ServerLabel(&cfg.Servers[i]), Address: cfg.Servers[i].Host, Enabled: true,
		})
	}

	return desired
}

// newIngressCmd returns a fresh `ingress` command with apply and status.
func newIngressCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   ingressCmdName,
		Short: "Manage the Cloudflare load balancer in front of your servers (ingress.type: cloudflare_lb)",
		Long: `Create and update the Cloudflare load balancer in front of every server in nextdeploy.yml:
a health monitor, a pool with each server as an origin, and a proxied load balancer for app.domain.
With ingress.tls_challenge: origin_ca it also installs a Cloudflare Origin CA certificate on every server.`,
	}

	cmd.AddCommand(newIngressApplyCmd(), newIngressStatusCmd())
	registerExplain(cmd, ingressExplanation())

	return cmd
}

// ingressApplyOptions are the flags of `ingress apply`.
type ingressApplyOptions struct {
	dryRun     bool
	rotateCert bool
	jsonOut    bool
}

func newIngressApplyCmd() *cobra.Command {
	var opts ingressApplyOptions

	cmd := &cobra.Command{
		Use:   applyCmdName,
		Short: "Create or update the load balancer, its pool and health monitor",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), ingressTimeout)
			defer cancel()

			return runIngressApply(ctx, defaultIngressDeps(cmd.OutOrStdout()), opts)
		},
	}

	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "show what would change; change nothing")
	cmd.Flags().BoolVar(&opts.rotateCert, "rotate-cert", false,
		"issue a new Origin CA certificate and install it on every server, even where one is present")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "print the result as JSON")

	return cmd
}

// certResult is what happened to the Origin CA certificate on one server.
type certResult struct {
	Server string `json:"server"`
	// Action is present, installed, would_install or failed.
	Action string `json:"action"`
	Error  string `json:"error,omitempty"`
}

// ingressApplyReport is `ingress apply --json`.
type ingressApplyReport struct {
	DryRun       bool             `json:"dry_run"`
	Zone         *ingress.Zone    `json:"zone"`
	Changes      []ingress.Change `json:"changes"`
	Certificates []certResult     `json:"certificates,omitempty"`
	Error        string           `json:"error,omitempty"`
}

func runIngressApply(ctx context.Context, deps ingressDeps, opts ingressApplyOptions) error {
	balancer, err := deps.loadBalancer()
	if err != nil {
		return err
	}

	zone, err := balancer.useZone(ctx)
	if err != nil {
		return err
	}

	changes, err := ingress.Reconcile(ctx, balancer.api, ingressDesired(balancer.cfg, zone.Name), opts.dryRun)
	report := ingressApplyReport{
		DryRun: opts.dryRun, Zone: zone, Changes: changes, Certificates: nil, Error: "",
	}

	if err == nil && balancer.cfg.Ingress.OriginCA() {
		report.Certificates, err = installOriginCerts(ctx, deps, balancer, opts)
	}

	if err != nil {
		report.Error = err.Error()
	}

	var printErr error
	if opts.jsonOut {
		printErr = writeIngressJSON(deps.out, &report)
	} else {
		printErr = printIngressApply(deps.out, &report)
	}

	return errors.Join(err, printErr)
}

func printIngressApply(out io.Writer, report *ingressApplyReport) error {
	var text strings.Builder

	verb := "Changed"
	if report.DryRun {
		verb = "Would change"
	}

	if len(report.Changes) == 0 {
		text.WriteString("Load balancer: up to date.\n")
	}

	for _, change := range report.Changes {
		fmt.Fprintf(&text, "%s: %s %s: %s\n", verb, change.Action, change.Resource, change.Detail)
	}

	for _, cert := range report.Certificates {
		fmt.Fprintf(&text, "Origin certificate on %s: %s %s\n", cert.Server, cert.Action, cert.Error)
	}

	if slicesContainsAction(report.Certificates, certInstalled) {
		text.WriteString("The certificate takes effect on the next `nextdeploy ship --all`.\n")
	}

	_, err := io.WriteString(out, text.String())
	if err != nil {
		return fmt.Errorf("write result: %w", err)
	}

	return nil
}

func slicesContainsAction(certs []certResult, action string) bool {
	for _, cert := range certs {
		if cert.Action == action {
			return true
		}
	}

	return false
}

func writeIngressJSON(out io.Writer, value any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")

	err := enc.Encode(value)
	if err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}

	return nil
}

// installOriginCerts puts one Origin CA certificate on every server that has
// none (every server with --rotate-cert). One certificate is issued per run
// and shared: the key is generated here and only travels over SSH.
func installOriginCerts(
	ctx context.Context, deps ingressDeps, balancer *loadBalancer, opts ingressApplyOptions,
) ([]certResult, error) {
	cfg := balancer.cfg
	results := make([]certResult, len(cfg.Servers))
	needed := make([]int, 0, len(cfg.Servers))

	for idx := range cfg.Servers {
		results[idx] = certResult{Server: config.ServerLabel(&cfg.Servers[idx]), Action: certPresent, Error: ""}

		present, err := originCertPresent(ctx, deps, results[idx].Server, cfg.App.Name)
		if err != nil {
			results[idx].Action, results[idx].Error = certFailed, err.Error()

			continue
		}

		if !present || opts.rotateCert {
			results[idx].Action = certWouldInstall
			needed = append(needed, idx)
		}
	}

	if len(needed) == 0 || opts.dryRun {
		return results, failedCerts(results)
	}

	cert, err := balancer.api.IssueOriginCert(ctx, ingress.CertHostnames(cfg.App.Domain.Name))
	if err != nil {
		return results, fmt.Errorf("issue the origin certificate: %w", err)
	}

	for _, idx := range needed {
		results[idx].Action = certInstalled

		err = installOriginCert(ctx, deps, results[idx].Server, cfg.App.Name, cert)
		if err != nil {
			results[idx].Action, results[idx].Error = certFailed, err.Error()
		}
	}

	return results, failedCerts(results)
}

func failedCerts(results []certResult) error {
	var failed []string

	for _, result := range results {
		if result.Action == certFailed {
			failed = append(failed, result.Server+": "+result.Error)
		}
	}

	if len(failed) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %s", errCertInstalls, strings.Join(failed, "; "))
}

func originCertPaths(app string) (crt, key string) {
	return ingressTLSDir + "/" + app + ".crt", ingressTLSDir + "/" + app + ".key"
}

// onServer runs fn in an SSH session to server and closes it again; a
// failed close is part of the result.
func onServer(deps ingressDeps, server string, run func(session sshDeploySession) error) error {
	session, err := deps.openSSH(server)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	err = run(session)

	closeErr := session.CloseSSHConnection()
	if closeErr != nil {
		closeErr = fmt.Errorf("close the SSH connection: %w", closeErr)
	}

	return errors.Join(err, closeErr)
}

func originCertPresent(ctx context.Context, deps ingressDeps, server, app string) (bool, error) {
	crt, key := originCertPaths(app)
	present := false

	err := onServer(deps, server, func(session sshDeploySession) error {
		out, err := session.ExecuteCommand(ctx, server,
			"sudo test -s "+shellQuote(crt)+" && sudo test -s "+shellQuote(key)+" && echo present || echo missing", nil)
		if err != nil {
			return fmt.Errorf("check the certificate: %w", err)
		}

		present = strings.Contains(out, certPresent)

		return nil
	})

	return present, err
}

// installOriginCert writes the certificate (0644) and key (0640, group
// caddy, so Caddy can read it and nobody else) next to each other, then
// moves both into place.
func installOriginCert(ctx context.Context, deps ingressDeps, server, app string, cert *ingress.OriginCert) error {
	crt, key := originCertPaths(app)
	newCrt, newKey := shellQuote(crt+".new"), shellQuote(key+".new")
	writeTo := func(umask string) string { return "sudo sh -c " + shellQuote("umask "+umask+` && cat > "$1"`) + " sh " }

	return onServer(deps, server, func(session sshDeploySession) error {
		_, err := session.ExecuteCommandWithStdin(ctx, server,
			"sudo install -d -m 0755 "+ingressTLSDir+" && "+writeTo("022")+newCrt,
			strings.NewReader(cert.CertPEM), nil)
		if err != nil {
			return fmt.Errorf("write the certificate: %w", err)
		}

		_, err = session.ExecuteCommandWithStdin(ctx, server,
			writeTo("077")+newKey+" && sudo chgrp caddy "+newKey+" && sudo chmod 0640 "+newKey+
				" && sudo mv -f "+newKey+" "+shellQuote(key)+" && sudo mv -f "+newCrt+" "+shellQuote(crt),
			strings.NewReader(cert.KeyPEM), nil)
		if err != nil {
			return fmt.Errorf("write the key: %w", err)
		}

		return nil
	})
}

// ingressStatusReport is `ingress status --json`. A resource not created
// yet is null.
type ingressStatusReport struct {
	Zone         *ingress.Zone    `json:"zone"`
	Monitor      *ingress.Monitor `json:"monitor"`
	Pool         *ingress.Pool    `json:"pool"`
	LoadBalancer *ingress.LB      `json:"load_balancer"`
}

// ingressStatusOptions are the flags of `ingress status`.
type ingressStatusOptions struct {
	jsonOut bool
}

func newIngressStatusCmd() *cobra.Command {
	var opts ingressStatusOptions

	cmd := &cobra.Command{
		Use:   cmdStatus,
		Short: "Show the load balancer and which servers are in rotation",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), ingressTimeout)
			defer cancel()

			return runIngressStatus(ctx, defaultIngressDeps(cmd.OutOrStdout()), opts)
		},
	}

	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "print the status as JSON")

	return cmd
}

func runIngressStatus(ctx context.Context, deps ingressDeps, opts ingressStatusOptions) error {
	balancer, err := deps.loadBalancer()
	if err != nil {
		return err
	}

	app := balancer.cfg.App.Name

	var report ingressStatusReport

	report.Zone, err = balancer.useZone(ctx)
	if err != nil {
		return err
	}

	err = errors.Join(
		found(ctx, &report.Monitor, "find monitor", balancer.api.FindMonitor, ingress.MonitorDescription(app)),
		found(ctx, &report.Pool, "find pool", balancer.api.FindPool, ingress.PoolName(app)),
		found(ctx, &report.LoadBalancer, "find load balancer", balancer.api.FindLB, balancer.cfg.App.Domain.Name),
	)
	if err != nil {
		return err
	}

	if opts.jsonOut {
		return writeIngressJSON(deps.out, &report)
	}

	return printIngressStatus(deps.out, &report)
}

// found looks a resource up by name into dst; one not created yet leaves
// dst nil.
func found[T any](
	ctx context.Context, dst **T, what string, find func(context.Context, string) (*T, error), name string,
) error {
	value, err := find(ctx, name)
	if errors.Is(err, ingress.ErrNotFound) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	*dst = value

	return nil
}

func printIngressStatus(out io.Writer, report *ingressStatusReport) error {
	var text strings.Builder

	fmt.Fprintf(&text, "Zone: %s (%s)\n", report.Zone.Name, report.Zone.ID)

	if report.LoadBalancer == nil {
		text.WriteString("Load balancer: not created yet (run `nextdeploy ingress apply`)\n")
	} else {
		fmt.Fprintf(&text, "Load balancer: %s (proxied %t, session affinity %s)\n",
			report.LoadBalancer.Name, report.LoadBalancer.Proxied, report.LoadBalancer.Affinity)
	}

	if report.Monitor != nil {
		fmt.Fprintf(&text, "Health check: GET https://%s%s\n", report.Monitor.Host, report.Monitor.Path)
	}

	if report.Pool != nil {
		fmt.Fprintf(&text, "Pool %s:\n", report.Pool.Name)

		for _, origin := range report.Pool.Origins {
			state := "in rotation"
			if !origin.Enabled {
				state = "drained (put it back with `nextdeploy undrain " + origin.Name + "`)"
			}

			fmt.Fprintf(&text, "  %s (%s): %s\n", origin.Name, origin.Address, state)
		}
	}

	_, err := io.WriteString(out, text.String())
	if err != nil {
		return fmt.Errorf("write status: %w", err)
	}

	return nil
}

// newDrainCmd and newUndrainCmd take one server out of the load balancer
// and put it back.
func newDrainCmd() *cobra.Command {
	return newRotationCmd(drainCmdName,
		"Take one server out of the load balancer (ingress.type: cloudflare_lb)", drainExplanation())
}

func newUndrainCmd() *cobra.Command {
	return newRotationCmd(undrainCmdName,
		"Put a drained server back into the load balancer (ingress.type: cloudflare_lb)", undrainExplanation())
}

// newRotationCmd is drain or undrain (name).
func newRotationCmd(name, short string, expl *explanation) *cobra.Command {
	var jsonOut bool

	cmd := &cobra.Command{
		Use:   name + " <server>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), ingressTimeout)
			defer cancel()

			req := rotationRequest{target: args[0], action: name, jsonOut: jsonOut}

			return runSetRotation(ctx, defaultIngressDeps(cmd.OutOrStdout()), req)
		},
	}

	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the result as JSON")
	registerExplain(cmd, expl)

	return cmd
}

// rotationRequest is one drain (action drainCmdName) or undrain
// (undrainCmdName) of the server named target.
type rotationRequest struct {
	target, action string
	jsonOut        bool
}

// rotationReport is the --json output of drain and undrain.
type rotationReport struct {
	Server     string `json:"server"`
	InRotation bool   `json:"in_rotation"`
}

// runSetRotation drains or undrains one server, named by its name or host
// in nextdeploy.yml.
func runSetRotation(ctx context.Context, deps ingressDeps, req rotationRequest) error {
	target, action := req.target, req.action

	balancer, err := deps.loadBalancer()
	if err != nil {
		return err
	}

	selected, err := config.SelectServers(balancer.cfg.Servers, config.ServerSelection{Name: target, All: false})
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}

	server := config.ServerLabel(&selected[0])

	err = ingress.SetServerEnabled(ctx, balancer.api, balancer.cfg.App.Name, server, action == undrainCmdName)
	if err != nil {
		return fmt.Errorf("%s: %w", server, err)
	}

	if req.jsonOut {
		return writeIngressJSON(deps.out, &rotationReport{Server: server, InRotation: action == undrainCmdName})
	}

	message := server + " is back in rotation.\n"
	if action == drainCmdName {
		message = server + " is out of rotation: Cloudflare sends it no new requests. " +
			"Put it back with `nextdeploy undrain " + server + "`.\n"
	}

	_, err = io.WriteString(deps.out, message)
	if err != nil {
		return fmt.Errorf("write result: %w", err)
	}

	return nil
}

// lbTraffic is the load balancer as `ship --all` drains it.
type lbTraffic struct {
	api ingress.PoolAPI
	app string
}

func (t lbTraffic) Drain(ctx context.Context, server string) (bool, error) {
	wasIn, err := ingress.SwitchServer(ctx, t.api, t.app, server, false)
	if err != nil {
		return wasIn, fmt.Errorf("drain %s: %w", server, err)
	}

	return wasIn, nil
}

func (t lbTraffic) InRotation(ctx context.Context) ([]string, error) {
	enabled, err := ingress.InRotation(ctx, t.api, t.app)
	if err != nil {
		return nil, fmt.Errorf("load balancer pool: %w", err)
	}

	return enabled, nil
}

func (t lbTraffic) Undrain(ctx context.Context, server string) error {
	err := ingress.SetServerEnabled(ctx, t.api, t.app, server, true)
	if err != nil {
		return fmt.Errorf("undrain %s: %w", server, err)
	}

	return nil
}
