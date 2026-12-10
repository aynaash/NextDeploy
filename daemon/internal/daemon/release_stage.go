package daemon

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/hostsec"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// A fleet deploy (`nextdeploy ship --all`) splits ship in two, so every
// server holds the new release before any server switches to it:
//
//	stage:    unpack the upload into releases/<id> and copy its static chunks
//	          into shared_static. Nothing starts and traffic does not move.
//	activate: start a staged release, gate it on its health check and flip
//	          traffic to it (activateRelease, the second half of ship).
//
// ship is still stage + activate under one lock, so a single-server deploy,
// and an older CLI that only knows ship, behave exactly as before.

// Wire argument keys for the fleet commands. They are part of the
// CLI↔daemon wire format and must not change.
const (
	// argReleaseID names the release a fleet deploy stages or activates. The
	// CLI picks one id for every server, so "release X" is the same build
	// everywhere.
	argReleaseID = "releaseId"
	// argToRelease asks rollback for one exact release instead of N steps.
	argToRelease = "toRelease"
)

// releaseIDPattern is the shape of a release id: {unix-seconds}-{short sha or
// "nogit"}, as newShipReleaseID builds it. A release id becomes a directory
// name, so the pattern is also what keeps "../../etc" out.
var releaseIDPattern = regexp.MustCompile(`^\d{9,12}-[a-z0-9]{1,40}$`)

var (
	errInvalidReleaseID      = errors.New("invalid release id")
	errMissingReleaseIDArg   = errors.New("missing 'releaseId' argument")
	errReleaseNotStaged      = errors.New("is not staged on this server")
	errReleaseAlreadyActive  = errors.New("is already active")
	errReleaseNotFound       = errors.New("not found on this server (retention window may have pruned it)")
	errLiveReleaseNotListed  = errors.New("is not in the releases directory")
	errRollbackReleaseCombos = errors.New("--toRelease cannot be combined with --toCommit or --steps")
)

// validateReleaseID rejects anything that is not a release id.
func validateReleaseID(releaseID string) error {
	if !releaseIDPattern.MatchString(releaseID) {
		return fmt.Errorf("%w %q: want {unix-seconds}-{short-sha}, e.g. 1764700000-abc1234",
			errInvalidReleaseID, releaseID)
	}

	return nil
}

// optionalReleaseID returns the validated "releaseId" argument, or "" when it
// is absent (the daemon then names the release itself).
func optionalReleaseID(args map[string]any) (string, error) {
	releaseID, present := StringArg(args, argReleaseID)
	if !present || releaseID == "" {
		return "", nil
	}

	err := validateReleaseID(releaseID)
	if err != nil {
		return "", err
	}

	return releaseID, nil
}

// stageRelease unpacks the uploaded tarball into releases/<id> without
// starting it. It returns the release, ready for activateRelease, with the
// app's deploy lock HELD: the caller must call unlock. ship activates
// straight away under the same lock, so no other deploy can slip in between.
//
// With an explicit release id that is already on disk, staging is a no-op:
// a retried `ship --all` must not fail or unpack over a release that may
// already be live. Without one, the daemon names the release as it always has.
func (ch *CommandHandler) stageRelease(args map[string]any) (staged *ReleaseContext, unlock func(), err error) {
	requestedID, err := optionalReleaseID(args)
	if err != nil {
		return nil, nil, err
	}

	tarballPath, tmpDir, err := ch.unpackUpload(args)
	if err != nil {
		return nil, nil, err
	}
	// Whatever is left of the unpack dir after placing the release is scratch.
	defer removeTreeBestEffort("[ship]", tmpDir)

	meta, err := readMetadata(tmpDir)
	if err != nil {
		return nil, nil, fmt.Errorf("metadata error: %w", err)
	}

	appName := Coalesce(meta.AppName, "default-app")

	err = validateAppName(appName)
	if err != nil {
		return nil, nil, err
	}

	// Serialize mutating ops per app: a concurrent ship/rollback/destroy for the
	// same app must not interleave symlink flips or port writes.
	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return nil, nil, &appBusyError{message: ch.deployLocks.refusal(appName)}
	}

	upload := unpackedUpload{appName: appName, tarballPath: tarballPath, tmpDir: tmpDir, meta: meta}

	staged, err = ch.placeStagedRelease(&upload, requestedID, args)
	if err != nil {
		release()

		return nil, nil, err
	}

	return staged, release, nil
}

// appBusyError is the refusal when another mutating operation holds the
// app's deploy lock (the message the operator has always seen), or the
// daemon is restarting into an update.
type appBusyError struct {
	message string
}

func (e *appBusyError) Error() string { return e.message }

// unpackedUpload is an upload extracted into tmpDir, with its metadata.
type unpackedUpload struct {
	appName     string
	tarballPath string
	tmpDir      string
	meta        *nextcore.NextCorePayload
}

