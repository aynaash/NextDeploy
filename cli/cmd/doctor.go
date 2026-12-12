package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const cmdDoctor = "doctor"

// doctorOptions holds the `doctor` flag values.
type doctorOptions struct {
	fix    bool
	asJSON bool
	path   string
}

// doctorReport is what `doctor --json` prints.
type doctorReport struct {
	Outdated []config.OutdatedPin `json:"outdated"`
	Fixed    bool                 `json:"fixed"`
}

// newDoctorCmd returns a fresh `doctor` command with its own flag values.
func newDoctorCmd() *cobra.Command {
	opts := doctorOptions{fix: false, asJSON: false, path: config.ConfigFile}

	cmd := &cobra.Command{
		Use:   cmdDoctor,
		Short: "Find outdated versions pinned in nextdeploy.yml; --fix updates them",
		Long: "Checks the versions nextdeploy.yml pins against the ones NextDeploy is built and tested on: " +
			"serverless.cloudflare.compatibility_date and serverless.runtime. " +
			"--fix rewrites each outdated value in place and keeps your comments and layout.",
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runDoctor(opts)
		},
	}

	cmd.Flags().BoolVar(&opts.fix, "fix", false, "Rewrite outdated values in nextdeploy.yml to the latest tested ones")
	cmd.Flags().BoolVar(&opts.asJSON, "json", false, "Print the findings as JSON")

	return cmd
}

func runDoctor(opts doctorOptions) error {
	log := shared.PackageLogger(cmdDoctor, "🩺 DOCTOR")

	report, err := doctorCheck(opts)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	if opts.asJSON {
		return statusPrintJSON(report)
	}

	doctorLog(log, report, opts.path)

	return nil
}

// doctorCheck finds the outdated pins in opts.path and, with opts.fix,
// rewrites them, keeping the file's mode.
func doctorCheck(opts doctorOptions) (doctorReport, error) {
	report := doctorReport{Outdated: []config.OutdatedPin{}, Fixed: false}

	path := filepath.Clean(opts.path)

	raw, err := os.ReadFile(path)
	if err != nil {
		return report, fmt.Errorf("read %s: %w", opts.path, err)
	}

	pins, err := config.FindOutdatedPins(raw)
	if err != nil {
		return report, fmt.Errorf("%s: %w", opts.path, err)
	}

	report.Outdated = append(report.Outdated, pins...)

	if !opts.fix || len(pins) == 0 {
		return report, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return report, fmt.Errorf("stat %s: %w", opts.path, err)
	}

	// #nosec G703 -- path is the project's own nextdeploy.yml, which was just read.
	err = os.WriteFile(path, config.FixOutdatedPins(raw, pins), info.Mode().Perm())
	if err != nil {
		return report, fmt.Errorf("write %s: %w", opts.path, err)
	}

	report.Fixed = true

	return report, nil
}

// doctorLog prints the report for people.
func doctorLog(log *shared.Logger, report doctorReport, path string) {
	if len(report.Outdated) == 0 {
		log.Success("%s pins no outdated versions.", path)

		return
	}

	for i := range report.Outdated {
		pin := &report.Outdated[i]
		if report.Fixed {
			log.Success("%s:%d %s: %s → %s", path, pin.Line, pin.Key, pin.Current, pin.Latest)

			continue
		}

		log.Warn("%s:%d %s is %q; NextDeploy is built and tested on %q.", path, pin.Line, pin.Key, pin.Current, pin.Latest)
	}

	if report.Fixed {
		log.Info("Updated %d setting(s) in %s. Review the diff and commit it.", len(report.Outdated), path)

		return
	}

	log.Info("Run `nextdeploy doctor --fix` to update them.")
}
