//go:build sim

package sim

import (
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	proofThink = 200 * time.Millisecond
	proofSeed  = 7
	pingCount  = 5
)

// TestProof_BrokenDeployReportsChunk404 proves the visitor simulator can
// fail: after N -> N+1, the old release's chunks are deleted from the node by
// hand, and tabs still on N must report chunk-404. A control run on the
// intact deploy first must report none.
//
// Both runs use tabs restored from a snapshot taken while N was live: a tab
// that reloads on an RSC mismatch moves to N+1, so tabs kept from the
// control would no longer hold N's chunks by the time they are deleted.
func TestProof_BrokenDeployReportsChunk404(t *testing.T) {
	Run(t, "proof", "deleting old chunks by hand must show up as chunk-404", func(scn *Scenario) {
		node := scn.Node(1)
		appN := scn.App(AppVariant{Release: releaseN, BlobMB: 0}, false, node)
		appN1 := scn.App(AppVariant{Release: releaseN1, BlobMB: 0}, false, node)

		scn.Prepare(appN)
		scn.Ship(appN)

		door := DirectDoor(node)
		scn.WaitServing(door, releaseN, serveTimeout)

		opened := OpenTabs(scn.Ctx(), door, scn.Rec, LoadOptions{Tabs: proofTabs, Seed: proofSeed})
		scn.Checkf("tabs loaded on N", Holds(countLoaded(opened, releaseN) == proofTabs), "%d/%d",
			countLoaded(opened, releaseN), proofTabs)

		snapshot := snapshotTabs(opened)

		scn.Ship(appN1)
		scn.WaitServing(door, releaseN1, serveTimeout)

		fresh := NewTab(door, NewRecorder(), 1)
		scn.Must(fresh.Load(scn.Ctx()), "load a tab on N+1")

		oldOnly := oldOnlyChunks(snapshot, fresh.Chunks)
		scn.Metric("old_only_chunks", len(oldOnly))
		scn.Checkf("N and N+1 differ in chunks", Holds(len(oldOnly) > 0), "%d chunks only N references", len(oldOnly))

		// Control: the intact deploy serves N's chunks to N's tabs.
		control := scn.staleRun(door, snapshot)
		scn.Metric("control_requests", control.Requests)
		scn.Metric("control_chunk_404", control.Classes[ClassChunk404])
		scn.Checkf("control: intact deploy has 0 chunk-404", Holds(control.Classes[ClassChunk404] == 0),
			"%d requests, %s", control.Requests, formatClasses(control.Classes))

		scn.Metric("files_deleted", scn.deleteChunks(node, oldOnly))

		broken := scn.staleRun(door, snapshot)
		scn.Visitors(&broken)
		scn.Metric("broken_chunk_404", broken.Classes[ClassChunk404])
		scn.Checkf("broken deploy reports chunk-404 > 0", Holds(broken.Classes[ClassChunk404] > 0),
			"%d requests, %s", broken.Requests, formatClasses(broken.Classes))
	})
}

// snapshotTabs copies what each loaded tab knows about its release.
func snapshotTabs(tabs []*Tab) []Tab {
	snapshot := make([]Tab, 0, len(tabs))
	for _, tab := range tabs {
		snapshot = append(snapshot, Tab{
			door: tab.door, rec: nil, rng: nil,
			Release: tab.Release, ActionID: tab.ActionID, Chunks: slices.Clone(tab.Chunks),
		})
	}

	return snapshot
}

// staleRun restores the snapshot as live tabs, lets them click for
// proofDuration and summarizes what they saw.
func (s *Scenario) staleRun(door *FrontDoor, snapshot []Tab) VisitorStats {
	tabs := make([]*Tab, 0, len(snapshot))

	for index := range snapshot {
		tab := NewTab(door, s.Rec, proofSeed+uint64(index)) // #nosec G115 -- index is a small tab number.
		tab.Release = snapshot[index].Release
		tab.ActionID = snapshot[index].ActionID
		tab.Chunks = slices.Clone(snapshot[index].Chunks)
		tabs = append(tabs, tab)
	}

	start := time.Now()
	stop := s.runInBackground(tabs, proofThink)
	sleepCtx(s.Ctx(), proofDuration)
	stop()

	return summarize(s.Rec.Observations(start, time.Now()), nil)
}

