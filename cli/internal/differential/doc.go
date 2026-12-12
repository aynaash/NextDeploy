//go:build differential

// Package differential is NextDeploy's differential behavior test for the
// Cloudflare target. Next's own server is the oracle: the same build of the
// project's site (frontend/) runs under `next start` (the reference) and as
// the Worker `ship` would upload, run locally in workerd (the target). Every
// scenario sends the same requests to both and compares status, headers,
// normalized bodies (React Flight rows for pages) and caching behavior.
//
// Each difference is explained in test/differential/allowlist.json, either
// as intended (with the reason) or as a known bug written up in
// md/atlas/differential-findings.json. Anything else fails the run, and so
// do known bugs unless DIFF_ALLOW_KNOWN_BUGS=1.
//
// Run it from the repo root (workerd comes from the root devDependencies):
//
//	go test -tags=differential -count=1 -v -timeout=40m ./cli/internal/differential/
//
// Results go to test/differential/out (report.txt, report.json, bodies/).
// Environment:
//
//	DIFF_TARGET_URL        a preview deploy instead of local workerd (needs DIFF_AUTH_SECRET; never nextdeploy.org)
//	DIFF_REFERENCE_URL     an already running reference
//	DIFF_REUSE=1           reuse the staged release in out/cf and frontend/.next;
//	                       ISR checks can fail, as next start kept the last run's pages
//	DIFF_ONLY              regexp of scenario names to run
//	DIFF_NETWORK=1         also fetch a remote image from the internet
//	DIFF_ISR_WAIT_SECONDS  how long the ISR scenario waits for its window (default 32)
//	DIFF_HOLD              keep both servers up this many seconds after the run
//	WORKERD_BIN            workerd binary (default node_modules/.bin/workerd)
package differential
