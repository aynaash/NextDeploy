package cmd

import (
	"fmt"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/spf13/cobra"
)

// buildCmdName is the command's name, shared by Use, the logger and the explain text.
const buildCmdName = "build"

// newBuildCmd returns a fresh `build` command. Each call has its own --force
// value, so nothing leaks between runs (or between tests).
func newBuildCmd() *cobra.Command {
	var force bool

	cmd := &cobra.Command{
		Use:   buildCmdName,
		Short: "Validate, run `next build`, and prepare a deployable artifact",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBuild(cmd, force)
		},
	}

	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force a full build even if git commit is unchanged")
	registerExplain(cmd, buildExplanation())

	return cmd
}

func runBuild(cmd *cobra.Command, force bool) error {
	log := shared.PackageLogger(buildCmdName, "BUILD")
	log.Info("Starting NextDeploy build process...")

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// Server Action IDs come from this key: build with the one the servers
	// hold, or say loudly that the IDs won't match the deployed release.
	_, err = loadBuildActionsKey(cmd.Context(), cfg, log, defaultRemoteCommandDeps().openSSH)
	if err != nil {
		return err
	}

	result, err := buildflow.Run(cmd.Context(), buildflow.Opts{
		ProjectDir: ".",
		Cfg:        cfg,
		Force:      force,
		Log:        log,
	})
	if err != nil {
		return fmt.Errorf("build failed: %w", err)
	}

	buildLogResult(log, result)

	return nil
}

// buildLogResult says whether the build ran or was reused, and where its
// output is: the VPS tarball, or the standalone tree for serverless targets.
func buildLogResult(log *shared.Logger, result *buildflow.Result) {
	verb := "Build complete."
	if result.Skipped {
		verb = "Build reused (inputs unchanged)."
	}

	if result.TarballPath != "" {
		log.Info("%s Artifact: %s", verb, result.TarballPath)
	} else {
		log.Info("%s Standalone tree at %s", verb, result.StandaloneDir)
	}
}
