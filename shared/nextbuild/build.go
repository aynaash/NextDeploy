// Package nextbuild runs `next build` for a deploy target and turns a failed
// build's output into structured diagnostics.
package nextbuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared"
)

type Target string

const (
	TargetCloudflareWorker Target = "cloudflare-worker"
	TargetAWSLambda        Target = "aws-lambda"
	TargetVPS              Target = "vps"
	TargetGeneric          Target = "generic"
)

type Opts struct {
	ProjectDir string

	Target Target

	Log *shared.Logger

	ExtraArgs []string
}

var (
	errProjectDirRequired = errors.New("nextbuild: ProjectDir is required")
	errNextNotInstalled   = errors.New("node_modules/.bin/next not found")
	errNextCLIMissing     = errors.New("could not locate `next` CLI")
)

func Run(ctx context.Context, opts Opts) error {
	if opts.ProjectDir == "" {
		return errProjectDirRequired
	}

	log := opts.Log
	if log == nil {
		log = shared.PackageLogger("nextbuild", "🔧 BUILD")
	}

	binPath, err := resolveNextBinary(opts.ProjectDir)
	if err != nil {
		return err
	}

	args := buildArgs(opts.Target, opts.ExtraArgs)

	log.Info("Running %s %v (cwd=%s)", filepath.Base(binPath), args, opts.ProjectDir)

	// Stream the build to the terminal as before, and keep the tail so a
	// failure can be turned into structured diagnostics.
	captured := NewTailBuffer(CaptureLimit)
	//nolint:gosec // G204: binPath is the project's own node_modules/.bin/next, found by resolveNextBinary.
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = opts.ProjectDir
	cmd.Stdout = io.MultiWriter(os.Stderr, captured)
	cmd.Stderr = io.MultiWriter(os.Stderr, captured)
	cmd.Env = buildEnv(opts.Target)

	runErr := cmd.Run()
	if runErr != nil {
		return NewBuildError(runErr, captured.String(), opts.ProjectDir)
	}

	log.Info("next build complete")

	return nil
}

// buildArgs is the `next` argv: "build", then target flags, then extras.
func buildArgs(target Target, extra []string) []string {
	flags := flagsForTarget(target)

	args := make([]string, 0, 1+len(flags)+len(extra))
	args = append(args, "build")
	args = append(args, flags...)
	args = append(args, extra...)

	return args
}

func scrubBundlerEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		sepIdx := indexByte(entry, '=')
		if sepIdx <= 0 {
			out = append(out, entry)

			continue
		}

		key := entry[:sepIdx]
		if key == "TURBOPACK" || key == "NEXT_DISABLE_TURBOPACK" {
			continue
		}

		out = append(out, entry)
	}

	return out
}

func indexByte(s string, b byte) int {
	for i := range len(s) {
		if s[i] == b {
			return i
		}
	}

	return -1
}

func flagsForTarget(t Target) []string {
	if t == TargetCloudflareWorker {
		return []string{"--webpack"}
	}

	return nil
}

// deployCredentials returns the variables that can change the user's cloud
// account or read the deploy state. The build runs every dependency's code
// and needs none of them.
func deployCredentials() []string {
	return []string{
		"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_API_KEY", "CF_API_TOKEN",
		"R2_ACCESS_KEY_ID", "R2_SECRET_ACCESS_KEY", "R2_PARENT_ACCESS_KEY_ID",
		"NEXTDEPLOY_CF_STATE_KEY", "NEXTDEPLOY_DNS_API_TOKEN",
		"DOPPLER_TOKEN", "NEXTDEPLOY_DOPPLER_TOKEN",
	}
}

// scrubDeployCredentials drops deployCredentials from env.
func scrubDeployCredentials(env []string) []string {
	secret := deployCredentials()

	return slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")

		return slices.Contains(secret, key)
	})
}

func buildEnv(t Target) []string {
	env := scrubDeployCredentials(os.Environ())
	if t == TargetCloudflareWorker {
		env = scrubBundlerEnv(env)
	}

	return env
}

func resolveNextBinary(projectDir string) (string, error) {
	local := filepath.Join(projectDir, "node_modules", ".bin", "next")

	info, statErr := os.Stat(local)
	if statErr == nil && !info.IsDir() {
		return local, nil
	}

	_, lookErr := exec.LookPath("npx")
	if lookErr == nil {
		return "", fmt.Errorf(
			"%w in %s — run `bun install`/`pnpm install`/`npm install` first, "+
				"or ensure your CI step installs dependencies before nextdeploy ship",
			errNextNotInstalled, projectDir,
		)
	}

	return "", fmt.Errorf(
		"%w (no node_modules/.bin/next, no npx on PATH); "+
			"install Next.js as a project dependency in %s",
		errNextCLIMissing, projectDir,
	)
}
