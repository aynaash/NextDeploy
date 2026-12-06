package agenttrace

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

// dashboardHTML is the single-page trace dashboard served at "/".
//
//go:embed dashboard.html
var dashboardHTML string

const (
	// traceUIReadHeaderTimeout bounds how long a client may take to send headers.
	traceUIReadHeaderTimeout = 5 * time.Second
	headerContentType        = "Content-Type"
)

// StartTraceUI launches the embedded local dashboard on the specified port.
func StartTraceUI(projectDir string, port int) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	server := &http.Server{
		Addr:              addr,
		Handler:           newTraceMux(projectDir),
		ReadHeaderTimeout: traceUIReadHeaderTimeout,
	}

	err := server.ListenAndServe()
	if err != nil {
		return fmt.Errorf("serve trace UI on %s: %w", addr, err)
	}

	return nil
}

// newTraceMux routes the dashboard page and its two JSON/text APIs.
func newTraceMux(projectDir string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", serveDashboard)
	mux.HandleFunc("/api/status", statusHandler(projectDir))
	mux.HandleFunc("/api/diff", diffHandler(projectDir))

	return mux
}

func serveDashboard(writer http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/" {
		http.NotFound(writer, req)

		return
	}

	writer.Header().Set(headerContentType, "text/html; charset=utf-8")
	writeBody(writer, []byte(dashboardHTML))
}

func statusHandler(projectDir string) http.HandlerFunc {
	return func(writer http.ResponseWriter, req *http.Request) {
		writer.Header().Set(headerContentType, "application/json")

		err := json.NewEncoder(writer).Encode(statusPayload(req.Context(), projectDir))
		if err != nil {
			log.Printf("agenttrace: encode status: %v", err)
		}
	}
}

// statusPayload gathers everything the dashboard shows. Each part is best
// effort: a missing checkpoint, events file or git repo becomes null.
func statusPayload(ctx context.Context, projectDir string) map[string]any {
	events, err := ReadEvents(projectDir)
	if err != nil {
		events = nil
	}

	return map[string]any{
		"checkpoint":     checkpointOrNil(projectDir),
		"events":         events,
		"modified_files": modifiedFilesOrNil(ctx, projectDir),
		"branch":         branchOrDefault(ctx, projectDir),
		"trace_dir":      GetTraceDir(projectDir),
	}
}

func diffHandler(projectDir string) http.HandlerFunc {
	return func(writer http.ResponseWriter, req *http.Request) {
		writer.Header().Set(headerContentType, "text/plain; charset=utf-8")

		out, err := gitDiffOrStatus(req.Context(), projectDir)
		if err != nil {
			http.Error(writer, fmt.Sprintf("Failed to get git diff: %v", err), http.StatusInternalServerError)

			return
		}

		writeBody(writer, out)
	}
}

// writeBody writes body to the response. A failed write means the client went
// away, so it is only logged.
func writeBody(writer http.ResponseWriter, body []byte) {
	_, err := writer.Write(body)
	if err != nil {
		log.Printf("agenttrace: write response: %v", err)
	}
}
