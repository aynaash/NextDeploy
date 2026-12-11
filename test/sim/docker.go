//go:build sim

package sim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// namePrefix is on every container, network and image the simulator
// creates, so cleanup never touches anything else on the Docker host.
const namePrefix = "ndsim-"

var (
	errNotOurs       = errors.New("refusing to touch a Docker object without the " + namePrefix + " prefix")
	errWaitTimedOut  = errors.New("timed out waiting")
	errNoPublishPort = errors.New("container publishes no such port")
)

// docker runs the docker CLI and returns its trimmed stdout. stderr is
// folded into the error.
func docker(ctx context.Context, args ...string) (string, error) {
	return dockerIn(ctx, nil, args...)
}

// dockerIn is docker with stdin.
func dockerIn(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	// #nosec G204 -- the docker CLI with the harness's own arguments.
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = stdin

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err,
			strings.TrimSpace(stderr.String()))
	}

	return strings.TrimSpace(stdout.String()), nil
}

// checkOurs refuses names the simulator did not create.
func checkOurs(name string) error {
	if !strings.HasPrefix(name, namePrefix) {
		return fmt.Errorf("%w: %q", errNotOurs, name)
	}

	return nil
}

// removeContainer force-removes one of the simulator's containers; a
// missing container is not an error.
func removeContainer(ctx context.Context, name string) error {
	err := checkOurs(name)
	if err != nil {
		return err
	}

	_, err = docker(ctx, "rm", "-f", "-v", name)
	if err != nil && !strings.Contains(err.Error(), "No such container") {
		return err
	}

	return nil
}

// removeNetwork removes one of the simulator's networks; a missing network
// is not an error.
func removeNetwork(ctx context.Context, name string) error {
	err := checkOurs(name)
	if err != nil {
		return err
	}

	_, err = docker(ctx, "network", "rm", name)
	if err != nil && !strings.Contains(err.Error(), "not found") {
		return err
	}

	return nil
}

// execIn runs a shell command in a container and returns its output.
func execIn(ctx context.Context, container, script string) (string, error) {
	return docker(ctx, "exec", container, "sh", "-c", script)
}

// publishedAddr returns the host address Docker published containerPort/tcp on.
func publishedAddr(ctx context.Context, container string, containerPort int) (string, error) {
	out, err := docker(ctx, "port", container, fmt.Sprintf("%d/tcp", containerPort))
	if err != nil {
		return "", err
	}

	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "127.0.0.1:") || strings.HasPrefix(line, "0.0.0.0:") {
			return strings.Replace(line, "0.0.0.0:", "127.0.0.1:", 1), nil
		}
	}

	return "", fmt.Errorf("%w: %s %d (%q)", errNoPublishPort, container, containerPort, out)
}

// waitFor polls check every interval until it returns nil or timeout passes.
func waitFor(ctx context.Context, timeout, interval time.Duration, what string, check func() error) error {
	deadline := time.Now().Add(timeout)

	var last error

	for {
		last = check()
		if last == nil {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w for %s after %v: %w", errWaitTimedOut, what, timeout, last)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-time.After(interval):
		}
	}
}