// deleteChunks removes every file named like one of chunks under
// /opt/nextdeploy (the release and the shared static store) and returns how
// many went.
func (s *Scenario) deleteChunks(node *Node, chunks []string) int {
	deleted := 0

	for _, chunk := range chunks {
		out, err := node.Exec(s.Ctx(), "find /opt/nextdeploy -type f -name '"+path.Base(chunk)+
			"' -print -delete | wc -l")
		s.Must(err, "delete "+chunk)

		count, convErr := strconv.Atoi(strings.TrimSpace(out))
		if convErr == nil {
			deleted += count
		}
	}

	return deleted
}

// oldOnlyChunks returns chunks the N tabs hold that N+1 does not reference.
func oldOnlyChunks(snapshot []Tab, current []string) []string {
	keep := make(map[string]bool, len(current))
	for _, chunk := range current {
		keep[chunk] = true
	}

	seen := make(map[string]bool)

	var old []string

	for index := range snapshot {
		for _, chunk := range snapshot[index].Chunks {
			if !keep[chunk] && !seen[chunk] {
				seen[chunk] = true
				old = append(old, chunk)
			}
		}
	}

	return old
}

// TestHarness_FrontDoorsAndNetem checks the parts of the harness the T1/T2
// scenarios do not lean on yet: HAProxy in front of a node, redis, and the
// netem helper's added round trip.
func TestHarness_FrontDoorsAndNetem(t *testing.T) {
	Run(t, "harness", "HAProxy front door, redis, netem round trip", func(scn *Scenario) {
		node := scn.Node(1)
		app := scn.App(AppVariant{Release: releaseN, BlobMB: 0}, false, node)
		scn.Prepare(app)
		scn.Ship(app)

		scn.Must(scn.Topo.StartLB(scn.Ctx(), node), "start HAProxy")

		lb := NewFrontDoor("lb", scn.Topo.LBAddr, "http")
		scn.WaitServing(lb, releaseN, serveTimeout)

		status, body := lb.Probe(scn.Ctx(), "/api/health")
		scn.Checkf("HAProxy serves the app", Holds(status == http.StatusOK && releaseOf(body) == "" &&
			strings.Contains(body, `"release":"`+releaseN+`"`)), "status %d body %s", status, body)

		redisAddr, err := scn.Topo.StartRedis(scn.Ctx())
		scn.Checkf("redis answers PING", Holds(err == nil), "%s: %v", redisAddr, err)

		before := scn.pingRTT(node)

		scn.Must(node.Netem(scn.Ctx(), rttS1, 0), "netem")
		shaped := scn.pingRTT(node)
		scn.Must(node.ClearNetem(scn.Ctx()), "clear netem")

		added := shaped - before
		scn.Metric("rtt_ms_before", before)
		scn.Metric("rtt_ms_netem_80", shaped)
		scn.Checkf("netem adds 80 ms of round trip", Holds(added >= 75 && added <= 95), "%.1f ms -> %.1f ms", before, shaped)
	})
}

// pingRTT pings the node's public address from the mirror container and
// returns the average round trip in ms.
func (s *Scenario) pingRTT(node *Node) float64 {
	s.T.Helper()

	out, err := docker(s.Ctx(), "exec", outsider, "ping", "-c", strconv.Itoa(pingCount), "-q", node.PublicIP)
	s.Must(err, "ping")

	// busybox: "round-trip min/avg/max = 0.071/0.093/0.123 ms"
	_, stats, found := strings.Cut(out, " = ")
	if !found {
		s.T.Fatalf("unexpected ping output: %s", out)
	}

	parts := strings.Split(strings.TrimSuffix(strings.TrimSpace(stats), " ms"), "/")
	if len(parts) < 2 {
		s.T.Fatalf("unexpected ping output: %s", out)
	}

	avg, err := strconv.ParseFloat(parts[1], 64)
	s.Must(err, "parse ping")

	return avg
}
