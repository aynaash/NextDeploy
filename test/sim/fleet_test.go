//go:build sim

package sim

import "testing"

// Fleet scenarios (T3: HAProxy in front of web-01..03; T4: the edge with LB
// pools in front of web-01..03 + web-rocky). Each waits on the multi-server
// phase that makes it possible; a phase is done when its scenarios are
// unskipped and pass. The pass rules are SIMULATION-PLAN.md §4.

const (
	needsPhase2  = "needs phase 2 (fleet ship: `ship --all`, fleet release id, coordinated health gates)"
	needsPhase3  = "needs phase 3 (shared state: redis cache handler, static assets across nodes)"
	needsPhase4  = "needs phase 4 (traffic: edge LB pools, drain/undrain, cache rules)"
	needsLBTrust = "needs phase 4 + provider LB trust (trusted_proxies for the LB range)"
)

// TestS9_FleetShipUnderLoad: `ship --all` N -> N+1, 500 tabs, steady load.
// Pass: 0 visitor errors; all nodes end on one fleet release id; the
// mixed-version window is at most the sum of the health gates.
func TestS9_FleetShipUnderLoad(t *testing.T) {
	t.Skip(needsPhase2)
}

// TestS10_FleetHealthGateFails: like S9, but web-02's health gate fails
// (bad env injected). Pass: web-01 rolled back to N, web-03 never switched,
// exit non-zero, the report names web-02, 0 visitor errors.
func TestS10_FleetHealthGateFails(t *testing.T) {
	t.Skip(needsPhase2)
}

// TestS11_NodeDownBeforeShip: web-03 down before ship. Pass: refused without
// --allow-partial; with it, ships web-01/02 and reports web-03 skipped.
func TestS11_NodeDownBeforeShip(t *testing.T) {
	t.Skip(needsPhase2)
}

// TestS12_KillNodeMidTraffic: kill web-02 under load. Pass: the front door
// routes around it within its probe interval; visitor errors only for
// requests in flight at the kill.
func TestS12_KillNodeMidTraffic(t *testing.T) {
	t.Skip(needsPhase4)
}

// TestS13_FleetRollback: `rollback --all`. Pass: every node on the same
// previous release id.
func TestS13_FleetRollback(t *testing.T) {
	t.Skip(needsPhase2)
}

// TestS14_RevalidateTagAcrossNodes: revalidateTag on web-01. Pass: the ISR
// page is fresh on every node within 1 s (redis). Run once without redis to
// show the failure.
func TestS14_RevalidateTagAcrossNodes(t *testing.T) {
	t.Skip(needsPhase3)
}

// TestS15_SecretsSetAll: `secrets set --all`. Pass: every node's env
// checksum matches (status shows it).
func TestS15_SecretsSetAll(t *testing.T) {
	t.Skip(needsPhase2)
}

// TestS16_AddNodeAfterReleases: add web-04 after two releases, then ship.
// Pass: tabs on N-1 still get their chunks from web-04.
func TestS16_AddNodeAfterReleases(t *testing.T) {
	t.Skip(needsPhase3)
}

// TestS17_DrainShipUndrain: drain web-02, ship, undrain. Pass: no traffic
// reaches web-02 while drained (T4 edge pools).
func TestS17_DrainShipUndrain(t *testing.T) {
	t.Skip(needsPhase4)
}

// TestS18_ProviderLBWithFail2ban: T3 with fail2ban. Pass: the attacker is
// banned, the LB never is.
func TestS18_ProviderLBWithFail2ban(t *testing.T) {
	t.Skip(needsLBTrust)
}

// TestS19_EdgeHTMLCacheAcrossDeploy: cached HTML at the edge across a
// deploy. Pass: with default cache rules (static only) 0 errors; with HTML
// caching on, errors are counted and the docs' warning is proven.
func TestS19_EdgeHTMLCacheAcrossDeploy(t *testing.T) {
	t.Skip(needsPhase4)
}
