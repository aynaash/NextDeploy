package prepare

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// Who the firewall lets reach 80 and 443.
//
// With app.behind_cloudflare, only Cloudflare's edges may connect. Anyone who
// finds the origin IP could otherwise skip Cloudflare's WAF and DDoS
// protection by connecting to it directly. Without it, 80 and 443 are open to
// everyone. The ranges come from caddy.CloudflareProxyRanges, the list Caddy
// trusts CF-Connecting-IP from, so the firewall and Caddy cannot disagree.
//
// With ingress.type: external, only the provider load balancer's addresses
// (ingress.trusted_proxies, the list Caddy trusts X-Forwarded-For from) may
// connect, the same way.
//
// Re-running prepare converges both ways. The new rules are added first and
// the rules of the other mode are removed after, so 80 and 443 are never
// closed to Cloudflare while the script runs. SSH rules are never touched.

// WebAccess says who may reach 80 and 443, and so how fail2ban bans. It is
// app.behind_cloudflare, sent by the CLI as --behind-cloudflare=true|false.
type WebAccess int

const (
	// WebAccessKeep is no --behind-cloudflare at all, which is what a CLI
	// from before the flag sends: the host keeps the mode the last prepare
	// left (see resolveWebAccess), so an old CLI cannot reopen a locked host.
	// A fresh host gets WebAccessAnywhere.
	WebAccessKeep WebAccess = iota
	// WebAccessAnywhere: 80/443 open to all, fail2ban bans in the firewall.
	WebAccessAnywhere
	// WebAccessCloudflare: 80/443 from Cloudflare only, fail2ban bans in Caddy.
	WebAccessCloudflare
	// WebAccessProxies: 80/443 from the load balancer only
	// (ingress.trusted_proxies), fail2ban bans in Caddy and never bans the
	// load balancer.
	WebAccessProxies
)

const (
	protoTCP = "tcp"
	protoUDP = "udp"

	// ufwAnyAddress is ufw's "any address" in the full rule syntax.
	ufwAnyAddress = "any"

	// The comments mark the ufw rules prepare owns. A rule without one of
	// them is the operator's and is never deleted.
	ufwCommentHTTP    = "http (nextdeploy)"
	ufwCommentHTTPS   = "https (nextdeploy)"
	ufwCommentHTTP3   = "http3 (nextdeploy)"
	ufwCommentCFWeb   = "web via cloudflare (nextdeploy)"
	ufwCommentCFHTTP3 = "http3 via cloudflare (nextdeploy)"
	ufwCommentLBWeb   = "web via load balancer (nextdeploy)"
	ufwCommentLBHTTP3 = "http3 via load balancer (nextdeploy)"

	// ufwDefaultsPath says whether ufw manages IPv6 (IPV6=yes).
	ufwDefaultsPath = "/etc/default/ufw"
	// ufwAddedHeader is the first line of `ufw show added`.
	ufwAddedHeader = "Added user rules"
	// ufwShortForm is the token count of `ufw allow 80/tcp`.
	ufwShortForm = 1
	// ufwMinFields is "ufw allow" plus at least one token.
	ufwMinFields = 3
	// ufwRulesPerRange is one tcp 80,443 rule and one udp 443 rule.
	ufwRulesPerRange = 2

	// firewalld ipsets holding Cloudflare's ranges, one per address family.
	// The names mark them as prepare's.
	firewalldIPSet4 = "nextdeploy-cf4"
	firewalldIPSet6 = "nextdeploy-cf6"
	// firewalld ipsets holding the load balancer's addresses
	// (WebAccessProxies).
	firewalldLBSet4 = "nextdeploy-lb4"
	firewalldLBSet6 = "nextdeploy-lb6"

	// firewalldPermanentIPSets lists the permanent ipsets whether or not
	// firewalld is running.
	firewalldPermanentIPSets = "firewall-cmd --permanent --get-ipsets 2>/dev/null || firewall-offline-cmd --get-ipsets"

	firewalldServiceHTTP  = "http"
	firewalldServiceHTTPS = "https"
	firewalldPortHTTP3    = "443/udp"
)

