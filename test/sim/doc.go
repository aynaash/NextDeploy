//go:build sim

// Package sim is the multi-server simulator: the real nextdeploy CLI and
// nextdeployd against Docker "VPS" nodes behind a Cloudflare stand-in, a
// cloud load balancer, or nothing, while simulated browser tabs count what a
// visitor would see. Run it with `mage sim <scenario|all>`; it never runs
// without the sim build tag. The plan is md/learning/vps-fixes/SIMULATION-PLAN.md.
package sim
