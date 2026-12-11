//go:build sim

package sim

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	releaseBig = "big"
	blobMB     = 120

	rttS1 = 80 * time.Millisecond
	rttS2 = 200 * time.Millisecond

	// sftpWindow is what the upload keeps in flight: 64 requests of 32 KiB
	// (A's ReadFromWithConcurrency at the client's default concurrency).
	sftpWindow = 64 * 32 * 1024
	// s1Slack is the plan's pass rule: within 1.5x of the ideal time.
	s1Slack = 1.5

	bytesPerMB      = 1e6
	outputPoll      = 20 * time.Millisecond
	cancelAfterSize = 5 * bytesPerMB
	uploadDir       = "/opt/nextdeploy/uploads"
)

var uploadingRe = regexp.MustCompile(`Uploading (\S+) to `)

// uploadTiming is one ship's upload as the CLI reported it.
type uploadTiming struct {
	run      CLIRun
	upload   time.Duration
	tarball  string
	sizeByte int64
}

// shipTimed runs ship and times its upload from the "Uploading" line to the
// "Upload complete" line, as they stream.
func (s *Scenario) shipTimed(app *App) uploadTiming {
	s.T.Helper()

	started, err := s.CLI.Start(s.Ctx(), app, "ship")
	s.Must(err, "start ship")

	var begin, end time.Time

	done := make(chan CLIRun, 1)

	go func() { done <- started.Wait() }()

	var run CLIRun

poll:
	for {
		select {
		case run = <-done:
			break poll
		case <-time.After(outputPoll):
			out := started.Output()
			if begin.IsZero() && strings.Contains(out, "Uploading ") {
				begin = time.Now()
			}

			if end.IsZero() && strings.Contains(out, "Upload complete") {
				end = time.Now()
			}
		}
	}

	s.MustCLI(run)

	if begin.IsZero() || end.IsZero() {
		s.T.Fatalf("ship output has no upload lines:\n%s", tail(run.Output))
	}

	timing := uploadTiming{run: run, upload: end.Sub(begin), tarball: "", sizeByte: 0}

	if match := uploadingRe.FindStringSubmatch(run.Output); match != nil {
		timing.tarball = match[1]
		if !filepath.IsAbs(timing.tarball) {
			timing.tarball = filepath.Join(app.Dir, timing.tarball)
		}

		info, statErr := os.Stat(timing.tarball)
		s.Must(statErr, "stat tarball")

		timing.sizeByte = info.Size()
	}

	return timing
}

func mbps(size int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}

	return float64(size) / bytesPerMB / d.Seconds()
}

// TestS1_UploadAt80ms: a 120 MB tarball over 80 ms RTT. Pass: the upload
// takes at most 1.5x size / min(bandwidth, 64*32KiB/RTT), with bandwidth
// measured by the same upload without added delay.
func TestS1_UploadAt80ms(t *testing.T) {
	Run(t, "S1", "upload a 120 MB tarball at 80 ms RTT", func(scn *Scenario) {
		node := scn.Node(1)
		app := scn.App(AppVariant{Release: releaseBig, BlobMB: blobMB}, false, node)
		scn.Prepare(app)

		base := scn.shipTimed(app)
		bandwidth := mbps(base.sizeByte, base.upload)

		scn.Must(node.Netem(scn.Ctx(), rttS1, 0), "netem")

		shaped := scn.shipTimed(app)
		scn.Must(node.ClearNetem(scn.Ctx()), "clear netem")

		if base.sizeByte == 0 || shaped.sizeByte == 0 {
			scn.T.Fatalf("ship output names no tarball to size (no delay: %d B, 80 ms: %d B)",
				base.sizeByte, shaped.sizeByte)
		}

		windowCap := float64(sftpWindow) / bytesPerMB / rttS1.Seconds()
		ideal := float64(shaped.sizeByte) / bytesPerMB / min(bandwidth, windowCap)
		actual := shaped.upload.Seconds()

		scn.Metric("tarball_mb", float64(shaped.sizeByte)/bytesPerMB)
		scn.Metric("upload_mb_s_no_delay", bandwidth)
		scn.Metric("upload_s_no_delay", base.upload.Seconds())
		scn.Metric("upload_mb_s_80ms", mbps(shaped.sizeByte, shaped.upload))
		scn.Metric("upload_s_80ms", actual)
		scn.Metric("window_cap_mb_s", windowCap)
		scn.Metric("ideal_s", ideal)
		scn.Metric("ratio_to_ideal", actual/ideal)
		scn.Metric("serial_upload_would_take_s", float64(shaped.sizeByte)/(32*1024/rttS1.Seconds()))

		scn.Checkf("upload within 1.5x of ideal", Holds(actual <= s1Slack*ideal),
			"%.1fs for %.0f MB at 80 ms; ideal %.1fs (bandwidth %.1f MB/s, window cap %.1f MB/s)",
			actual, float64(shaped.sizeByte)/bytesPerMB, ideal, bandwidth, windowCap)

		scn.WaitServing(DirectDoor(node), releaseBig, serveTimeout)
	})
}

// remoteUploads lists regular files in the node's upload dir with sizes.
func (s *Scenario) remoteUploads(node *Node) map[string]int64 {
	s.T.Helper()

	out, err := node.Exec(s.Ctx(), "find "+uploadDir+" -type f -printf '%s %p\\n'")
	s.Must(err, "list uploads")

	files := make(map[string]int64)

	for line := range strings.SplitSeq(out, "\n") {
		sizeText, name, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}

		size, convErr := strconv.ParseInt(sizeText, 10, 64)
		if convErr == nil {
			files[name] = size
		}
	}

	return files
}

// TestS2_CancelMidUpload: SIGINT during the upload. Pass: no file left in
// /opt/nextdeploy/uploads, and the next ship works.
func TestS2_CancelMidUpload(t *testing.T) {
	Run(t, "S2", "Ctrl-C mid-upload leaves nothing behind; the next ship works", func(scn *Scenario) {
		node := scn.Node(1)
		app := scn.App(AppVariant{Release: releaseBig, BlobMB: blobMB}, false, node)
		scn.Prepare(app)

		// A slow link so the upload is still running when Ctrl-C lands.
		scn.Must(node.Netem(scn.Ctx(), rttS2, 0), "netem")

		started, err := scn.CLI.Start(scn.Ctx(), app, "ship")
		scn.Must(err, "start ship")

		var partial int64

		err = waitFor(scn.Ctx(), serveTimeout, outputPoll*10, "upload under way", func() error {
			for _, size := range scn.remoteUploads(node) {
				if size >= cancelAfterSize {
					partial = size

					return nil
				}
			}

			return fmt.Errorf("%w: no partial upload yet", errWaitTimedOut)
		})
		scn.Must(err, "wait for the upload")

		interruptAt := time.Now()

		scn.Must(started.Interrupt(), "SIGINT")

		run := started.Wait()

		scn.Metric("partial_mb_at_cancel", float64(partial)/bytesPerMB)
		scn.Metric("exit_after_sigint_s", time.Since(interruptAt).Seconds())
		scn.Checkf("ship exits non-zero", Holds(run.Err != nil), "err=%v", run.Err)

		left := scn.remoteUploads(node)
		scn.Checkf("no file left in "+uploadDir, Holds(len(left) == 0), "left: %v", left)

		scn.Must(node.ClearNetem(scn.Ctx()), "clear netem")

		scn.Ship(app)
		scn.WaitServing(DirectDoor(node), releaseBig, serveTimeout)
		scn.Checkf("next ship works", Holds(true), "release %s serving", releaseBig)
	})
}