// ufwRule is one ufw allow rule for web traffic. from is "" for anywhere.
type ufwRule struct {
	from    string
	port    string
	proto   string
	comment string
}

// key identifies the rule the way ufw matches it: everything but the comment.
func (r ufwRule) key() string {
	return r.from + " " + r.port + "/" + r.proto
}

// spec is the rule as `ufw allow` and `ufw delete allow` take it, without the
// comment: ufw deletes a matching rule whatever its comment when none is given.
func (r ufwRule) spec() string {
	if r.from == "" {
		return r.port + "/" + r.proto
	}

	return "from " + r.from + " to any port " + r.port + " proto " + r.proto
}

// ufwWebRules are the web rules prepare wants. ranges is what may connect
// in an allowlist mode, as ufw can take it on this host (see
// ufwAllowRanges): Cloudflare's ranges, or the load balancer's.
func ufwWebRules(access WebAccess, ranges []string) []ufwRule {
	switch access {
	case WebAccessCloudflare:
		return ufwAllowlistRules(ranges, ufwCommentCFWeb, ufwCommentCFHTTP3)
	case WebAccessProxies:
		return ufwAllowlistRules(ranges, ufwCommentLBWeb, ufwCommentLBHTTP3)
	case WebAccessKeep, WebAccessAnywhere:
		return []ufwRule{
			{from: "", port: "80", proto: protoTCP, comment: ufwCommentHTTP},
			{from: "", port: "443", proto: protoTCP, comment: ufwCommentHTTPS},
			{from: "", port: "443", proto: protoUDP, comment: ufwCommentHTTP3},
		}
	}

	return nil
}

// ufwAllowlistRules admit 80/443 (and HTTP/3) from each range only.
func ufwAllowlistRules(ranges []string, webComment, http3Comment string) []ufwRule {
	rules := make([]ufwRule, 0, ufwRulesPerRange*len(ranges))

	for _, cidr := range ranges {
		rules = append(rules,
			ufwRule{from: cidr, port: "80,443", proto: protoTCP, comment: webComment},
			ufwRule{from: cidr, port: "443", proto: protoUDP, comment: http3Comment},
		)
	}

	return rules
}

// ufwAllowRanges is what may reach 80/443 under web, as ufw can take it on
// this host: Cloudflare's ranges or the load balancer's, without the IPv6
// ones when ufw does not manage IPv6 (it leaves IPv6 alone then).
func ufwAllowRanges(host Host, web webPolicy) []string {
	if web.access == WebAccessProxies {
		if ufwIPv6Enabled(host) {
			return slices.Clone(web.proxies)
		}

		return slices.DeleteFunc(slices.Clone(web.proxies), isIPv6Range)
	}

	return ufwCloudflareRanges(host)
}

// ufwCloudflareRanges is Cloudflare's ranges, without the IPv6 ones when ufw
// does not manage IPv6: ufw rejects an IPv6 rule then, which would fail the
// whole script.
func ufwCloudflareRanges(host Host) []string {
	ranges := caddy.CloudflareProxyRanges()
	if ufwIPv6Enabled(host) {
		return ranges
	}

	return slices.DeleteFunc(ranges, isIPv6Range)
}

func isIPv6Range(cidr string) bool { return strings.Contains(cidr, ":") }

// managedUFWWebComments are the comments of every web rule any version of
// prepare has added.
func managedUFWWebComments() []string {
	return []string{
		ufwCommentHTTP, ufwCommentHTTPS, ufwCommentHTTP3, ufwCommentCFWeb, ufwCommentCFHTTP3,
		ufwCommentLBWeb, ufwCommentLBHTTP3,
	}
}

// managedUFWWebRules reads `ufw show added` and returns the web rules prepare
// added. A line it cannot parse is skipped, so a rule it does not understand
// is never deleted.
func managedUFWWebRules(added string) []ufwRule {
	var rules []ufwRule

	for line := range strings.SplitSeq(added, "\n") {
		rule, ok := parseUFWAdded(strings.TrimSpace(line))
		if ok && slices.Contains(managedUFWWebComments(), rule.comment) {
			rules = append(rules, rule)
		}
	}

	return rules
}

