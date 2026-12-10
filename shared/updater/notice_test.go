package updater

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Regression (B9): the update check printed from its own goroutine, at any
// point in the command's output, and nobody waited for it. Now it only
// returns text, and Print writes it when the caller is done.
func TestStartCheck_HoldsNoticeUntilPrint(t *testing.T) {
	srv, _ := sequenceServer(t, okRelease(t))
	upd, updOut := testUpdater(t, newFakeRunner(nil))
	upd.apiURL = srv.URL

	notice := upd.startCheck(context.Background(), "v1.0.0")

	text := <-notice.result
	notice.result <- text // put it back for Print.

	if updOut.Len() != 0 {
		t.Fatalf("the check wrote before Print: %q", updOut)
	}

	var out bytes.Buffer

	notice.Print(&out, time.Second)

	if !strings.Contains(out.String(), "Update available: v1.0.0 -> v2.0.0") {
		t.Fatalf("Print output = %q", out.String())
	}
}

// A check that does not finish inside the wait is dropped and canceled.
func TestNoticePrint_BoundedWait(t *testing.T) {
	canceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
		close(canceled)
	}))
	t.Cleanup(srv.Close)

	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.apiURL = srv.URL

	notice := upd.startCheck(context.Background(), "v1.0.0")

	var out bytes.Buffer

	start := time.Now()

	notice.Print(&out, 50*time.Millisecond)

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Print waited %v, want about 50ms", elapsed)
	}

	if out.Len() != 0 {
		t.Fatalf("a late check must print nothing, got %q", out.String())
	}

	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Print must cancel the check's request")
	}
}

// latestRelease prints a rate-limit message to errOut; the background check
// must not, or it lands mid-command.
func TestStartCheck_RateLimitMessageIsSilenced(t *testing.T) {
	resetSec := time.Now().Add(time.Minute).Unix()
	srv, _ := sequenceServer(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set(rateLimitHeader, strconv.FormatInt(resetSec, 10))
		writer.WriteHeader(http.StatusForbidden)
	})
	upd, updOut := testUpdater(t, newFakeRunner(nil))
	upd.apiURL = srv.URL

	var out bytes.Buffer

	upd.startCheck(context.Background(), "v1.0.0").Print(&out, 5*time.Second)

	if updOut.Len() != 0 || out.Len() != 0 {
		t.Fatalf("rate-limited check must be silent: errOut %q, notice %q", updOut, out.String())
	}
}

func TestNoticePrint_NilIsNoop(t *testing.T) {
	var (
		notice *Notice
		out    bytes.Buffer
	)

	notice.Print(&out, time.Second)

	if out.Len() != 0 {
		t.Fatalf("nil notice printed %q", out.String())
	}
}
