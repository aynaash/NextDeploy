package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// secretsActionChecksum asks the daemon for a sha256 of the app's secrets,
// so servers can be compared without moving any value over the wire.
const secretsActionChecksum = "checksum"

// sha256HexLen is the length of a hex sha256, the checksum's only valid shape.
const sha256HexLen = 64

// checksumShownLen is how much of a checksum the drift message prints.
const checksumShownLen = 12

// secretsFleetStores connects to every server. A server that can't be
// reached is logged and left out; the caller treats that as a failure.
func secretsFleetStores(
	cfg *config.NextDeployConfig, log *shared.Logger, deps remoteCommandDeps,
) (stores []secretsVPSStore, allConnected bool) {
	selected, err := config.SelectServers(cfg.Servers, deps.selection())
	if err != nil {
		log.Error("target server: %v", err)

		return nil, false
	}

	allConnected = true

	for i := range selected {
		name := config.ServerLabel(&selected[i])

		store, connErr := secretsConnectVPS(log, deps.withServer(name).withAllServers(false), cfg.App.Name)
		if connErr != nil {
			log.Error("%s: skipped, could not connect (see above)", name)

			allConnected = false

			continue
		}

		stores = append(stores, store)
	}

	return stores, allConnected
}

// closeSecretsStores closes every store's connection.
func closeSecretsStores(stores []secretsVPSStore, log *shared.Logger) {
	for _, store := range stores {
		secretsCloseSSH(store.srv, log)
	}
}

// runFleetSecretAction runs set/get/list/unset on every server, one at a
// time. After set or unset it compares the servers' checksums so a server
// that missed a write is named, not discovered later as a 500 on one node.
func runFleetSecretAction(
	action string, args []string, cfg *config.NextDeployConfig, log *shared.Logger, deps remoteCommandDeps,
) error {
	stores, allOK := secretsFleetStores(cfg, log, deps)
	defer closeSecretsStores(stores, log)

	ctx, cancel := context.WithTimeout(context.Background(),
		secretsVPSActionTimeout*time.Duration(max(len(stores), 1)))
	defer cancel()

	for _, store := range stores {
		log.Info("── %s ──", store.host)

		if !store.run(ctx, action, args, log) {
			allOK = false
		}
	}

	if action == secretsActionSet || action == secretsActionUnset {
		allOK = compareSecretChecksums(ctx, stores, log) && allOK
	}

	if !allOK {
		return exitWith(1)
	}

	return nil
}

// secretsSyncFleet is `secrets sync --all` and `secrets load --all`.
func secretsSyncFleet(
	cfg *config.NextDeployConfig, local map[string]string, opts secretsWriteOptions, log *shared.Logger,
	deps remoteCommandDeps,
) error {
	stores, allOK := secretsFleetStores(cfg, log, deps)
	defer closeSecretsStores(stores, log)

	ctx, cancel := context.WithTimeout(context.Background(),
		secretsVPSSyncTimeout*time.Duration(max(len(stores), 1)))
	defer cancel()

	for _, store := range stores {
		log.Info("Syncing %d secret(s) to %s...", len(local), store.host)

		failed := store.sync(ctx, local, opts, log)
		if failed > 0 {
			log.Error("%s: %d of %d secret(s) failed", store.host, failed, len(local))

			allOK = false
		}
	}

	allOK = compareSecretChecksums(ctx, stores, log) && allOK
	if !allOK {
		return exitWith(1)
	}

	log.Success("All secrets synced to every server, and every server holds the same set")

	return nil
}

// compareSecretChecksums reports whether every server holds the same
// secrets. A daemon too old to answer is reported, and counts as unknown,
// which is not a pass.
func compareSecretChecksums(ctx context.Context, stores []secretsVPSStore, log *shared.Logger) bool {
	sums := map[string][]string{}
	known := true

	for _, store := range stores {
		out, err := store.srv.ExecuteCommand(ctx, store.host,
			secretsDaemonCmd(secretsActionChecksum, store.appName), nil)
		sum := strings.TrimSpace(lastOutputLine(out))

		if err != nil || len(sum) != sha256HexLen {
			log.Warn("%s: checksum unavailable (run `nextdeploy upgrade-daemon --server %s`): %v",
				store.host, store.host, err)

			known = false

			continue
		}

		sums[sum] = append(sums[sum], store.host)
	}

	if len(sums) > 1 {
		parts := make([]string, 0, len(sums))
		for sum, servers := range sums {
			parts = append(parts, fmt.Sprintf("%s=%s", strings.Join(servers, ","), sum[:checksumShownLen]))
		}

		slices.Sort(parts)

		log.Error("Secrets differ across servers (%s). Re-run with --all, or `secrets sync --all`.",
			strings.Join(parts, "; "))

		return false
	}

	if known {
		log.Success("Every server holds the same secrets")
	}

	return known
}
