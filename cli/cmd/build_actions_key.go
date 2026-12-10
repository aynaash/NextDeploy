package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// buildActionsKeyTimeout bounds reading the stored key for `nextdeploy build`.
const buildActionsKeyTimeout = 30 * time.Second

// loadBuildActionsKey is `nextdeploy build`'s side of the pinned Server
// Actions key (see ship_actions_key.go): on a VPS target with no key in the
// environment, it reads the key the servers hold and exports it, read-only.
// It never generates or stores one: only a ship decides the key a release is
// built with. It returns the key's source (env, server or none; "" off VPS),
// and an error only for an invalid key in the environment.
func loadBuildActionsKey(
	ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger,
	open func(string) (sshDeploySession, error),
) (string, error) {
	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return "", nil
	}

	if value := os.Getenv(fleet.ActionsKeyEnv); value != "" {
		err := fleet.ValidateActionsKey(value)
		if err != nil {
			return "", fmt.Errorf("%s in the environment: %w", fleet.ActionsKeyEnv, err)
		}

		sensitive.Register(value)

		return actionsKeyFromEnv, nil
	}

	deps := defaultRemoteCommandDeps()
	deps.openSSH = open

	nodes, err := fleetNodes(cfg, deps, config.ServerSelection{Name: "", All: true})
	if err != nil {
		log.Warn("Server Actions key: %v; building without it, so this build's action IDs differ from "+
			"the deployed release's.", err)

		return actionsKeyNone, nil
	}
	defer closeNodes(nodes)

	ctx, cancel := context.WithTimeout(ctx, buildActionsKeyTimeout)
	defer cancel()

	return useStoredActionsKey(tallyActionsKeys(readActionsKeys(ctx, nodes)), log), nil
}

// useStoredActionsKey exports the servers' one key, or says loudly why the
// build goes ahead without it.
func useStoredActionsKey(tally actionsKeyTally, log *shared.Logger) string {
	const unpinned = "This build's Server Action IDs will differ from the deployed release's: " +
		"pages built from it can't call actions on the live servers, and the other way round."

	if len(tally.failed) > 0 {
		log.Warn("Server Actions key: could not read it on %s.", strings.Join(tally.failed, "; "))
	}

	switch {
	case len(tally.values) > 1:
		log.Warn("Server Actions key: the servers hold different %s values, so `build` uses none. %s "+
			"Set one with `nextdeploy secrets set --all %s=<one value>`.",
			fleet.ActionsKeyEnv, unpinned, fleet.ActionsKeyEnv)

		return actionsKeyNone
	case len(tally.values) == 1:
		sensitive.Register(tally.values[0])

		err := os.Setenv(fleet.ActionsKeyEnv, tally.values[0])
		if err != nil {
			log.Warn("Server Actions key: export %s: %v. %s", fleet.ActionsKeyEnv, err, unpinned)

			return actionsKeyNone
		}

		log.Info("Server Actions key: using the one pinned on the servers (read-only).")

		return actionsKeyFromServer
	case len(tally.failed) > 0:
		log.Warn("Server Actions key: building without it. %s Export %s, or let `nextdeploy ship` build.",
			unpinned, fleet.ActionsKeyEnv)
	default:
		log.Warn("Server Actions key: none is pinned yet (`nextdeploy ship` pins one). %s", unpinned)
	}

	return actionsKeyNone
}
