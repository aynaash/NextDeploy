package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"log"
)

// An activation changes three Caddy inputs besides the app's fragment: the
// main Caddyfile's global options (EnsureMainCaddyfileFor converges the
// client IP settings) and the app's DNS-01 token file (GenerateConfig writes
// or removes it). A failed activation must put all of them back, or the old
// release keeps serving under the candidate's global options, or with its
// certificate renewals pointing at a deleted token.

// errMainCaddyfileMissing is a restore of a main Caddyfile that has gone.
var errMainCaddyfileMissing = errors.New("main Caddyfile has disappeared")

// caddySnapshot is the main Caddyfile and the app's DNS token as they were
// before an activation touched them.
type caddySnapshot struct {
	mainBefore []byte
	hadMain    bool
	// mainWritten is the main Caddyfile right after this activation's
	// update; nil until then. Restore only overwrites a file that still
	// holds it, so a concurrent deploy of another app is never undone.
	mainWritten []byte

	tokenBefore []byte
	hadToken    bool
	tokenTaken  bool
}

// ReadMainCaddyfile returns the main Caddyfile, existed=false when there is none.
func (cm *CaddyManager) ReadMainCaddyfile() (content []byte, existed bool, err error) {
	return readOptionalFile(cm.mainCaddyfilePath())
}

// RestoreMainCaddyfile writes before back over the main Caddyfile, but only
// while it still holds written, the content this activation left in it.
// Anything else means another deploy has changed it since, and is kept.
func (cm *CaddyManager) RestoreMainCaddyfile(before, written []byte) error {
	current, existed, err := cm.ReadMainCaddyfile()
	if err != nil {
		return err
	}

	if !existed {
		return fmt.Errorf("%w: %s", errMainCaddyfileMissing, cm.mainCaddyfilePath())
	}

	if bytes.Equal(current, before) {
		return nil
	}

	if !bytes.Equal(current, written) {
		log.Printf("[caddy] %s changed since this deploy updated it; leaving it as it is", cm.mainCaddyfilePath())

		return nil
	}

	return cm.writeMainCaddyfile(string(before))
}

// ReadDNSToken returns appName's DNS-01 token file, existed=false when there
// is none. appName must already be validated.
func (cm *CaddyManager) ReadDNSToken(appName string) (content []byte, existed bool, err error) {
	err = sanitizeAppName(appName)
	if err != nil {
		return nil, false, err
	}

	return readOptionalFile(cm.dnsTokenPath(appName))
}

// DeleteDNSToken removes appName's token file, as before an activation
// that found none.
func (cm *CaddyManager) DeleteDNSToken(appName string) error {
	err := sanitizeAppName(appName)
	if err != nil {
		return err
	}

	return cm.removeDNSToken(appName)
}

// RestoreDNSToken writes content back as appName's token file, as
// ReadDNSToken found it before an activation.
func (cm *CaddyManager) RestoreDNSToken(appName string, content []byte) error {
	err := sanitizeAppName(appName)
	if err != nil {
		return err
	}

	current, stillThere, err := readOptionalFile(cm.dnsTokenPath(appName))
	if err == nil && stillThere && bytes.Equal(current, content) {
		return nil // untouched.
	}

	gid, err := cm.caddyGID()
	if err != nil {
		return err
	}

	err = writeFileAtomic(cm.dnsTokenPath(appName), content, dnsTokenFilePerm, gid)
	if err != nil {
		return fmt.Errorf("restore the DNS API token for %s: %w", appName, err)
	}

	return nil
}

// snapshotCaddyInputs records the main Caddyfile and the app's DNS token
// before the activation changes them.
func (a *releaseActivation) snapshotCaddyInputs() error {
	caddy := a.ch.caddyManager

	var err error

	a.caddyBefore.mainBefore, a.caddyBefore.hadMain, err = caddy.ReadMainCaddyfile()
	if err != nil {
		return fmt.Errorf("failed to snapshot main Caddyfile: %w", err)
	}

	a.caddyBefore.tokenBefore, a.caddyBefore.hadToken, err = caddy.ReadDNSToken(a.ctx.AppName)
	if err != nil {
		return fmt.Errorf("failed to snapshot DNS token: %w", err)
	}

	a.caddyBefore.tokenTaken = true

	return nil
}

// recordMainCaddyfileWritten notes what the main Caddyfile holds after this
// activation updated it.
func (a *releaseActivation) recordMainCaddyfileWritten() {
	written, existed, err := a.ch.caddyManager.ReadMainCaddyfile()
	if err != nil || !existed {
		return
	}

	a.caddyBefore.mainWritten = written
}

// restoreCaddyInputs puts the main Caddyfile and the DNS token back as
// snapshotCaddyInputs found them. It never reloads Caddy.
func (a *releaseActivation) restoreCaddyInputs() error {
	var errs []error

	snap := &a.caddyBefore

	// A main Caddyfile created by this activation is left in place: it only
	// holds global options and imports, and removing it would leave Caddy
	// nothing to start from.
	if snap.hadMain && snap.mainWritten != nil {
		err := a.ch.caddyManager.RestoreMainCaddyfile(snap.mainBefore, snap.mainWritten)
		if err != nil {
			errs = append(errs, fmt.Errorf("restore main Caddyfile: %w", err))
		}
	}

	if snap.tokenTaken {
		restore := a.ch.caddyManager.DeleteDNSToken
		if snap.hadToken {
			restore = func(app string) error { return a.ch.caddyManager.RestoreDNSToken(app, snap.tokenBefore) }
		}

		err := restore(a.ctx.AppName)
		if err != nil {
			errs = append(errs, fmt.Errorf("restore DNS token: %w", err))
		}
	}

	return errors.Join(errs...)
}
