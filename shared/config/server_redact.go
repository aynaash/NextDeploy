package config

import (
	"fmt"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// redactedSecret replaces a set credential when a ServerConfig is printed.
// An unset one stays empty, so the output still shows which ones are set.
const redactedSecret = "***"

// serverConfigView has ServerConfig's fields but none of its methods, so
// formatting it with %+v does not call String again.
type serverConfigView ServerConfig

// String formats the server entry with Password, SSHKey and KeyPassphrase
// replaced by "***". fmt calls it for %v and %s, also on each element of a
// []ServerConfig, so printing a server list cannot leak a credential.
func (s ServerConfig) String() string {
	return fmt.Sprintf("%+v", redactServer(&s))
}

// GoString is String for %#v.
//
// fmt only calls a value-receiver GoString on the elements of a
// []ServerConfig, so the receiver cannot be a pointer.
func (s ServerConfig) GoString() string { //nolint:gocritic // hugeParam: see the doc comment.
	return fmt.Sprintf("%#v", redactServer(&s))
}

// redactServer returns a copy of s with every set credential masked.
func redactServer(s *ServerConfig) serverConfigView {
	view := serverConfigView(*s)
	view.Password = maskSecret(view.Password)
	view.SSHKey = maskSecret(view.SSHKey)
	view.KeyPassphrase = maskSecret(view.KeyPassphrase)

	return view
}

// maskSecret returns "***" for a set value and "" for an unset one.
func maskSecret(value string) string {
	if value == "" {
		return ""
	}

	return redactedSecret
}

// RegisterServerSecrets adds every server's Password, SSHKey and
// KeyPassphrase to the sensitive registry, so the shared logger scrubs them
// from any message they end up in. Call it as soon as the servers are known,
// before anything can log them.
func RegisterServerSecrets(servers []ServerConfig) {
	for i := range servers {
		sensitive.RegisterCredential(servers[i].Password, servers[i].SSHKey, servers[i].KeyPassphrase)
	}
}
