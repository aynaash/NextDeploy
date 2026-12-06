package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared/telemetry"
)

// The `telemetry` actions. Status is the default when none is given.
const (
	telemetryActionStatus = "status"
	telemetryActionOn     = "on"
	telemetryActionOff    = "off"
)

// newTelemetryCmd returns a fresh `telemetry` command.
func newTelemetryCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "telemetry [status|on|off]",
		Short: "View or change anonymous deploy telemetry",
		Long: "NextDeploy sends a single anonymous event on a successful deploy to power the\n" +
			"public \"apps shipped\" counter. It records only a random install ID, the deploy\n" +
			"target, and version — never your code, project name, domain, or secrets.\n\n" +
			"Telemetry is opt-out. You can also disable it with DO_NOT_TRACK=1 or\n" +
			"NEXTDEPLOY_TELEMETRY=0.",
		ValidArgs: []string{telemetryActionStatus, telemetryActionOn, telemetryActionOff},
		Args:      cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
		RunE: func(_ *cobra.Command, args []string) error {
			action := telemetryActionStatus
			if len(args) == 1 {
				action = args[0]
			}

			return runTelemetry(action)
		},
	}
}

func runTelemetry(action string) error {
	switch action {
	case telemetryActionOn:
		err := telemetry.Enable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to enable telemetry: %v\n", err)

			return exitWith(1)
		}

		fmt.Println("✅ telemetry enabled — thanks for helping show NextDeploy's reach.")
	case telemetryActionOff:
		err := telemetry.Disable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to disable telemetry: %v\n", err)

			return exitWith(1)
		}

		fmt.Println("✅ telemetry disabled — no events will be sent.")
	default:
		fmt.Println(telemetry.StatusLine())
	}

	return nil
}