// placeStagedRelease is the part of stageRelease that runs under the app's
// lock: sweep abandoned uploads, then move the unpacked tree into place.
func (ch *CommandHandler) placeStagedRelease(
	upload *unpackedUpload, requestedID string, args map[string]any,
) (*ReleaseContext, error) {
	appName, meta := upload.appName, upload.meta

	ch.removeStaleUploads(appName, upload.tarballPath, time.Now())

	domain := Coalesce(meta.Domain, "localhost")

	err := validateDomain(domain)
	if err != nil {
		return nil, err
	}

	log.Printf("[ship] App=%s domain=%s mode=%s pkg=%s", appName, domain, meta.OutputMode, meta.PackageManager)

	releaseID := requestedID
	if releaseID == "" {
		releaseID = newShipReleaseID(time.Now(), meta.GitCommit)
	}

	releaseDir := filepath.Join(ch.dirs().apps, appName, "releases", releaseID)

	if requestedID != "" && isRealDir(releaseDir) {
		log.Printf("[stage] Release %s is already staged at %s; keeping it", releaseID, releaseDir)
	} else {
		releaseDir, err = ch.placeShipRelease(appName, releaseID, upload.tmpDir)
		if err != nil {
			return nil, err
		}

		ch.fingerprintShipRelease(hostsec.DefaultIntegrityDir, appName, releaseID, releaseDir)
		// Until it goes live, the release is only staged: if it never does,
		// pruning deletes it instead of counting it as history.
		markReleaseStaged(filepath.Join(ch.dirs().apps, appName), releaseID)
	}

	dopplerToken, _ := StringArg(args, "dopplerToken")

	return newReleaseContext(appName, domain, releaseDir, releaseID, dopplerToken, upload.tarballPath, meta), nil
}

// isRealDir reports whether path is a directory and not a symlink to one.
func isRealDir(path string) bool {
	info, err := os.Lstat(path)

	return err == nil && info.IsDir()
}

// handleStage is `nextdeployd stage`: the first half of a fleet deploy. It
// stages the upload as the release id the CLI chose and copies the release's
// static chunks into shared_static now, before any server switches. Once
// every server is staged, every server can serve both the old and the new
// chunks, so a browser that moves between servers mid-deploy never gets a
// ChunkLoadError. Traffic does not move.
func (ch *CommandHandler) handleStage(args map[string]any) wire.Response {
	releaseID, present := StringArg(args, argReleaseID)
	if !present || releaseID == "" {
		return commandHandlerFailure(errMissingReleaseIDArg.Error())
	}

	staged, unlock, err := ch.stageRelease(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}
	defer unlock()

	sharedStaticDir := filepath.Join(ch.dirs().apps, staged.AppName, "shared_static")

	err = syncSharedStatic(staged.ReleaseDir, filepath.Join(staged.DistDir, "static"), sharedStaticDir)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	// The release is on disk; the upload has done its job.
	removeFileBestEffort("[stage]", staged.TarballPath)

	return commandHandlerSuccess(fmt.Sprintf("Staged release %s for %s", staged.ReleaseID, staged.AppName))
}

// handleActivate is `nextdeployd activate`: the second half of a fleet
// deploy. It starts a staged release, gates it on its health check and
// switches traffic to it. If the gate fails, activateRelease puts the
// previous release back, as ship always has. Activating the live release
// again is a successful no-op, so a retried `ship --all` is safe.
func (ch *CommandHandler) handleActivate(args map[string]any) wire.Response {
	appName, err := requireAppNameArg(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	releaseID, present := StringArg(args, argReleaseID)
	if !present || releaseID == "" {
		return commandHandlerFailure(errMissingReleaseIDArg.Error())
	}

	err = validateReleaseID(releaseID)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return commandHandlerFailure(ch.deployLocks.refusal(appName))
	}
	defer release()

	staged, err := ch.stagedReleaseContext(appName, releaseID, args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	active := ch.activeReleaseID(appName)
	if active == releaseID {
		clearStagedMarker(filepath.Join(ch.dirs().apps, appName), releaseID)

		return commandHandlerSuccess(fmt.Sprintf("Release %s is already active for %s", releaseID, appName))
	}

	log.Printf("[activate] Activating staged release %s for %s", releaseID, appName)

	return ch.activateRelease(staged)
}

// stagedReleaseContext describes a release already on disk for activation.
func (ch *CommandHandler) stagedReleaseContext(
	appName, releaseID string, args map[string]any,
) (*ReleaseContext, error) {
	releaseDir := filepath.Join(ch.dirs().apps, appName, "releases", releaseID)
	if !isRealDir(releaseDir) {
		return nil, fmt.Errorf("release %s %w", releaseID, errReleaseNotStaged)
	}

	meta, err := readMetadata(releaseDir)
	if err != nil {
		return nil, fmt.Errorf("release %s %w: %w", releaseID, errReleaseNotStaged, err)
	}

	domain := Coalesce(meta.Domain, "localhost")

	err = validateDomain(domain)
	if err != nil {
		return nil, err
	}

	dopplerToken, _ := StringArg(args, "dopplerToken")

	return newReleaseContext(appName, domain, releaseDir, releaseID, dopplerToken, "", meta), nil
}

// activeReleaseID is the release the app's `current` symlink points at. That
// link is the only record of what is live: once releases can be staged
// without going live, the newest directory is no longer the live one. It is
// "" when the app has no current release (or the link can't be read).
func (ch *CommandHandler) activeReleaseID(appName string) string {
	target, exists, err := readSymlinkTarget(filepath.Join(ch.dirs().apps, appName, "current"))
	if err != nil || !exists {
		return ""
	}

	return filepath.Base(target)
}
