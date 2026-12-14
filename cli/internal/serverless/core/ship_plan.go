package core

// What a ship does with the live entries a deploy no longer lists
// (NameDiff.RemovedAction).
const (
	// RemovedDelete: ship deletes them (or the upload replaces them away).
	RemovedDelete = "delete"
	// RemovedKeep: ship leaves them on the live side.
	RemovedKeep = "keep"
)

// ShipPlan is what `nextdeploy ship --dry-run` would change, diffed against
// the live state with read-only calls. It is part of the `ship --json`
// report (the "plan" key), a stable contract for agents and scripts: fields
// may be added, never renamed.
type ShipPlan struct {
	Provider string `json:"provider"`
	Worker   string `json:"worker,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	// Secrets are names only, never values. Removed are the live secrets
	// this deploy doesn't push (stale).
	Secrets  NameDiff `json:"secrets"`
	Bindings NameDiff `json:"bindings"`
	Crons    NameDiff `json:"crons"`
	Domains  NameDiff `json:"custom_domains"`
	Routes   NameDiff `json:"routes"`
	// D1 has one entry per declared database with a migrations dir.
	D1 []D1MigrationPlan `json:"d1_migrations"`
	// Resources are the declared resources ship provisions (the rows of
	// `nextdeploy plan`).
	Resources []ResourceChange `json:"resources"`
	Assets    AssetPlan        `json:"assets"`
	Bundle    BundlePlan       `json:"bundle"`
	Warnings  []string         `json:"warnings,omitempty"`
	// RefusedWrites lists write requests the read-only guard refused. Nothing
	// was sent; any entry is a bug in the dry run, reported, never hidden.
	RefusedWrites []string `json:"refused_writes,omitempty"`
}

// NameDiff compares the names a deploy sets with the live ones.
type NameDiff struct {
	Added     []string `json:"added"`
	Removed   []string `json:"removed"`
	Unchanged []string `json:"unchanged"`
	// RemovedAction is what ship does with Removed: RemovedDelete or RemovedKeep.
	RemovedAction string `json:"removed_action"`
	// Known is false when the live state could not be read; Note says why.
	Known bool   `json:"known"`
	Note  string `json:"note,omitempty"`
}

// Changes reports whether ship would change anything in d: an addition,
// or a removal it deletes.
func (d *NameDiff) Changes() bool {
	return len(d.Added) > 0 || (len(d.Removed) > 0 && d.RemovedAction == RemovedDelete)
}

// D1MigrationPlan is the pending migrations of one D1 database.
type D1MigrationPlan struct {
	Database string   `json:"database"`
	Pending  []string `json:"pending"`
	Known    bool     `json:"known"`
	Note     string   `json:"note,omitempty"`
}

// ResourceChange is one declared resource and what ship does to it:
// create, update, no-op or immutable-drift.
type ResourceChange struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Detail string `json:"detail,omitempty"`
}

// AssetPlan is the static asset sync: what is uploaded and which old
// releases are pruned.
type AssetPlan struct {
	// Release is the asset version this build's mutable assets go under.
	Release string `json:"release,omitempty"`
	// Total is how many assets the build has; UploadCount of them differ
	// from (or are missing in) the bucket, Unchanged match it.
	Total       int `json:"total"`
	UploadCount int `json:"upload_count"`
	Unchanged   int `json:"unchanged"`
	// Upload is the first keys to upload (UploadCount has them all).
	Upload []string `json:"upload"`
	// PruneReleases are the old releases deleted once the new Worker is live.
	PruneReleases []string `json:"prune_releases"`
	Known         bool     `json:"known"`
	Note          string   `json:"note,omitempty"`
}

// BundlePlan is the Worker bundle this build produced, next to the live one.
type BundlePlan struct {
	Built  bool  `json:"built"`
	SizeKB int64 `json:"size_kb"`
	GzipKB int64 `json:"gzip_kb"`
	// LiveSizeKB is the live Worker's script size, when LiveKnown.
	LiveSizeKB int64 `json:"live_size_kb"`
	LiveKnown  bool  `json:"live_known"`
	// Unchanged: the live Worker already runs this bundle, bindings and
	// secrets (its deploy hash matches), so ship skips the upload.
	Unchanged  bool   `json:"unchanged"`
	DeployHash string `json:"deploy_hash,omitempty"`
	Note       string `json:"note,omitempty"`
}
