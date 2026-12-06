package daemon

import (
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// errInvalidDomainName is returned for a domain that is not RFC 1035 shaped.
var errInvalidDomainName = errors.New("invalid domain name format")

// daemonDomainNamePattern is basic RFC 1035 label validation: lowercase
// labels separated by dots, ending in an alphabetic TLD.
var daemonDomainNamePattern = regexp.MustCompile(`^([a-z0-9]+(-[a-z0-9]+)*\.)+[a-z]{2,}$`)

func resolveTool(name string) string {
	path, err := exec.LookPath(name)
	if err != nil {
		log.Printf("[daemon] Warning: could not resolve tool %s: %v", name, err)
		// Fallback to absolute paths commonly used.
		switch name {
		case "tar":
			return "/usr/bin/tar"
		case "find":
			return "/usr/bin/find"
		case "chown":
			return "/usr/bin/chown"
		case "chmod":
			return "/usr/bin/chmod"
		case "systemctl":
			return "/usr/bin/systemctl"
		case "caddy":
			return "/usr/bin/caddy"
		}

		return name
	}

	return path
}

// validateAppName delegates to the shared rule so the daemon and the CLI can
// never disagree about what a valid app identifier is — a divergence that
// previously let a name pass client-side and detonate here.
func validateAppName(name string) error {
	err := config.ValidateAppName(name)
	if err != nil {
		// Bare %w keeps the boxed message byte-identical: the CLI prints it as is.
		return fmt.Errorf("%w", err)
	}

	return nil
}

func validateDomain(domain string) error {
	if domain == "localhost" {
		return nil
	}

	if !daemonDomainNamePattern.MatchString(domain) {
		return errInvalidDomainName
	}

	return nil
}

func StringArg(args map[string]any, key string) (string, bool) {
	raw, found := args[key]
	if !found {
		return "", false
	}

	value, isString := raw.(string)

	return value, isString
}

func Coalesce(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}
