package config

import (
	"fmt"
	"strconv"
	"strings"
)

// NextDeploy runs on the latest runtime versions it has tested, and says so
// loudly when a config pins an older one. Bump these together with the CI
// toolchain (Node in .github/workflows, workerd in package.json).
const (
	// LatestLambdaNodeRuntime is the default Lambda runtime for bridge.js.
	// AWS lists nodejs26.x as supported; nodejs20.x has been deprecated since
	// 2026-04-30 (docs.aws.amazon.com/lambda/latest/dg/runtime-support-policy).
	LatestLambdaNodeRuntime = "nodejs26.x"

	// LatestCFCompatDate is the default Worker compatibility_date: the newest
	// date the latest stable wrangler's workerd (1.20261201.1) accepts. A
	// newer date fails to start on that binary.
	LatestCFCompatDate = "2026-12-01"

	// CFNodeCompatDefaultDate is the first compatibility_date on which workerd
	// enables Node.js compatibility without the nodejs_compat flag
	// (workerd 1.20261201.1: "nodejs_compat became the default as of 2026-08-04").
	CFNodeCompatDefaultDate = "2026-08-04"

	// Oldest Lambda Node major AWS still supports; older ones are deprecated.
	oldestSupportedLambdaNodeMajor = 22
	lambdaNodeRuntimePrefix        = "nodejs"
	lambdaNodeRuntimeSuffix        = ".x"
)

// The Caddy build every release ships (caddy-coraza_<version>_linux_<arch>
// .tar.gz, built by tools/caddybuild in the release workflow and installed
// by prepare). Caddy, xcaddy and every module are pinned here, in one place:
// a bump is a reviewed change, and the release's signed checksums.txt covers
// the result. Versions verified to build together with xcaddy on 2026-12-11.
const (
	// CaddyVersion is the Caddy release the build compiles
	// (github.com/caddyserver/caddy/v2, latest stable).
	CaddyVersion = "v2.11.9"
	// XcaddyVersion is the xcaddy that builds it.
	XcaddyVersion = "v0.4.7"
	// CorazaCaddyModule is the module the generated Caddy fragments require.
	// Every fragment carries a coraza_waf block and the main Caddyfile sets
	// `order coraza_waf first`, so a Caddy without it fails `caddy validate`
	// and blocks every deploy: the module is not optional.
	CorazaCaddyModule = "github.com/corazawaf/coraza-caddy/v2"
	// CorazaCaddyVersion pins CorazaCaddyModule.
	CorazaCaddyVersion = "v2.7.0"
	// CaddyDNSCloudflareModule lets Caddy answer ACME DNS-01 challenges
	// through Cloudflare's API (ssl_config.dns_provider: cloudflare), which an
	// app on several servers needs.
	CaddyDNSCloudflareModule = "github.com/caddy-dns/cloudflare"
	// CaddyDNSCloudflareVersion pins CaddyDNSCloudflareModule.
	CaddyDNSCloudflareVersion = "v0.2.4"
)

// CaddyModules pins every module the release's Caddy build compiles in, by
// Go module path. It must hold every caddy.DNSPlugins() entry;
// tools/caddybuild refuses to build otherwise.
func CaddyModules() map[string]string {
	return map[string]string{
		CorazaCaddyModule:        CorazaCaddyVersion,
		CaddyDNSCloudflareModule: CaddyDNSCloudflareVersion,
	}
}

// LambdaRuntimeAdvice returns a loud warning when runtime is older than
// LatestLambdaNodeRuntime, or "" when it is the latest, empty (the default
// applies) or not a nodejsNN.x runtime NextDeploy can judge.
func LambdaRuntimeAdvice(runtime string) string {
	major, ok := lambdaNodeMajor(runtime)
	if !ok {
		return ""
	}

	latest, _ := lambdaNodeMajor(LatestLambdaNodeRuntime)
	if major >= latest {
		return ""
	}

	if major < oldestSupportedLambdaNodeMajor {
		return fmt.Sprintf(
			"OUTDATED: serverless.runtime is %q, which AWS has DEPRECATED: it gets no security patches "+
				"and AWS will block updates to it. Set serverless.runtime to %q (or remove it to use the default); "+
				"`nextdeploy doctor --fix` sets it for you",
			runtime, LatestLambdaNodeRuntime)
	}

	return fmt.Sprintf(
		"OUTDATED: serverless.runtime is %q; NextDeploy is built and tested on %q. "+
			"Set serverless.runtime to %q (or remove it to use the default); `nextdeploy doctor --fix` sets it for you",
		runtime, LatestLambdaNodeRuntime, LatestLambdaNodeRuntime)
}

// CFCompatDateAdvice returns a loud warning when date is an older valid
// compatibility_date than LatestCFCompatDate, or "" otherwise. Malformed dates
// are rejected by validation, not here.
func CFCompatDateAdvice(date string) string {
	date = strings.TrimSpace(date)
	if date == "" || !cfCompatDateRe.MatchString(date) || date >= LatestCFCompatDate {
		return ""
	}

	return fmt.Sprintf(
		"OUTDATED: serverless.cloudflare.compatibility_date is %q; NextDeploy is built and tested on %q. "+
			"Older dates turn off Workers runtime features "+
			"(before 2025-08-15: no node:http; before 2025-09-15: no node:fs or node:os). "+
			"Set compatibility_date to %q (or remove it to use the default); `nextdeploy doctor --fix` sets it for you",
		date, LatestCFCompatDate, LatestCFCompatDate)
}

// CFNodeCompatIsDefault reports whether date is on or after the day workerd
// made Node.js compatibility the default, so no nodejs_compat flag is needed.
func CFNodeCompatIsDefault(date string) bool {
	date = strings.TrimSpace(date)

	return cfCompatDateRe.MatchString(date) && date >= CFNodeCompatDefaultDate
}

// lambdaNodeMajor parses the major version out of "nodejsNN.x".
func lambdaNodeMajor(runtime string) (int, bool) {
	rest, hasPrefix := strings.CutPrefix(strings.TrimSpace(runtime), lambdaNodeRuntimePrefix)
	if !hasPrefix {
		return 0, false
	}

	digits, hasSuffix := strings.CutSuffix(rest, lambdaNodeRuntimeSuffix)
	if !hasSuffix {
		return 0, false
	}

	major, err := strconv.Atoi(digits)
	if err != nil || major <= 0 {
		return 0, false
	}

	return major, true
}
