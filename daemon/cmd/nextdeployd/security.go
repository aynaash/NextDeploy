//go:build !windows

package main

import (
	"context"
	"io"

	"github.com/aynaash/nextdeploy/v2/shared/hostsec"
)

// securityFlags are the security-check options.
type securityFlags struct {
	baselinePath string
	asJSON       bool
	accept       bool
	initOnly     bool
	verbose      bool
}

func (c *cli) parseSecurityFlags(args []string) (securityFlags, error) {
	flagSet := newFlagSet(cmdSecurityCheck, c.stderr)
	asJSON := flagSet.Bool("json", false, "Emit the report as JSON")
	accept := flagSet.Bool("accept", false, "After checking, record the current state as the expected baseline")
	initOnly := flagSet.Bool("init-baseline", false,
		"Record a baseline if none exists, then exit (used by prepare)")
	verbose := flagSet.Bool("verbose", false, "Also list passed checks")
	baselinePath := flagSet.String("baseline", hostsec.DefaultBaselinePath, "Baseline file")

	err := parseFlags(flagSet, args)
	if err != nil {
		return securityFlags{baselinePath: "", asJSON: false, accept: false, initOnly: false, verbose: false}, err
	}

	return securityFlags{
		baselinePath: *baselinePath,
		asJSON:       *asJSON,
		accept:       *accept,
		initOnly:     *initOnly,
		verbose:      *verbose,
	}, nil
}

// runSecurityCheck looks for signs of compromise on this host. It exits 0
// whenever the check itself ran, so the CLI can parse the JSON; the CLI
// turns the verdict into an exit code.
func (c *cli) runSecurityCheck(_ context.Context, args []string) error {
	opts, err := c.parseSecurityFlags(args)
	if err != nil {
		return err
	}

	if c.euid != 0 {
		return fail(errNeedsRoot,
			"security-check needs root (it reads sshd config, other users' keys and /proc): run with sudo")
	}

	sys := c.localSystem()

	geo, err := c.openGeo(c.geoDBPath)
	if err == nil {
		defer c.closeGeo(geo)

		sys.Country = func(ip string) string { return geo.Country(parseAddr(ip)) }
	}

	return c.checkHost(sys, &opts)
}

// checkHost runs the checks against the recorded baseline, recording one
// when there is none (or when --accept asks for it).
func (c *cli) checkHost(sys hostsec.System, opts *securityFlags) error {
	base, has, err := hostsec.LoadBaseline(opts.baselinePath)
	if err != nil {
		return fail(err, "Error: %v", err)
	}

	if opts.initOnly {
		if has {
			return nil
		}

		return c.initBaseline(opts.baselinePath, sys)
	}

	rep := hostsec.Run(sys, &hostsec.Options{
		Baseline:     base,
		HasBaseline:  has,
		IntegrityDir: "",
		AppsDir:      "",
		LoginWindow:  0,
	})

	if !has || opts.accept {
		baseline := hostsec.CollectBaseline(sys)

		err = hostsec.SaveBaseline(opts.baselinePath, &baseline)
		if err != nil {
			return fail(err, "Error saving baseline: %v", err)
		}

		rep.BaselineCreated = !has
		rep.BaselineAccepted = has && opts.accept
	}

	if opts.asJSON {
		return writeJSON(c.stdout, rep)
	}

	hostsec.Format(c.stdout, rep, hostsec.FormatOptions{Verbose: opts.verbose})

	return nil
}

// initBaseline records the first baseline (--init-baseline, run by prepare).
func (c *cli) initBaseline(path string, sys hostsec.System) error {
	baseline := hostsec.CollectBaseline(sys)

	err := hostsec.SaveBaseline(path, &baseline)
	if err != nil {
		return fail(err, "Error: %v", err)
	}

	c.stdout.printf("Security baseline recorded at %s\n", path)

	return nil
}

// closeGeo closes a read-only database; failure loses nothing, so it is a warning.
func (c *cli) closeGeo(geo io.Closer) {
	err := geo.Close()
	if err != nil {
		c.stderr.printf("warning: closing GeoIP database: %v\n", err)
	}
}
