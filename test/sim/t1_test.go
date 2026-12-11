//go:build sim

package sim

import (
	"context"
	"sync"
	"testing"
	"time"
)

const (
	serveTimeout  = 2 * time.Minute
	settleAfter   = 10 * time.Second
	tabsS3        = 200
	thinkS3       = time.Second
	releaseN      = "n"
	releaseN1     = "n1"
	proofTabs     = 20
	proofDuration = 15 * time.Second
)

// shipUnderLoad ships app while tabs keep clicking, then lets them run on
// for settleAfter. It returns the ship's start and end.
func (s *Scenario) shipUnderLoad(door *FrontDoor, tabs []*Tab, think time.Duration, app *App) (start, end time.Time) {
	s.T.Helper()

	loadCtx, stop := context.WithCancel(s.Ctx())

	var group sync.WaitGroup

	group.Go(func() { RunTabs(loadCtx, tabs, think) })

	start = time.Now()

	s.Ship(app)

	end = time.Now()

	s.WaitServing(door, app.Variant.Release, serveTimeout)
	sleepCtx(s.Ctx(), settleAfter)
	stop()
	group.Wait()

	return start, end
}

// TestS3_ShipUnderOpenTabs: ship N -> N+1 with 200 tabs open on N.
// Pass: 0 chunk-404, 0 action-not-found, 0 5xx.
func TestS3_ShipUnderOpenTabs(t *testing.T) {
	Run(t, "S3", "ship N -> N+1 with 200 tabs open on N", func(scn *Scenario) {
		node := scn.Node(1)
		appN := scn.App(AppVariant{Release: releaseN, BlobMB: 0}, false, node)
		appN1 := scn.App(AppVariant{Release: releaseN1, BlobMB: 0}, false, node)

		scn.Prepare(appN)
		scn.Ship(appN)

		door := DirectDoor(node)
		scn.WaitServing(door, releaseN, serveTimeout)

		tabs := OpenTabs(scn.Ctx(), door, scn.Rec, LoadOptions{Tabs: tabsS3, Seed: 3})
		loaded := countLoaded(tabs, releaseN)
		scn.Checkf("all tabs loaded on N", Holds(loaded == tabsS3), "%d/%d tabs on release %s", loaded, tabsS3, releaseN)

		start, end := scn.shipUnderLoad(door, tabs, thinkS3, appN1)
		scn.Metric("deploy_duration_s", end.Sub(start).Seconds())

		stats := scn.Rec.Stats()
		scn.Visitors(&stats)
		scn.Checkf("0 chunk-404", Holds(stats.Classes[ClassChunk404] == 0), "%d", stats.Classes[ClassChunk404])
		scn.Checkf("0 action-not-found", Holds(stats.Classes[ClassActionNotFound] == 0), "%d",
			stats.Classes[ClassActionNotFound])
		scn.Checkf("0 5xx", Holds(stats.Classes[Class5xx] == 0), "%d", stats.Classes[Class5xx])
		// Not in the plan's rule, but a chunk or action a visitor cannot
		// load is broken whatever its status: without this a 403 on every
		// chunk would pass.
		scn.Checkf("0 other failures (conn-error, 4xx)", Holds(stats.Classes[ClassOther]+stats.Classes[ClassConnError] == 0),
			"%s", formatClasses(stats.Classes))
		scn.Checkf("tabs saw N+1", Holds(stats.Releases[releaseN1].Count > 0), "%d answers from %s",
			stats.Releases[releaseN1].Count, releaseN1)
	})
}

func countLoaded(tabs []*Tab, release string) int {
	loaded := 0

	for _, tab := range tabs {
		if tab.Release == release {
			loaded++
		}
	}

	return loaded
}