// parseUFWAdded parses one `ufw show added` line, in the two forms ufw prints:
// "ufw allow 80/tcp comment '…'" and
// "ufw allow from 173.245.48.0/20 to any port 80,443 proto tcp comment '…'".
func parseUFWAdded(line string) (ufwRule, bool) {
	rule := ufwRule{from: "", port: "", proto: "", comment: ""}

	body, comment, hasComment := strings.Cut(line, " comment '")
	if hasComment {
		rule.comment = strings.TrimSuffix(comment, "'")
	}

	fields := strings.Fields(body)
	if len(fields) < ufwMinFields || fields[0] != "ufw" || fields[1] != "allow" {
		return rule, false
	}

	fields = fields[2:]
	if len(fields) == ufwShortForm {
		port, proto, found := strings.Cut(fields[0], "/")
		rule.port, rule.proto = port, proto

		return rule, found && port != "" && proto != ""
	}

	return parseUFWFullForm(rule, fields)
}

// parseUFWFullForm parses the keyword/value pairs of a full-syntax rule. Only
// "to any" is accepted: prepare never adds a rule for one destination.
func parseUFWFullForm(rule ufwRule, fields []string) (ufwRule, bool) {
	if len(fields)%2 != 0 {
		return rule, false
	}

	for i := 0; i < len(fields); i += 2 {
		var ok bool

		rule, ok = withUFWField(rule, fields[i], fields[i+1])
		if !ok {
			return rule, false
		}
	}

	return rule, rule.port != "" && rule.proto != ""
}

// withUFWField records one keyword/value pair of a full-syntax rule, and
// reports whether the pair is one prepare could have written.
func withUFWField(rule ufwRule, keyword, value string) (ufwRule, bool) {
	switch keyword {
	case "from":
		if value != ufwAnyAddress {
			rule.from = value
		}
	case "to":
		return rule, value == ufwAnyAddress
	case "port":
		rule.port = value
	case "proto":
		rule.proto = value
	default:
		return rule, false
	}

	return rule, true
}

// staleUFWWebRules are the web rules prepare added that it no longer wants:
// another mode's rules, or a range Cloudflare (or the config) has dropped.
func staleUFWWebRules(added string, wanted []ufwRule) []ufwRule {
	keep := make(map[string]bool, len(wanted))
	for _, rule := range wanted {
		keep[rule.key()] = true
	}

	var stale []ufwRule

	for _, rule := range managedUFWWebRules(added) {
		if !keep[rule.key()] {
			stale = append(stale, rule)
		}
	}

	return stale
}

// ufwWebConverged reports whether the web rules prepare added are exactly
// the wanted ones.
func ufwWebConverged(added string, wanted []ufwRule) bool {
	have := make(map[string]bool)
	for _, rule := range managedUFWWebRules(added) {
		have[rule.key()] = true
	}

	if len(have) != len(wanted) {
		return false
	}

	for _, rule := range wanted {
		if !have[rule.key()] {
			return false
		}
	}

	return true
}

// ufwIPv6Enabled reports whether ufw manages IPv6 (Debian and Ubuntu ship
// IPV6=yes). An unreadable file counts as no: adding an IPv6 rule to a ufw
// without IPv6 fails the whole script.
func ufwIPv6Enabled(host Host) bool {
	data, err := host.ReadFile(ufwDefaultsPath)
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.ReplaceAll(strings.TrimSpace(line), `"`, "") == "IPV6=yes" {
			return true
		}
	}

	return false
}

// ufwAddedRules runs `ufw show added`, which lists the rules ufw keeps
// whether or not it is active.
func ufwAddedRules(host Host) (string, error) {
	out, err := host.Run("ufw", "show", "added")
	if err != nil {
		return "", fmt.Errorf("ufw show added: %w", err)
	}

	if !strings.Contains(out, ufwAddedHeader) {
		return "", fmt.Errorf("%w: %q", errUnexpectedUFW, strings.TrimSpace(out))
	}

	return out, nil
}

