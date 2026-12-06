//go:build !windows

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/aynaash/nextdeploy/shared/hostsec"
	"github.com/aynaash/nextdeploy/shared/traffic"
)

// handleSecurityCheckSubcommand looks for signs of compromise on this host.
// Always exits 0 when the check itself ran, so the CLI can parse the JSON;
// the CLI turns the verdict into an exit code.
func handleSecurityCheckSubcommand() {
	fs := flag.NewFlagSet("security-check", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Emit the report as JSON")
	accept := fs.Bool("accept", false, "After checking, record the current state as the expected baseline")
	initOnly := fs.Bool("init-baseline", false, "Record a baseline if none exists, then exit (used by prepare)")
	verbose := fs.Bool("verbose", false, "Also list passed checks")
	baselinePath := fs.String("baseline", hostsec.DefaultBaselinePath, "Baseline file")
	_ = fs.Parse(os.Args[2:])

	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "security-check needs root (it reads sshd config, other users' keys and /proc): run with sudo")
		os.Exit(1)
	}

	sys := hostsec.LocalSystem()

	if geo, err := traffic.OpenMMDB(traffic.DefaultGeoDBPath); err == nil {
		defer geo.Close()

		sys.Country = func(ip string) string { return geo.Country(parseAddr(ip)) }
	}

	base, has, err := hostsec.LoadBaseline(*baselinePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	if *initOnly {
		if !has {
			err := saveBaseline(*baselinePath, sys)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}

			fmt.Println("Security baseline recorded at", *baselinePath)
		}

		return
	}

	rep := hostsec.Run(sys, &hostsec.Options{Baseline: base, HasBaseline: has})
	if !has || *accept {
		err := saveBaseline(*baselinePath, sys)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error saving baseline: %v\n", err)
			os.Exit(1)
		}

		rep.BaselineCreated = !has
		rep.BaselineAccepted = has && *accept
	}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)

		return
	}

	hostsec.Format(os.Stdout, rep, *verbose)
}

func saveBaseline(path string, sys hostsec.System) error {
	b := hostsec.CollectBaseline(sys)

	return hostsec.SaveBaseline(path, &b)
}
