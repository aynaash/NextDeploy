package cmd

// Files of the ingress commands, for the explain refs.
const (
	ingressGoFile        = "cli/cmd/ingress.go"
	ingressReconcileFile = "cli/internal/ingress/ingress.go"
	ingressOriginCAFile  = "cli/internal/ingress/originca.go"
)

// Step numbers of the ingress explanations.
const (
	ingressStepCreds = iota + 1
	ingressStepReconcile
	ingressStepCert
	ingressStepReport
)

// ingressCredsPhase is the first step of every ingress command.
func ingressCredsPhase() phase {
	return phase{
		Num:   ingressStepCreds,
		Title: "Load config + Cloudflare credentials",
		Narrative: "Reads nextdeploy.yml and refuses unless ingress.type is cloudflare_lb. The API token and " +
			"account id come from CLOUDFLARE_API_TOKEN / CLOUDFLARE_ACCOUNT_ID, then the credstore " +
			"(`nextdeploy creds set --provider cloudflare`), then ingress.account_id; the zone id from " +
			"CLOUDFLARE_ZONE_ID, then ingress.zone_id; without either, the zone is found through the API " +
			"from app.domain (shop.eu.example.com, then eu.example.com, then example.com). " +
			"The token needs Load Balancing: Monitors and Pools (account), Load Balancers (zone) and, " +
			"for origin_ca, SSL and Certificates (zone) edit rights, plus Zone: Read.",
		Ref:      ingressGoFile,
		Function: "resolveIngressCreds",
		Input:    "nextdeploy.yml, environment, credstore",
		Output:   "",
		Notes:    nil,
	}
}

func ingressExplanation() *explanation {
	return &explanation{
		Name:     ingressCmdName,
		Synopsis: "Create or update the Cloudflare load balancer in front of every server.",
		Summary: "`ingress apply` makes Cloudflare match nextdeploy.yml: one HTTPS health monitor " +
			"(ingress.health_path with app.domain as Host), one pool `nextdeploy-<app>` with every server as an " +
			"origin, and one proxied load balancer named app.domain. It is idempotent and only touches what it " +
			"created, found by name. `ingress status` shows the same resources and which servers are in rotation. " +
			"Cloudflare's health probes come from Cloudflare addresses, which the behind_cloudflare firewall " +
			"already admits.",
		Phases: []phase{
			ingressCredsPhase(),
			{
				Num:   ingressStepReconcile,
				Title: "Reconcile monitor → pool → load balancer",
				Narrative: "Each resource is created if missing and PATCHed if different (so dashboard-only " +
					"settings survive). A server added to nextdeploy.yml joins the pool in rotation; a removed " +
					"one leaves it; a drained server stays drained. --dry-run lists the changes and makes none.",
				Ref:      ingressReconcileFile,
				Function: "ingress.Reconcile",
				Input:    "",
				Output:   "[]ingress.Change",
				Notes:    nil,
			},
			{
				Num:   ingressStepCert,
				Title: "Origin CA certificate (tls_challenge: origin_ca)",
				Narrative: "Checks every server for /etc/nextdeploy/tls/<app>.crt and .key. If any lacks them " +
					"(or with --rotate-cert), generates an ECDSA key locally, sends only the CSR to Cloudflare's " +
					"Origin CA for a 15-year certificate covering app.domain and its www twin, and installs it over " +
					"SSH (crt 0644, key 0640 group caddy). Caddy uses it from the next `ship --all`. Set the " +
					"zone's SSL mode to Full (strict).",
				Ref:      ingressOriginCAFile,
				Function: "Cloudflare.IssueOriginCert",
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
			{
				Num:       ingressStepReport,
				Title:     "Print the result",
				Narrative: "Prints each change and each server's certificate action; --json prints the same as JSON.",
				Ref:       ingressGoFile,
				Function:  "printIngressApply",
				Input:     "",
				Output:    "stdout",
				Notes:     nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}

func drainExplanation() *explanation {
	return rotationExplanation(drainCmdName, "Take one server out of the Cloudflare load balancer.",
		"`drain <server>` disables that server's origin in the pool, so Cloudflare sends it no new requests "+
			"while you work on it. Draining the last server in rotation is refused. `ingress apply` never "+
			"puts a drained server back; `undrain` does. `ship --all` drains each server around its switch "+
			"by itself.")
}

func undrainExplanation() *explanation {
	return rotationExplanation(undrainCmdName, "Put a drained server back into the Cloudflare load balancer.",
		"`undrain <server>` enables that server's origin in the pool again. Use it after maintenance, or "+
			"when `ship --all` reports it could not put a server back.")
}

func rotationExplanation(name, synopsis, summary string) *explanation {
	return &explanation{
		Name:     name,
		Synopsis: synopsis,
		Summary:  summary,
		Phases: []phase{
			ingressCredsPhase(),
			{
				Num:   ingressStepReconcile,
				Title: "Edit one origin",
				Narrative: "Finds the server in nextdeploy.yml (by name or host), reads the pool, flips that " +
					"origin's enabled flag and PATCHes the pool's origins. The other origins keep their state.",
				Ref:      ingressReconcileFile,
				Function: "ingress.SetServerEnabled",
				Input:    "",
				Output:   "",
				Notes:    nil,
			},
		},
		SubPipeline: nil,
		DataFlow:    "",
	}
}