// firewalldIPSet is one ipset of allowed ranges in one address family.
type firewalldIPSet struct {
	name   string
	family string // rich rule family: ipv4 or ipv6.
	inet   string // ipset option family: inet or inet6.
	ranges []string
}

// firewalldIPSets are the ipsets of Cloudflare's ranges.
func firewalldIPSets() []firewalldIPSet {
	return splitIPSets(firewalldIPSet4, firewalldIPSet6, caddy.CloudflareProxyRanges())
}

// firewalldSetsFor are the ipsets web admits 80/443 from: Cloudflare's, or
// the load balancer's. None when 80/443 are open to all.
func firewalldSetsFor(web webPolicy) []firewalldIPSet {
	switch web.access {
	case WebAccessCloudflare:
		return firewalldIPSets()
	case WebAccessProxies:
		return splitIPSets(firewalldLBSet4, firewalldLBSet6, web.proxies)
	case WebAccessKeep, WebAccessAnywhere:
		return nil
	}

	return nil
}

// firewalldManagedSets is every ipset any mode of prepare creates, empty.
func firewalldManagedSets() []firewalldIPSet {
	cloudflare := splitIPSets(firewalldIPSet4, firewalldIPSet6, nil)

	return append(cloudflare, splitIPSets(firewalldLBSet4, firewalldLBSet6, nil)...)
}

// splitIPSets puts ranges into an IPv4 and an IPv6 ipset.
func splitIPSets(name4, name6 string, ranges []string) []firewalldIPSet {
	ipv4 := firewalldIPSet{name: name4, family: "ipv4", inet: "inet", ranges: nil}
	ipv6 := firewalldIPSet{name: name6, family: "ipv6", inet: "inet6", ranges: nil}

	for _, cidr := range ranges {
		if isIPv6Range(cidr) {
			ipv6.ranges = append(ipv6.ranges, cidr)
		} else {
			ipv4.ranges = append(ipv4.ranges, cidr)
		}
	}

	return []firewalldIPSet{ipv4, ipv6}
}

// richRules are the rules that admit web traffic from the ipset, in the form
// `firewall-cmd --list-rich-rules` prints them.
func (set firewalldIPSet) richRules() []string {
	source := `rule family="` + set.family + `" source ipset="` + set.name + `" `

	return []string{
		source + `service name="http" accept`,
		source + `service name="https" accept`,
		source + `port port="443" protocol="udp" accept`,
	}
}

// firewalldWebScript is the part of firewalldScript that sets who reaches
// 80 and 443. $FW is firewall-cmd --permanent or firewall-offline-cmd, so
// nothing changes on the running firewall until the reload at the end, and
// the reload swaps the whole rule set at once.
func firewalldWebScript(web webPolicy) string {
	sets := firewalldSetsFor(web)
	if len(sets) == 0 {
		return firewalldOpenScript()
	}

	var script strings.Builder

	for _, set := range sets {
		fmt.Fprintf(&script, "$FW --get-ipsets | grep -qw %s || $FW --new-ipset=%s --type=hash:net --option=family=%s\n",
			set.name, set.name, set.inet)
		// Empty the set and refill it, so a range Cloudflare dropped goes too.
		fmt.Fprintf(&script, "for entry in $($FW --ipset=%s --get-entries); do\n"+
			"  $FW --ipset=%s --remove-entry=\"$entry\"\ndone\n", set.name, set.name)

		for _, cidr := range set.ranges {
			fmt.Fprintf(&script, "$FW --ipset=%s --add-entry=%s\n", set.name, cidr)
		}

		for _, rule := range set.richRules() {
			fmt.Fprintf(&script, "$FW --add-rich-rule='%s'\n", rule)
		}
	}

	for _, open := range []string{
		"service=" + firewalldServiceHTTP, "service=" + firewalldServiceHTTPS, "port=" + firewalldPortHTTP3,
	} {
		fmt.Fprintf(&script, "if $FW --query-%s >/dev/null; then $FW --remove-%s; fi\n", open, open)
	}

	script.WriteString(firewalldRemoveSetsScript(otherSets(sets)))

	return script.String()
}

