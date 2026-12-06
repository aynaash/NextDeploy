package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	cfshared "github.com/cloudflare/cloudflare-go/v6/shared"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/cli/internal/logs"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// observabilityDefaultSince is the look-back window when QueryOptions.Since is unset.
	observabilityDefaultSince = 15 * time.Minute
	// observabilityDefaultMaxEvents caps fetched events when QueryOptions.MaxEvents is unset.
	observabilityDefaultMaxEvents = 2000
	// observabilityPageSize is the per-request event limit.
	observabilityPageSize = 500
)

// QueryOptions configures historical Cloudflare Workers Observability queries.
type QueryOptions struct {
	Since       time.Duration
	RouteFilter string
	OwnerFilter logs.Owner
	ErrorsOnly  bool
	MaxEvents   int
	NDJSONOut   io.Writer
}

// telemetryQueryWindow is the fixed part of one QueryLogs run shared by every page request.
type telemetryQueryWindow struct {
	workerName string
	queryID    string
	fromMs     float64
	toMs       float64
	errorsOnly bool
}

// QueryLogs fetches recent telemetry events for the Worker via Cloudflare's Workers Observability API,
// merges multi-fragment request logs, classifies fault ownership, and returns an AnalysisReport.
func (p *CloudflareProvider) QueryLogs(
	ctx context.Context, cfg *config.NextDeployConfig, opts QueryOptions,
) (*logs.AnalysisReport, error) {
	if opts.Since <= 0 {
		opts.Since = observabilityDefaultSince
	}

	maxEvents := opts.MaxEvents
	if maxEvents <= 0 {
		maxEvents = observabilityDefaultMaxEvents
	}

	now := time.Now().UTC()
	window := telemetryQueryWindow{
		workerName: p.getWorkerName(cfg),
		queryID:    fmt.Sprintf("nextdeploy-logs-%d", now.UnixNano()),
		fromMs:     float64(now.Add(-opts.Since).UnixMilli()),
		toMs:       float64(now.UnixMilli()),
		errorsOnly: opts.ErrorsOnly,
	}

	collector := logs.NewStreamCollector(logs.AnalyzeOptions{
		RouteFilter:     opts.RouteFilter,
		OwnerFilter:     opts.OwnerFilter,
		AllLevels:       !opts.ErrorsOnly,
		RawNDJSONOut:    nil,
		MergedNDJSONOut: opts.NDJSONOut,
	})

	err := p.collectTelemetryPages(ctx, &window, maxEvents, collector)
	if err != nil {
		return nil, err
	}

	report := collector.Finalize()

	// The collector swallows NDJSON write failures while streaming; surface
	// them here so `logs --out` never reports success over a truncated file.
	err = collector.Err()
	if err != nil {
		return nil, fmt.Errorf("write merged NDJSON output: %w", err)
	}

	return report, nil
}

// collectTelemetryPages pages through the telemetry query, feeding every
// event into collector, until maxEvents are fetched or the pages run out.
func (p *CloudflareProvider) collectTelemetryPages(
	ctx context.Context, window *telemetryQueryWindow, maxEvents int, collector *logs.StreamCollector,
) error {
	offset := ""
	fetched := 0

	for fetched < maxEvents {
		limit := min(observabilityPageSize, maxEvents-fetched)

		events, err := p.fetchTelemetryPage(ctx, window, limit, offset)
		if err != nil {
			return err
		}

		for i := range events {
			entry := telemetryEventToExportEntry(&events[i])
			collector.Add(&entry)
		}

		fetched += len(events)

		next, more := nextTelemetryOffset(events, limit, offset)
		if !more {
			return nil
		}

		offset = next
	}

	return nil
}

// fetchTelemetryPage runs one telemetry query and returns its events (empty
// when the API returned nothing).
func (p *CloudflareProvider) fetchTelemetryPage(
	ctx context.Context, window *telemetryQueryWindow, limit int, offset string,
) ([]workers.ObservabilityTelemetryQueryResponseEventsEvent, error) {
	resp, err := p.cf.Workers.Observability.Telemetry.Query(ctx,
		buildTelemetryQueryParams(p.accountID, window, limit, offset))
	if err != nil {
		return nil, fmt.Errorf("cloudflare observability query failed: %w", err)
	}

	if resp == nil {
		return nil, nil
	}

	return resp.Events.Events, nil
}

// nextTelemetryOffset returns the offset for the next page and whether one
// should be fetched: not after an empty or short page, an event without an
// ID, or a page that ends on the offset it started from.
func nextTelemetryOffset(
	events []workers.ObservabilityTelemetryQueryResponseEventsEvent, limit int, offset string,
) (string, bool) {
	if len(events) == 0 || len(events) < limit {
		return "", false
	}

	lastID := events[len(events)-1].Metadata.ID
	if lastID == "" || lastID == offset {
		return "", false
	}

	return lastID, true
}

