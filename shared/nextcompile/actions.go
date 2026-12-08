package nextcompile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// Server Actions are Next.js's primary mutation primitive. The compiled
// build emits `.next/server/server-reference-manifest.json` mapping each
// action's opaque ID (a hex hash Next derives from the file path + export
// name) to the compiled module + export that implements it.
//
// At request time, Next's client sends a POST with:
//   - Next-Action: <actionId>  (request header)
//   - the action args (multipart/form-data, urlencoded, or JSON)
//
// actions.mjs at runtime dispatches by looking up the actionId in the
// action manifest this file emits. No Next runtime involvement at
// request time — the manifest carries everything the dispatcher needs.
//
// Manifest shape upstream (verified against real Next 14.2 + 15.1 builds —
// see testdata/fixtures):
//
//	{
//	  "node": { "<actionId>": {
//	      // KEY is the module path; VALUE is the webpack moduleId — a bare
//	      // string in Next 14 ("9459") and a {moduleId, async} object in Next 15.
//	      "workers": { "app/page": "9459" },              // Next 14
//	      "workers": { "app/page": {"moduleId":"1149"} },  // Next 15
//	      "layer":   { "app/page": "rsc" } } },
//	  "edge": { ... },
//	  "encryptionKey": "..."
//	}
//
// EXECUTION: the compiled page module does NOT expose the action as a named
// export — it exposes the webpack require as `__next_app__.require`, and the
// action worker module (keyed by its moduleId) exports the actions keyed by
// actionId. So actions.mjs resolves + invokes via
// `mod.__next_app__.require(<moduleId>)[<actionId>]` (the way Next itself does),
// then Flight-encodes the return value with the module's renderToReadableStream.
// Verified against real Next 14.2 + 15.1 builds. Action.Export below carries the
// webpack moduleId that keys `__next_app__.require`.
//
// Our emitted manifest is flattened and stable:
//
//	{
//	  "schemaVersion": "1",
//	  "actions": { "<actionId>": { "module": "<moduleId>", "export": "...", "runtime": "node"|"edge" } },
//	  "encryptionKey": "..."   (Next's, for closure-bound inline actions)
//	}

const (
	actionManifestSchemaVersion = "1"
	upstreamActionManifestName  = "server-reference-manifest.json"
)

// ActionRuntime is where the action was tagged to run in the upstream
// manifest. We carry it forward so the runtime dispatcher could branch
// if we ever care (today Workers runs everything identically).
type ActionRuntime string

const (
	ActionRuntimeNode ActionRuntime = "node"
	ActionRuntimeEdge ActionRuntime = "edge"
)

// Action is one entry in our flattened manifest.
type Action struct {
	ID     string `json:"-"`
	Module string `json:"module"`
	Export string `json:"export"`
	// NumericExport records that Next wrote the moduleId as a JSON number.
	// Turbopack keys its module registry with a Map, where 134228 and
	// "134228" are different keys, so the runtime requires the number.
	NumericExport bool `json:"numericExport,omitempty"`
	// Async marks a worker whose require returns a promise (an async module).
	Async   bool          `json:"async,omitempty"`
	Runtime ActionRuntime `json:"runtime"`
}

// ActionManifest is the on-disk shape emitted to action_manifest.json.
// Keys sort deterministically via encoding/json's map ordering.
type ActionManifest struct {
	SchemaVersion string            `json:"schemaVersion"`
	Actions       map[string]Action `json:"actions"`
	// EncryptionKey is Next's server-reference-manifest encryptionKey: the
	// AES key the compiled actions use to decrypt the variables a
	// closure-bound inline "use server" function captured. actions.mjs hands
	// it to Next through the next.server.action-manifests singleton. The
	// manifest is bundled into the Worker's code, never served.
	EncryptionKey string `json:"encryptionKey,omitempty"`
}

// ErrNoActionManifest is returned by DetectServerActions when the
// upstream manifest is absent. Expected for apps that don't use
// Server Actions — caller logs at debug and moves on.
var ErrNoActionManifest = errors.New("server-reference-manifest.json not present in standalone tree")

// DetectServerActions reads Next's server-reference-manifest.json from
// the standalone tree and returns a flattened ActionManifest.
//
// Lookup order:
//  1. <standaloneDir>/<distDir>/server/server-reference-manifest.json
//  2. <standaloneDir>/server/server-reference-manifest.json (standalone
//     builds sometimes flatten the tree)
func DetectServerActions(standaloneDir, distDir string) (*ActionManifest, error) {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	candidates := []string{
		filepath.Join(standaloneDir, distDir, "server", upstreamActionManifestName),
		filepath.Join(standaloneDir, "server", upstreamActionManifestName),
	}

	var data []byte

	for _, candidate := range candidates {
		content, readErr := os.ReadFile(filepath.Clean(candidate))
		if readErr == nil {
			data = content

			break
		}
		// A genuinely-absent candidate is expected (most apps have no actions) —
		// keep trying. But any OTHER error (permission denied, I/O, a directory
		// in the way) on a file that DOES exist must not be masked as "no
		// actions": that ships an empty action manifest and 500s every action.
		if !errors.Is(readErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("read %s: %w", candidate, readErr)
		}
	}

	if data == nil {
		return nil, ErrNoActionManifest
	}

	return parseUpstreamManifest(data)
}

// upstreamManifest is the shape we parse out of Next's JSON. We only
// consume the subset we actually need; extra fields pass through ignored.
type upstreamManifest struct {
	Node          map[string]upstreamEntry `json:"node"`
	Edge          map[string]upstreamEntry `json:"edge"`
	EncryptionKey string                   `json:"encryptionKey"`
}