// otherSets is every managed ipset not in keep: another mode's.
func otherSets(keep []firewalldIPSet) []firewalldIPSet {
	return slices.DeleteFunc(firewalldManagedSets(), func(set firewalldIPSet) bool {
		return slices.ContainsFunc(keep, func(kept firewalldIPSet) bool { return kept.name == set.name })
	})
}

// firewalldOpenScript opens 80/443 to all, then drops the rich rules and
// ipsets a behind_cloudflare or ingress.type external run left.
func firewalldOpenScript() string {
	var script strings.Builder

	// One item per call: firewall-cmd and firewall-offline-cmd both refuse
	// --add-port alongside --add-service ("not allowed with argument").
	for _, open := range []string{
		"service=" + firewalldServiceHTTP, "service=" + firewalldServiceHTTPS, "port=" + firewalldPortHTTP3,
	} {
		fmt.Fprintf(&script, "$FW --add-%s\n", open)
	}

	script.WriteString(firewalldRemoveSetsScript(firewalldManagedSets()))

	return script.String()
}

// firewalldRemoveSetsScript deletes sets, and the rich rules that use them,
// where they exist.
func firewalldRemoveSetsScript(sets []firewalldIPSet) string {
	var script strings.Builder

	for _, set := range sets {
		fmt.Fprintf(&script, "if $FW --get-ipsets | grep -qw %s; then\n", set.name)

		for _, rule := range set.richRules() {
			fmt.Fprintf(&script, "  if $FW --query-rich-rule='%s' >/dev/null; then $FW --remove-rich-rule='%s'; fi\n",
				rule, rule)
		}

		fmt.Fprintf(&script, "  $FW --delete-ipset=%s\nfi\n", set.name)
	}

	return script.String()
}

// firewalldWebConverged reports whether the running firewalld admits web
// traffic the way web wants. Any query that fails counts as not converged,
// so Apply runs.
func firewalldWebConverged(host Host, services, ports string, web webPolicy) bool {
	serviceList := strings.Fields(services)
	httpOpen := slices.Contains(serviceList, firewalldServiceHTTP)
	httpsOpen := slices.Contains(serviceList, firewalldServiceHTTPS)

	ipsets, err := host.Run("firewall-cmd", "--get-ipsets")
	if err != nil {
		return false
	}

	sets := firewalldSetsFor(web)

	hasStaleIPSet := slices.ContainsFunc(otherSets(sets), func(set firewalldIPSet) bool {
		return slices.Contains(strings.Fields(ipsets), set.name)
	})
	if hasStaleIPSet {
		return false
	}

	if len(sets) == 0 {
		return httpOpen && httpsOpen
	}

	if httpOpen || httpsOpen || slices.Contains(strings.Fields(ports), firewalldPortHTTP3) {
		return false
	}

	return firewalldAllowlistConverged(host, sets)
}

// firewalldAllowlistConverged reports whether every ipset in sets holds
// exactly its ranges and every rich rule that uses them is in place.
func firewalldAllowlistConverged(host Host, sets []firewalldIPSet) bool {
	richRules, err := host.Run("firewall-cmd", "--list-rich-rules")
	if err != nil {
		return false
	}

	for _, set := range sets {
		if !firewalldIPSetConverged(host, set, richRules) {
			return false
		}
	}

	return true
}

// firewalldIPSetConverged reports whether set holds exactly its ranges and
// every rich rule that uses it is in place.
func firewalldIPSetConverged(host Host, set firewalldIPSet, richRules string) bool {
	for _, rule := range set.richRules() {
		if !strings.Contains(richRules, rule) {
			return false
		}
	}

	entries, err := host.Run("firewall-cmd", "--ipset="+set.name, "--get-entries")
	if err != nil {
		return false
	}

	have := strings.Fields(entries)
	slices.Sort(have)

	want := slices.Clone(set.ranges)
	slices.Sort(want)

	return slices.Equal(have, want)
}