// buildTelemetryQueryParams builds one page request: events of the Worker
// (optionally errors only) in the window, starting after offset when set.
func buildTelemetryQueryParams(
	accountID string, window *telemetryQueryWindow, limit int, offset string,
) workers.ObservabilityTelemetryQueryParams {
	filters := []workers.ObservabilityTelemetryQueryParamsParametersFilterUnion{
		telemetryServiceFilter(window.workerName),
	}
	if window.errorsOnly {
		filters = append(filters, telemetryErrorFilter())
	}

	params := workers.ObservabilityTelemetryQueryParams{
		AccountID: cloudflare.F(accountID),
		QueryID:   cloudflare.F(window.queryID),
		Timeframe: cloudflare.F(workers.ObservabilityTelemetryQueryParamsTimeframe{
			From: cloudflare.F(window.fromMs),
			To:   cloudflare.F(window.toMs),
		}),
		View:  cloudflare.F(workers.ObservabilityTelemetryQueryParamsViewEvents),
		Limit: cloudflare.F(float64(limit)),
		Parameters: cloudflare.F(workers.ObservabilityTelemetryQueryParamsParameters{
			Datasets:          cloudflare.F([]string{"cloudflare-workers"}),
			FilterCombination: cloudflare.F(workers.ObservabilityTelemetryQueryParamsParametersFilterCombinationAnd),
			Filters:           cloudflare.F(filters),
		}),
	}
	if offset != "" {
		params.Offset = cloudflare.F(offset)
	}

	return params
}

// telemetryServiceFilter matches events emitted by the named Worker.
func telemetryServiceFilter(
	workerName string,
) workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeaf {
	type leafValue = workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafValueUnion

	var value leafValue = cfshared.UnionString(workerName)

	return workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeaf{
		Key: cloudflare.F("$metadata.service"),
		Kind: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafKindFilter),
		Operation: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafOperationEq),
		Type: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafTypeString),
		Value: cloudflare.F(value),
	}
}

// telemetryErrorFilter matches events that carry an error.
func telemetryErrorFilter() workers.
	ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeaf {
	return workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeaf{
		Key: cloudflare.F("$metadata.error"),
		Kind: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafKindFilter),
		Operation: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafOperationExists),
		Type: cloudflare.F(
			workers.ObservabilityTelemetryQueryParamsParametersFiltersWorkersObservabilityFilterLeafTypeString),
	}
}

// telemetryEventToExportEntry maps one observability query event onto the
// export entry shape the log collector renders.
func telemetryEventToExportEntry(event *workers.ObservabilityTelemetryQueryResponseEventsEvent) logs.CFExportEntry {
	var noWorkerEvent logs.CFExportWorkersEvent

	entry := logs.CFExportEntry{
		Source:    logs.CFExportSource{Level: "", Message: nil},
		Timestamp: logs.FlexTimestamp(time.UnixMilli(event.Timestamp).UTC().Format(time.RFC3339Nano)),
		Metadata: logs.CFExportMetadata{
			ID:        event.Metadata.ID,
			RequestID: event.Metadata.RequestID,
			RayID:     "",
			TraceID:   event.Metadata.TraceID,
			Level:     event.Metadata.Level,
			Error:     event.Metadata.Error,
			Message:   event.Metadata.Message,
			Trigger:   event.Metadata.Trigger,
			Service:   event.Metadata.Service,
		},
		Workers: logs.CFExportWorkers{
			Event:      noWorkerEvent,
			ScriptName: event.Workers.ScriptName,
			ScriptVersion: struct {
				ID string `json:"id"`
			}{ID: ""},
			Outcome:    event.Workers.Outcome,
			WallTimeMs: event.Workers.WallTimeMs,
			CPUTimeMs:  event.Workers.CPUTimeMs,
		},
	}

	applyTelemetrySource(&entry, event.Source, &event.Metadata)
	applyTelemetryWorkerEvent(&entry, event.Workers.Event)

	if event.Workers.ScriptVersion != nil {
		var version struct {
			ID string `json:"id"`
		}
		if remarshalTelemetryJSON(event.Workers.ScriptVersion, &version) {
			entry.Workers.ScriptVersion = version
		}
	}

	return entry
}

// applyTelemetrySource copies the event's free-form source onto entry, then
// falls back to the metadata level and message when the source lacks them.
func applyTelemetrySource(
	entry *logs.CFExportEntry, source any, meta *workers.ObservabilityTelemetryQueryResponseEventsEventsMetadata,
) {
	if source != nil {
		var src logs.CFExportSource
		if remarshalTelemetryJSON(source, &src) {
			entry.Source = src
		}
	}

	if entry.Source.Level == "" {
		entry.Source.Level = meta.Level
	}

	if entry.Source.Message == nil && meta.Message != "" {
		entry.Source.Message = meta.Message
	}
}

// applyTelemetryWorkerEvent copies the Worker invocation event (request and
// response) onto entry and derives the Ray ID from its cf-ray header.
func applyTelemetryWorkerEvent(entry *logs.CFExportEntry, event any) {
	if event == nil {
		return
	}

	var workerEvent logs.CFExportWorkersEvent
	if !remarshalTelemetryJSON(event, &workerEvent) {
		return
	}

	entry.Workers.Event = workerEvent
	if entry.Metadata.RayID == "" {
		entry.Metadata.RayID = tailHeaderLookup(workerEvent.Request.Headers, "cf-ray")
	}
}

// remarshalTelemetryJSON decodes a free-form JSON value into out (a pointer)
// by a JSON round trip, reporting whether both steps succeeded. Callers pass a
// fresh variable and only use it on success, so a partial decode is never kept.
func remarshalTelemetryJSON(value, out any) bool {
	raw, err := json.Marshal(value)
	if err != nil {
		return false
	}

	return json.Unmarshal(raw, out) == nil
}
