package caddy

import (
	"net/netip"
	"slices"
	"strings"
)

// fail2ban bans at the Caddy layer.
//
// A firewall ban matches the packet's source address. Behind Cloudflare that
// is always a Cloudflare edge, so a fail2ban ban on the visitor's IP never
// matches anything. Caddy knows the visitor's IP (client_ip, from
// CF-Connecting-IP), so the ban is enforced there: fail2ban runs
// `nextdeployd caddy-ban`, which rewrites BanFilePath and reloads Caddy.
//
// The main Caddyfile imports BanFilePath before the app fragments, and every
// generated site block starts with `import nextdeploy_bans`. The file always
// defines the snippet, so a host with no bans is still a valid config.

const (
	// BanFileName is the ban file's name, next to the main Caddyfile.
	BanFileName = "nextdeploy-bans.caddy"
	// BanFilePath is the ban file on a server.
	BanFilePath = "/etc/caddy/" + BanFileName
	// BanSnippetName is the snippet every generated site block imports.
	BanSnippetName = "nextdeploy_bans"
	// banRouteName is the named route a banned request is sent to. The
	// snippet uses invoke, not respond: invoke sorts before handle, so a ban
	// also covers the /_next/static handle that would otherwise win.
	banRouteName = "nextdeploy_banned"
)

// BanImportDirective is the main Caddyfile line that loads the ban file at
// path. It must come before the fragment import: Caddy resolves a snippet
// only if it was defined earlier in the file.
func BanImportDirective(path string) string {
	return "import " + path + "\n"
}

// BanSnippet renders the ban file for addrs. Invalid addresses are dropped
// and the rest are sorted and deduplicated, so the same set always renders
// the same bytes. With no addresses the snippet is empty, which Caddy accepts.
func BanSnippet(addrs []netip.Addr) string {
	var valid []netip.Addr

	for _, addr := range addrs {
		if addr.IsValid() {
			valid = append(valid, addr.Unmap())
		}
	}

	slices.SortFunc(valid, func(a, b netip.Addr) int { return a.Compare(b) })
	valid = slices.Compact(valid)

	var builder strings.Builder

	builder.WriteString("# Managed by nextdeployd caddy-ban (fail2ban). Do not edit: it is rewritten on every ban.\n")
	builder.WriteString("(" + BanSnippetName + ") {\n")

	if len(valid) > 0 {
		builder.WriteString("\t@" + banRouteName + " client_ip")

		for _, addr := range valid {
			builder.WriteString(" " + addr.String())
		}

		builder.WriteString("\n\tinvoke @" + banRouteName + " " + banRouteName + "\n")
	}

	builder.WriteString("}\n")

	if len(valid) > 0 {
		builder.WriteString("\n&(" + banRouteName + ") {\n\trespond \"Forbidden\" 403\n}\n")
	}

	return builder.String()
}

// EnsureBanImport adds banImport to a main Caddyfile that lacks it, right
// before fragmentImport so the snippet is defined before any site uses it.
// When fragmentImport is missing too, banImport is appended and the caller
// appends fragmentImport after it.
func EnsureBanImport(content, banImport, fragmentImport string) string {
	if strings.Contains(content, banImport) {
		return content
	}

	if before, after, found := strings.Cut(content, fragmentImport); found {
		return before + banImport + fragmentImport + after
	}

	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	return content + banImport
}
