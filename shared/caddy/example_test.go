package caddy_test

import (
	"fmt"
	"net/netip"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// ExampleBanSnippet renders the fail2ban ban file Caddy imports. The output
// is canonical: addresses are unmapped, sorted and deduplicated, so the same
// set always renders the same bytes and an unchanged ban list never reloads
// Caddy.
func ExampleBanSnippet() {
	fmt.Print(caddy.BanSnippet([]netip.Addr{
		netip.MustParseAddr("203.0.113.9"),
		netip.MustParseAddr("::ffff:192.0.2.1"),
		netip.MustParseAddr("203.0.113.9"),
	}))
	// Output:
	// # Managed by nextdeployd caddy-ban (fail2ban). Do not edit: it is rewritten on every ban.
	// (nextdeploy_bans) {
	// 	@nextdeploy_banned client_ip 192.0.2.1 203.0.113.9
	// 	invoke @nextdeploy_banned nextdeploy_banned
	// }
	//
	// &(nextdeploy_banned) {
	// 	respond "Forbidden" 403
	// }
}
