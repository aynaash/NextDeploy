package prepare

import (
	"errors"
	"io"
	"os"
)

// errNotRoot is RequireRoot's error. The second line is the fix, so the
// operator never has to look anything up.
var errNotRoot = errors.New("nextdeployd prepare must run as root — " +
	"it creates a system user and writes to /opt, /etc and /usr/local.\n" +
	"Re-run with: sudo nextdeployd prepare")

// Run provisions this machine and returns the report. It never panics on a
// failed step — the report carries the outcome so the caller can decide the
// exit code and print a summary.
//
// After locking a host to Cloudflare it lists the hostnames that must be
// proxied, since the firewall cuts off every other site on the host. After
// locking it to a load balancer it says which addresses still get in.
func Run(host Host, opts Options, out io.Writer) *Report {
	opts = resolveOptions(host, DetectPackageManager(host), opts)

	report := runPlan(host, Plan(host, opts), out)
	if opts.SkipHardening || opts.SkipFirewall || report.Failed() {
		return report
	}

	if opts.WebAccess == WebAccessCloudflare {
		printCloudflareNotice(host, out)
	}

	if opts.WebAccess == WebAccessProxies {
		live := newProgress(out)
		live.print(proxiesNotice(opts.TrustedProxies))
	}

	if (opts.WebAccess == WebAccessCloudflare || opts.WebAccess == WebAccessProxies) && ufwLeavesIPv6Open(host) {
		live := newProgress(out)
		live.print(ipv6OpenNotice)
	}

	return report
}

// runPlan prints the header, runs steps and prints the summary.
func runPlan(host Host, steps []Step, out io.Writer) *Report {
	live := newProgress(out)
	live.print("nextdeployd prepare — provisioning this host\n")

	pm := DetectPackageManager(host)
	if pm == PkgUnknown {
		live.print("  package manager: none detected (apt/dnf/yum) — package steps will fail\n")
	} else {
		live.printf("  package manager: %s\n", pm)
	}

	live.print("\n")

	report := RunSteps(host, steps, out)

	live.print("\n")
	live.print(report.Summary())

	return report
}

// RequireRoot reports an actionable error when prepare isn't running with the
// privileges it needs. Every step writes under /opt, /etc or /usr/local and
// creates a system user, so failing here beats failing halfway through with a
// pile of permission errors.
func RequireRoot() error {
	return requireUID(os.Geteuid())
}

// requireUID is RequireRoot with the effective uid injected, so both branches
// are testable without running the tests as root.
func requireUID(euid int) error {
	if euid == 0 {
		return nil
	}

	return errNotRoot
}
