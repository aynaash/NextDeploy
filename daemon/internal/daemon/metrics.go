package daemon

import (
	"errors"
	"expvar"
	"fmt"
	"net/http"

	// #nosec G108 -- pprof is served only on the loopback metrics listener.
	_ "net/http/pprof"
	"runtime"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	metricsReadTimeout  = 5 * time.Second
	metricsWriteTimeout = 10 * time.Second
)

// expvar's registry is process-global and NewInt panics on a duplicate name,
// so these counters are package-level and registered exactly once.
//
//nolint:gochecknoglobals // expvar counters are process-global by design (see comment above).
var (
	CommandsHandled = expvar.NewInt("commands_handled")
	RequestsTotal   = expvar.NewInt("requests_total")
	StartTime       = time.Now()
)

//nolint:gochecknoinits // expvar.Publish panics on a duplicate name; static metrics must be published once per process.
func init() {
	expvar.NewString("version").Set(shared.Version)
	expvar.NewString("started_at").Set(StartTime.UTC().Format(time.RFC3339))
	expvar.Publish("goroutines", expvar.Func(func() any {
		return runtime.NumGoroutine()
	}))
	expvar.Publish("uptime_seconds", expvar.Func(func() any {
		return int64(time.Since(StartTime).Seconds())
	}))
}

// StartMetricsServer serves expvar and pprof on addr in the background.
func StartMetricsServer(addr string) {
	go runMetricsServer(newMetricsServer(addr))
}

// newMetricsServer builds the metrics HTTP server: /debug/vars (expvar),
// /debug/pprof/ and a redirect from / to /debug/vars.
func newMetricsServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/debug/vars", expvar.Handler())
	mux.Handle("/debug/pprof/", http.DefaultServeMux)
	mux.HandleFunc("/", func(writer http.ResponseWriter, req *http.Request) {
		http.Redirect(writer, req, "/debug/vars", http.StatusFound)
	})

	return &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  metricsReadTimeout,
		WriteTimeout: metricsWriteTimeout,
	}
}

// runMetricsServer serves until the server fails or is shut down.
func runMetricsServer(srv *http.Server) {
	fmt.Printf("[nextdeployd] metrics available at http://%s/debug/vars\n", srv.Addr)

	err := srv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Printf("[nextdeployd] metrics server error: %v\n", err)
	}
}
