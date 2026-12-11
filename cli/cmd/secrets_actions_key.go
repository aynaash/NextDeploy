package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v2/shared"
)

// replaceActionsKeyFlag lets `secrets load` and `secrets sync` overwrite the
// Server Actions key a server already holds.
const replaceActionsKeyFlag = "replace-actions-key"

// secretsWriteOptions are the flags of `secrets load` and `secrets sync`.
type secretsWriteOptions struct {
	// replaceActionsKey is --replace-actions-key: write a Server Actions key
	// that differs from the one the server holds.
	replaceActionsKey bool
}

// readStoredActionsKey reads app's NEXT_SERVER_ACTIONS_ENCRYPTION_KEY with
// run (one daemon command, its output). present is false when the app has
// none. A stored value Next would reject is an error, and the value itself is
// never part of one.
func readStoredActionsKey(
	ctx context.Context, run func(ctx context.Context, command string) (string, error), app string,
) (value string, present bool, err error) {
	out, err := run(ctx, secretsDaemonCmd(secretsActionList, app))
	if err != nil {
		return "", false, err
	}

	if !slices.Contains(parseSecretNames(out), fleet.ActionsKeyEnv) {
		return "", false, nil
	}

	value, err = run(ctx, secretsDaemonKeyCmd(secretsActionGet, app, fleet.ActionsKeyEnv))
	if err != nil {
		return "", false, err
	}

	value = strings.TrimSpace(value)

	err = fleet.ValidateActionsKey(value)
	if err != nil {
		return "", false, fmt.Errorf("the stored key is not usable: %w", err)
	}

	return value, true, nil
}

// runDaemon runs one daemon command on the store's server.
func (s secretsVPSStore) runDaemon(ctx context.Context, command string) (string, error) {
	out, err := s.srv.ExecuteCommand(ctx, s.host, command, nil)
	if err != nil {
		return out, fmt.Errorf("%s: %w", s.host, err)
	}

	return out, nil
}

// allowActionsKeyWrite decides whether load or sync may write incoming as
// the app's Server Actions key on this server. The first ship pins that key
// on the server; replacing it renames every Server Action once, so a
// different value is only written with --replace-actions-key. write is
// whether to set the key; ok is false when the run must fail (the stored
// key could not be read). Every outcome is logged.
func (s secretsVPSStore) allowActionsKeyWrite(
	ctx context.Context, incoming string, opts secretsWriteOptions, log *shared.Logger,
) (write, ok bool) {
	stored, present, err := readStoredActionsKey(ctx, s.runDaemon, s.appName)

	switch {
	case err != nil && opts.replaceActionsKey:
		log.Warn("%s: could not read the stored %s (%v); writing the new one because of --%s. %s",
			s.host, fleet.ActionsKeyEnv, err, replaceActionsKeyFlag, actionsKeyChangeEffect)

		return true, true
	case err != nil:
		log.Error("%s: could not read the stored %s (%v), so it was not written. Fix the connection and run "+
			"again, or pass --%s to write it anyway.", s.host, fleet.ActionsKeyEnv, err, replaceActionsKeyFlag)

		return false, false
	case !present:
		log.Info("%s: no %s stored yet; setting it.", s.host, fleet.ActionsKeyEnv)

		return true, true
	case stored == strings.TrimSpace(incoming):
		log.Info("%s: %s is unchanged.", s.host, fleet.ActionsKeyEnv)

		return false, true
	case opts.replaceActionsKey:
		log.Warn("%s: replacing the pinned %s because of --%s. %s Run with --all so every server gets "+
			"the same key.", s.host, fleet.ActionsKeyEnv, replaceActionsKeyFlag, actionsKeyChangeEffect)

		return true, true
	default:
		log.Warn("⚠️  %s: NOT replacing %s. The value differs from the key this server holds (pinned by "+
			"the first ship), so the server keeps its key. %s To replace it on purpose, run again with --%s.",
			s.host, fleet.ActionsKeyEnv, actionsKeyChangeEffect, replaceActionsKeyFlag)

		return false, true
	}
}

// actionsKeyChangeEffect is what changing the pinned key does.
const actionsKeyChangeEffect = "Changing it changes every Server Action ID once: pages already open in a " +
	"browser get \"action not found\" on their next form submit until they reload."
