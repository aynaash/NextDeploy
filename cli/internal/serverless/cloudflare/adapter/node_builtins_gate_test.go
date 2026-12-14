package adapter

import (
	"testing"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// TestIsNativeNodeModule_DateGated pins the dates workerd v1.20261201.1
// turns each built-in on (compatibility-date.capnp, $impliedByAfterDate on
// nodeJsCompat): a date before stubs it, the day itself makes it native.
func TestIsNativeNodeModule_DateGated(t *testing.T) {
	t.Parallel()

	cases := []struct {
		specifier string
		firstDate string
		dayBefore string
	}{
		{specifier: "http", firstDate: "2025-08-15", dayBefore: "2025-08-14"},
		{specifier: "https", firstDate: "2025-08-15", dayBefore: "2025-08-14"},
		{specifier: "fs", firstDate: "2025-09-15", dayBefore: "2025-09-14"},
		{specifier: "fs/promises", firstDate: "2025-09-15", dayBefore: "2025-09-14"},
		{specifier: "os", firstDate: "2025-09-15", dayBefore: "2025-09-14"},
		{specifier: "console", firstDate: "2025-09-21", dayBefore: "2025-09-20"},
		{specifier: "punycode", firstDate: "2025-12-04", dayBefore: "2025-12-03"},
		{specifier: "perf_hooks", firstDate: "2026-03-17", dayBefore: "2026-03-16"},
	}

	for _, gate := range cases {
		if isNativeNodeModule(gate.specifier, workerNodeSupport{date: gate.dayBefore, flags: nil}) {
			t.Errorf("%s must be stubbed on %s", gate.specifier, gate.dayBefore)
		}

		if !isNativeNodeModule(gate.specifier, workerNodeSupport{date: gate.firstDate, flags: nil}) {
			t.Errorf("%s must be native on %s", gate.specifier, gate.firstDate)
		}

		if !isStubbedNodeModule(gate.specifier) {
			t.Errorf("%s must fall back to the stub before its date", gate.specifier)
		}
	}
}

// TestIsNativeNodeModule_NonFunctionalStaysStubbed: workerd only adds
// throwing placeholders for these, so no date makes them native.
func TestIsNativeNodeModule_NonFunctionalStaysStubbed(t *testing.T) {
	t.Parallel()

	latest := newWorkerNodeSupport(nil)
	for _, spec := range []string{"child_process", "worker_threads", "readline", "vm", "http2", "cluster", "v8"} {
		if isNativeNodeModule(spec, latest) {
			t.Errorf("%s must stay stubbed on %s", spec, latest.date)
		}
	}
}

func TestWorkerNodeSupport_Flags(t *testing.T) {
	t.Parallel()

	early := workerNodeSupport{date: "2025-04-01", flags: []string{"nodejs_compat", "enable_nodejs_fs_module"}}
	if !isNativeNodeModule("fs", early) || isNativeNodeModule("os", early) {
		t.Error("enable_nodejs_fs_module must turn on fs only")
	}

	late := workerNodeSupport{date: "2026-12-01", flags: []string{"disable_nodejs_os_module", "enable_nodejs_os_module"}}
	if isNativeNodeModule("os", late) {
		t.Error("disable_nodejs_os_module must win")
	}
}

func TestNewWorkerNodeSupport(t *testing.T) {
	t.Parallel()

	if got := newWorkerNodeSupport(nil); got.date != config.LatestCFCompatDate {
		t.Errorf("nil config date = %q, want %q", got.date, config.LatestCFCompatDate)
	}

	cfg := new(config.CloudflareConfig)
	cfg.CompatibilityDate = " 2025-04-01 "
	cfg.CompatibilityFlags = []string{"nodejs_compat"}

	if got := newWorkerNodeSupport(cfg); got.date != "2025-04-01" || len(got.flags) != 1 {
		t.Errorf("configured = %+v", got)
	}

	if got := newWorkerNodeSupport(new(config.CloudflareConfig)); got.date != config.LatestCFCompatDate {
		t.Errorf("empty date = %q", got.date)
	}
}

// TestBuiltinResolver_UpdatedDateStopsStubbing is #176's end to end: the
// same os import is a recorded stub on 2025-04-01 and native on the tested
// date, so `doctor --fix` removes the warning.
func TestBuiltinResolver_UpdatedDateStopsStubbing(t *testing.T) {
	t.Parallel()

	oldTracker := newCompatibilityTracker()
	newBuiltinResolver(oldTracker, workerNodeSupport{date: "2025-04-01", flags: nil}).
		resolve("os", "/src/app/api/auth/route.js", api.ResolveJSImportStatement)

	if snap := oldTracker.snapshot(); len(snap.stubApp) != 1 {
		t.Fatalf("old date: app stubs = %+v, want os", snap.stubApp)
	}

	newTracker := newCompatibilityTracker()

	got := newBuiltinResolver(newTracker, newWorkerNodeSupport(nil)).
		resolve("os", "/src/app/api/auth/route.js", api.ResolveJSImportStatement)
	if !got.External || got.Path != "node:os" {
		t.Errorf("tested date: os = %+v, want external node:os", got)
	}

	if snap := newTracker.snapshot(); len(snap.stubApp) != 0 {
		t.Errorf("tested date: app stubs = %+v, want none", snap.stubApp)
	}
}
