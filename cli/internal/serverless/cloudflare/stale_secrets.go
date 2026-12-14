package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// errCFStaleSecretsUnlisted is returned when delete_stale_secrets is set but
// the live secrets can't be listed, so there is no way to know what to delete.
var errCFStaleSecretsUnlisted = errors.New("delete_stale_secrets is set, but the live Worker secrets " +
	"could not be listed, so the stale ones can't be found")

// keptWorkerSecretBindingTypes are the binding types every upload asks
// Cloudflare to keep from the live Worker (metadata keep_bindings), as
// wrangler deploy does. An upload then never deletes a secret: the ones it
// lists get the new value, the rest stay. Deleting is always an explicit
// call (deleteStaleSecrets, `nextdeploy secrets unset`).
func keptWorkerSecretBindingTypes() []string {
	return []string{"secret_text", "secret_key"}
}

// staleSecretNames returns, sorted, the live secret names that pushed lacks.
// Only the keys matter: GetSecrets maps each name to "[secret]".
func staleSecretNames(pushed, live map[string]string) []string {
	var stale []string

	for name := range live {
		if _, ok := pushed[name]; !ok {
			stale = append(stale, name)
		}
	}

	slices.Sort(stale)

	return stale
}

// CheckSecretSet checks the secret set ship is about to push, right after
// login and before the build: it warns about a secret holding the deploy's
// own credential, and compares the set with the live Worker's secrets.
// Nothing is refused for a stale secret: the upload keeps it.
func (p *CloudflareProvider) CheckSecretSet(
	ctx context.Context, cfg *config.NextDeployConfig, secrets map[string]string,
) error {
	p.warnDeployCredentialSecrets(secrets)

	return p.checkStaleSecrets(ctx, cfg, secrets)
}

// checkStaleSecrets lists the live Worker's secrets and reports those this
// deploy doesn't push. They stay on the Worker, so each gets its reason and
// the fix. With delete_stale_secrets they are queued for deleteStaleSecrets.
// A Worker that doesn't exist yet has none. A failed list is only a warning,
// because the upload deletes nothing, unless deleting was asked for.
func (p *CloudflareProvider) checkStaleSecrets(
	ctx context.Context, cfg *config.NextDeployConfig, pushed map[string]string,
) error {
	p.staleSecretsChecked = true
	p.staleSecretsToDelete = nil
	deleting := providerCloudflareBlock(cfg).DeletesStaleSecrets()

	live, err := p.GetSecrets(ctx, cfg.App.Name)
	if isCFNotFound(err) {
		return nil
	}

	if err != nil {
		if deleting {
			return fmt.Errorf("%w: %w", errCFStaleSecretsUnlisted, err)
		}

		p.log.Warn("Could not list the live Worker secrets, so stale ones can't be reported (%v). "+
			"The upload keeps every secret it doesn't list, so nothing is deleted.", err)

		return nil
	}

	stale := staleSecretNames(pushed, live)
	if len(stale) == 0 {
		return nil
	}

	if deleting {
		p.staleSecretsToDelete = stale
		p.log.Warn("delete_stale_secrets is set: %d live secret(s) not in this deploy will be deleted "+
			"from the Worker after the upload: %s", len(stale), strings.Join(stale, ", "))

		return nil
	}

	p.log.Warn("%s", staleSecretsReport(stale, p.secretsEnvFlag()))

	return nil
}

// staleSecretsReport explains each stale secret: why it isn't pushed, the
// fix that keeps it first, then the command that deletes it. Deleting all of
// them on purpose comes last.
func staleSecretsReport(stale []string, envFlag string) string {
	width := 0
	for _, name := range stale {
		width = max(width, len(name))
	}

	var report strings.Builder

	fmt.Fprintf(&report, "%d secret(s) on the live Worker are not in this deploy. The upload keeps them, "+
		"so the Worker still has them:", len(stale))

	for _, name := range stale {
		unset := fmt.Sprintf("`nextdeploy secrets unset%s %s`", envFlag, name)

		if core.DefaultExcluded(name) {
			fmt.Fprintf(&report, "\n  %-*s  held back by the default deploy-credential exclude → if the app "+
				"reads it, add it to secrets.doppler.include; if not, delete it: %s", width, name, unset)

			continue
		}

		fmt.Fprintf(&report, "\n  %-*s  not in this deploy's secrets → add it back to Doppler or "+
			"secrets.files (check secrets.doppler.exclude/only), or delete it: %s", width, name, unset)
	}

	fmt.Fprintf(&report, "\nTo delete all of them on purpose: set serverless.cloudflare.delete_stale_secrets: "+
		"true for one deploy, or run `nextdeploy secrets prune%s --apply`.", envFlag)

	return report.String()
}

// secretsEnvFlag is the ` -e <env>` a secrets command needs to reach this
// deploy's Worker, or "" for production.
func (p *CloudflareProvider) secretsEnvFlag() string {
	if p.isProductionEnv() {
		return ""
	}

	return " -e " + p.environment
}

// deleteStaleSecrets deletes the secrets checkStaleSecrets queued, after the
// upload, so the Worker ends up with exactly the pushed set. Each DELETE
// deploys a new version to all traffic, so during a canary split it does
// nothing and says how to finish later. A secret already gone counts as
// deleted. Failures are warnings naming the command to retry with: the new
// code is live either way.
func (p *CloudflareProvider) deleteStaleSecrets(ctx context.Context, appName string) {
	stale := p.staleSecretsToDelete
	p.staleSecretsToDelete = nil

	if len(stale) == 0 {
		return
	}

	if p.canaryPercent > 0 && p.canaryPercent < canaryPercentCeiling {
		p.log.Warn("Not deleting %d stale secret(s) during a canary: deleting a secret deploys a new version "+
			"to all traffic and ends the split. After `nextdeploy promote`, run `nextdeploy secrets unset%s %s`.",
			len(stale), p.secretsEnvFlag(), strings.Join(stale, " "))

		return
	}

	var failed []string

	for _, name := range stale {
		err := p.UnsetSecret(ctx, appName, name)
		if err != nil && !isCFNotFound(err) {
			p.log.Warn("Could not delete stale secret %s: %v", name, err)

			failed = append(failed, name)
		}
	}

	if deleted := len(stale) - len(failed); deleted > 0 {
		p.log.Info("Deleted %d stale secret(s) from the Worker", deleted)
	}

	if len(failed) > 0 {
		p.log.Warn("%d stale secret(s) are still on the Worker. Retry with `nextdeploy secrets unset%s %s`.",
			len(failed), p.secretsEnvFlag(), strings.Join(failed, " "))
	}
}
