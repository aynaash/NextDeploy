//go:build sim

// Command simnet runs the simulator's network stand-ins inside containers:
//
//	simnet edge    the Cloudflare stand-in: a reverse proxy that sets
//	               CF-Connecting-IP, caches like Cloudflare's defaults and can
//	               balance a pool of origins with health probes.
//	simnet static  an HTTPS static file server; with /etc/hosts entries and the
//	               simulator's CA it stands in for GitHub's release downloads,
//	               so `nextdeploy prepare` installs the nextdeployd under test.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
)

var errUsage = errors.New("usage: simnet edge|static [flags]")

func main() {
	err := run(os.Args[1:], os.Stderr)
	if err != nil {
		writeLine(os.Stderr, "simnet: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}

	switch args[0] {
	case "edge":
		return runEdge(args[1:], stderr)
	case "static":
		return runStatic(args[1:], stderr)
	default:
		return fmt.Errorf("%w (got %q)", errUsage, args[0])
	}
}

// writeLine writes one log line; a failed write to stderr has nowhere better
// to go.
func writeLine(out io.Writer, line string) {
	_, err := fmt.Fprintln(out, line)
	if err != nil {
		return
	}
}