type upstreamEntry struct {
	// Workers maps a MODULE PATH (e.g. "app/page") to the webpack moduleId of
	// the compiled action worker. Confirmed against real builds (see
	// testdata/fixtures): the value is a bare string in Next 14 ("9459") and a
	// {moduleId, async} object in Next 15 ({"moduleId":"1149","async":false}).
	// Decode per-value as json.RawMessage so neither shape fails Unmarshal —
	// treating it as map[string]string aborted the parse on every Next 15 build.
	Workers map[string]json.RawMessage `json:"workers"`
	// Layer is advisory — we parse it but don't branch on it.
	Layer map[string]string `json:"layer"`
}

// workerRef is one `workers` value: the moduleId as a string, whether Next
// wrote it as a JSON number, and whether the module is async.
type workerRef struct {
	ID      string
	Numeric bool
	Async   bool
}

// moduleIDFromWorker reads a `workers` map value, handling the Next 14 string
// form ("9459") and the Next 15+ object form ({"moduleId":"1149","async":false},
// or a numeric moduleId under Turbopack). Unrecognized shapes yield a zero
// workerRef.
func moduleIDFromWorker(raw json.RawMessage) workerRef {
	var moduleID string
	if json.Unmarshal(raw, &moduleID) == nil {
		return workerRef{ID: moduleID, Numeric: false, Async: false}
	}

	var obj struct {
		ModuleID json.RawMessage `json:"moduleId"`
		Async    bool            `json:"async"`
	}
	if json.Unmarshal(raw, &obj) != nil || len(obj.ModuleID) == 0 {
		return workerRef{ID: "", Numeric: false, Async: false}
	}

	if json.Unmarshal(obj.ModuleID, &moduleID) == nil {
		return workerRef{ID: moduleID, Numeric: false, Async: obj.Async}
	}

	var number json.Number
	if json.Unmarshal(obj.ModuleID, &number) == nil {
		return workerRef{ID: number.String(), Numeric: true, Async: obj.Async}
	}

	return workerRef{ID: "", Numeric: false, Async: false}
}

func parseUpstreamManifest(data []byte) (*ActionManifest, error) {
	var upstream upstreamManifest

	err := json.Unmarshal(data, &upstream)
	if err != nil {
		return nil, fmt.Errorf("parse server-reference-manifest: %w", err)
	}

	out := newEmptyActionManifest()

	// Same action ID may repeat across node + edge when an app uses both
	// runtimes for the same action. Node goes first so it wins (the default
	// for most apps); edge only fills IDs node does not have.
	addUpstreamActions(out, upstream.Node, ActionRuntimeNode)
	addUpstreamActions(out, upstream.Edge, ActionRuntimeEdge)
	out.EncryptionKey = upstream.EncryptionKey

	return out, nil
}

// newEmptyActionManifest returns a manifest at the current schema version
// with no actions.
func newEmptyActionManifest() *ActionManifest {
	return &ActionManifest{SchemaVersion: actionManifestSchemaVersion, Actions: map[string]Action{}, EncryptionKey: ""}
}

// addUpstreamActions records every action in entries that out does not hold
// yet. When several workers are registered for one action, the
// lexicographically smallest module path wins, so the result never depends
// on map iteration order. Actions with no workers are skipped.
func addUpstreamActions(out *ActionManifest, entries map[string]upstreamEntry, runtime ActionRuntime) {
	for actionID, entry := range entries {
		if _, exists := out.Actions[actionID]; exists || len(entry.Workers) == 0 {
			continue
		}

		module := slices.Min(slices.Collect(maps.Keys(entry.Workers)))
		ref := moduleIDFromWorker(entry.Workers[module])
		out.Actions[actionID] = Action{
			ID:            actionID,
			Module:        module,
			Export:        ref.ID,
			NumericExport: ref.Numeric,
			Async:         ref.Async,
			Runtime:       runtime,
		}
	}
}

// EmitActionManifest writes the flattened manifest to
// <outDir>/_nextdeploy/action_manifest.json. Returns the final path. When
// the manifest has zero actions, the file is still written (the runtime
// dispatcher handles empty gracefully and its absence would be ambiguous
// — "no actions" vs "file missing" vs "malformed build").
func EmitActionManifest(manifest *ActionManifest, outDir string) (string, error) {
	if manifest == nil {
		manifest = newEmptyActionManifest()
	}

	dir := filepath.Join(outDir, "_nextdeploy")

	err := os.MkdirAll(dir, compiledArtifactDirPerm)
	if err != nil {
		return "", fmt.Errorf("mkdir _nextdeploy: %w", err)
	}

	path := filepath.Join(dir, "action_manifest.json")

	buf, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal action manifest: %w", err)
	}

	buf = append(buf, '\n')

	err = os.WriteFile(path, buf, compiledArtifactFilePerm)
	if err != nil {
		return "", fmt.Errorf("write action manifest: %w", err)
	}

	return path, nil
}

// prerenderPreview is prerender-manifest.json's "preview" object.
type prerenderPreview struct {
	PreviewModeID string `json:"previewModeId"`
}

// prerenderManifestPreview is the part of Next's prerender-manifest.json
// draft mode needs.
type prerenderManifestPreview struct {
	Preview prerenderPreview `json:"preview"`
}

// DetectPreviewModeID returns preview.previewModeId from the build's
// prerender-manifest.json: the secret Next compares the __prerender_bypass
// cookie with to turn draft mode on. Empty when the file is absent or
// unreadable, which leaves draft mode off, as before.
func DetectPreviewModeID(standaloneDir, distDir string) string {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	path := filepath.Join(standaloneDir, distDir, "prerender-manifest.json")

	data, err := os.ReadFile(path) // #nosec G304 -- the build's own output
	if err != nil {
		return ""
	}

	var manifest prerenderManifestPreview

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		return ""
	}

	return manifest.Preview.PreviewModeID
}
