package config

import (
	"errors"
	"strings"
)

// Sentinel errors for choosing which servers[] entries a command acts on.
// Callers match them with errors.Is; `ship --json` uses
// ErrServerChoiceRequired to report stage "config" (a missing flag) rather
// than "connect" (a network failure).
var (
	// ErrServerChoiceRequired means nextdeploy.yml lists more than one server
	// and the command was not told which one to act on.
	ErrServerChoiceRequired = errors.New("more than one server configured")
	// ErrServerNotFound means --server named no configured server.
	ErrServerNotFound = errors.New("server not found in nextdeploy.yml")
	// ErrServerAllWithName means both --all and --server were given.
	ErrServerAllWithName = errors.New("cannot combine --all with --server")
)

// ServerSelection is what the operator asked a command to act on: the
// --server value (Name) and, for commands that support it, --all.
type ServerSelection struct {
	// Name is a server's name or host from nextdeploy.yml. Empty means "the
	// only server".
	Name string
	// All selects every configured server.
	All bool
}

// SelectServers returns the servers a command should act on:
//
//	Name != "": the one server whose name or host matches (case-insensitive)
//	All:        every server
//	neither:    the only server when there is exactly one; otherwise an error
//
// The last rule is deliberate. Quietly picking servers[0] is how a
// three-node config ends up with one updated node and two stale ones. A
// one-server config behaves exactly as before: no flag needed.
//
// Only the selected servers are validated, so an unset ${VPS_HOST_2} does
// not block a command aimed at the first server.
func SelectServers(servers []ServerConfig, sel ServerSelection) ([]ServerConfig, error) {
	sel.Name = strings.TrimSpace(sel.Name)

	if len(servers) == 0 {
		return nil, ErrNoServers
	}

	if sel.All && sel.Name != "" {
		return nil, newConfigError(ErrServerAllWithName,
			"cannot combine --all with --server; choose one target or all targets")
	}

	selected, err := pickServers(servers, sel)
	if err != nil {
		return nil, err
	}

	err = ValidateServers(selected)
	if err != nil {
		return nil, err
	}

	return selected, nil
}

// pickServers applies the SelectServers rules without validating the result.
// sel.Name is already trimmed.
func pickServers(servers []ServerConfig, sel ServerSelection) ([]ServerConfig, error) {
	switch {
	case sel.All:
		return servers, nil
	case sel.Name != "":
		for i := range servers {
			if strings.EqualFold(strings.TrimSpace(servers[i].Name), sel.Name) ||
				strings.EqualFold(strings.TrimSpace(servers[i].Host), sel.Name) {
				return []ServerConfig{servers[i]}, nil
			}
		}

		return nil, newConfigError(ErrServerNotFound,
			"server %q not found in nextdeploy.yml (configured: %s)", sel.Name, serverNames(servers))
	case len(servers) == 1:
		return servers, nil
	default:
		return nil, newConfigError(ErrServerChoiceRequired,
			"nextdeploy.yml lists %d servers (%s); choose one with --server, e.g. --server %s",
			len(servers), serverNames(servers), ServerLabel(&servers[0]))
	}
}

// serverNames lists the configured servers by name (host when unnamed),
// comma-separated, for messages that tell the operator what they can choose.
func serverNames(servers []ServerConfig) string {
	names := make([]string, 0, len(servers))
	for i := range servers {
		names = append(names, ServerLabel(&servers[i]))
	}

	return strings.Join(names, ", ")
}

// ServerLabel is the name a user types to pick srv: its name, else its host.
func ServerLabel(srv *ServerConfig) string {
	name := strings.TrimSpace(srv.Name)
	if name != "" {
		return name
	}

	return strings.TrimSpace(srv.Host)
}
