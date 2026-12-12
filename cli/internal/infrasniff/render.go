package infrasniff

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// Default resource names used when a binding has no explicit resource.
const (
	defaultD1Name         = "app-db"
	defaultHyperdriveName = "primary"
	defaultQueueName      = "app-queue"
	defaultIndexName      = "app-index"
	defaultKVName         = "app-cache"
)

// Summary is a short human-readable report of what was detected, for printing
// during `nextdeploy init`.
func (r *Result) Summary() string {
	var buf strings.Builder

	res := r.Resources()
	if len(res) == 0 && len(r.Secrets) == 0 && len(r.Warnings) == 0 {
		return "No Cloudflare resources detected — a minimal config was written."
	}

	if src := r.wranglerSource(); src != "" {
		fmt.Fprintf(&buf, "Read existing bindings from %s.\n", src)
	}

	for _, warning := range r.Warnings {
		fmt.Fprintf(&buf, "Warning: %s\n", warning)
	}

	if len(res) > 0 {
		names := make([]string, len(res))
		for i, x := range res {
			names[i] = string(x)
		}

		fmt.Fprintf(&buf, "Detected resources: %s\n", strings.Join(names, ", "))
	}

	if len(r.Secrets) > 0 {
		fmt.Fprintf(&buf, "Server secrets to set: %s\n", strings.Join(r.Secrets, ", "))
	}

	if r.Auth {
		buf.WriteString("Auth library detected — added a disabled protection block " +
			"(bind RATE_LIMIT KV and set enabled: true to activate).\n")
	}

	return strings.TrimRight(buf.String(), "\n")
}

func (r *Result) wranglerSource() string {
	if r.Wrangler != nil {
		return r.Wrangler.Source
	}

	return ""
}

// wranglerOrZero returns cfg, or an empty config when cfg is nil, so render
// code can read its slices without nil checks.
func wranglerOrZero(cfg *WranglerConfig) *WranglerConfig {
	if cfg != nil {
		return cfg
	}

	return &WranglerConfig{
		Source:             "",
		Name:               "",
		CompatibilityDate:  "",
		CompatibilityFlags: nil,
		D1:                 nil,
		KV:                 nil,
		R2:                 nil,
		Hyperdrive:         nil,
		Vectorize:          nil,
		Queues:             nil,
		QueueConsumers:     nil,
		AI:                 "",
		DurableObjects:     nil,
		Migrations:         nil,
		Crons:              nil,
		CustomDomains:      nil,
		Vars:               nil,
	}
}

// SuggestedCloudflareBlock renders a `cloudflare:` YAML block (indented to sit
// under `serverless:`) from the sniff result. Authoritative wrangler bindings
// are emitted with real names/IDs; heuristic-only detections become resource
// declarations + ref bindings the user can complete. Returns "" when nothing
// was detected.
func (r *Result) SuggestedCloudflareBlock() string {
	cfg := wranglerOrZero(r.Wrangler)
	bindings := renderBindings(r)
	resources := renderResources(r)

	if bindings == "" && resources == "" && !r.Auth && len(cfg.Migrations) == 0 && len(cfg.Crons) == 0 {
		return ""
	}

	var buf strings.Builder
	buf.WriteString("    cloudflare:\n")

	writeCompatibility(&buf, cfg)
	writeSection(&buf, "      bindings:\n", bindings)
	writeSection(&buf, "      resources:\n", resources)
	writeMigrations(&buf, cfg.Migrations)
	writeCrons(&buf, cfg.Crons)

	if r.Auth {
		buf.WriteString(protectionBlock())
	}

	return buf.String()
}

// compatIndent is the indent of compatibility_* under the suggested
// `cloudflare:` block; the minimal stub sits two spaces shallower.
const (
	compatIndent     = "      "
	compatStubIndent = "    "
)

// writeCompatibility writes compatibility_date and compatibility_flags,
// falling back to defaults when wrangler declares none.
func writeCompatibility(buf *strings.Builder, cfg *WranglerConfig) {
	writeCompatibilityAt(buf, compatIndent, cfg.CompatibilityDate, cfg.CompatibilityFlags)
}

// writeCompatibilityAt writes the compatibility lines at indent. With no date
// it uses config.LatestCFCompatDate, the default the deploy itself uses, so a
// generated config is never called OUTDATED on its first deploy. With no
// flags it adds nodejs_compat_v2 only when the date predates Node.js
// compatibility being the default.
func writeCompatibilityAt(buf *strings.Builder, indent, date string, flags []string) {
	if date == "" {
		date = config.LatestCFCompatDate
	}

	fmt.Fprintf(buf, "%scompatibility_date: %q\n", indent, date)

	switch {
	case len(flags) > 0:
		fmt.Fprintf(buf, "%scompatibility_flags: [%s]\n", indent, strings.Join(flags, ", "))
	case !config.CFNodeCompatIsDefault(date):
		fmt.Fprintf(buf, "%scompatibility_flags: [nodejs_compat_v2]\n", indent)
	default:
		// Node.js compatibility is the default for this date: no flag.
	}
}

// writeSection writes header followed by body, or nothing when body is empty.
func writeSection(buf *strings.Builder, header, body string) {
	if body == "" {
		return
	}

	buf.WriteString(header)
	buf.WriteString(body)
}

// writeClassList writes `key: [a, b]` for a non-empty class list.
func writeClassList(buf *strings.Builder, key string, classes []string) {
	if len(classes) > 0 {
		fmt.Fprintf(buf, "          %s: [%s]\n", key, strings.Join(classes, ", "))
	}
}

func writeMigrations(buf *strings.Builder, migrations []WranglerMigration) {
	if len(migrations) == 0 {
		return
	}

	buf.WriteString("      migrations:\n")

	for i := range migrations {
		mig := &migrations[i]
		fmt.Fprintf(buf, "        - tag: %s\n", mig.Tag)
		writeClassList(buf, "new_sqlite_classes", mig.NewSQLiteClasses)
		writeClassList(buf, "new_classes", mig.NewClasses)
		writeClassList(buf, "deleted_classes", mig.DeletedClasses)
	}
}

func writeCrons(buf *strings.Builder, crons []string) {
	if len(crons) == 0 {
		return
	}

	buf.WriteString("      triggers:\n        crons:\n")

	for _, cron := range crons {
		fmt.Fprintf(buf, "          - %q\n", cron)
	}
}

// renderBindings renders the `bindings:` body: wrangler bindings when declared,
// otherwise a placeholder per heuristically detected resource.
func renderBindings(result *Result) string {
	cfg := wranglerOrZero(result.Wrangler)

	var buf strings.Builder

	writeD1Bindings(&buf, cfg.D1, has(result, ResD1))
	writeR2Bindings(&buf, cfg.R2, has(result, ResR2))
	writeKVBindings(&buf, cfg.KV, has(result, ResKV))
	writeHyperdriveBindings(&buf, cfg.Hyperdrive, has(result, ResHyperdrive))
	writeVectorizeBindings(&buf, cfg.Vectorize, has(result, ResVectorize))
	writeQueueBindings(&buf, cfg.Queues, cfg.QueueConsumers, has(result, ResQueue))
	writeDOBindings(&buf, cfg.DurableObjects, has(result, ResDO))
	writeAIBinding(&buf, cfg.AI, has(result, ResAI))

	return buf.String()
}

func writeD1Bindings(buf *strings.Builder, databases []WranglerBinding, detected bool) {
	switch {
	case len(databases) > 0:
		buf.WriteString("        d1:\n")

		for i := range databases {
			database := &databases[i]
			if database.ID != "" {
				fmt.Fprintf(buf, "          - { name: %s, id: %s }\n", database.Name, database.ID)
			} else {
				fmt.Fprintf(buf, "          - { name: %s, ref: %s }\n",
					database.Name, refName(database.Resource, defaultD1Name))
			}
		}
	case detected:
		buf.WriteString("        d1:\n          - { name: DB, ref: app-db }\n")
	default:
	}
}

func writeR2Bindings(buf *strings.Builder, buckets []WranglerBinding, detected bool) {
	switch {
	case len(buckets) > 0:
		buf.WriteString("        r2:\n")

		for i := range buckets {
			fmt.Fprintf(buf, "          - { name: %s, bucket: %s }\n",
				buckets[i].Name, refName(buckets[i].Resource, "assets"))
		}
	case detected:
		buf.WriteString("        r2:\n          - { name: ASSETS }\n")
	default:
	}
}

// writeKVBindings uses the explicit id from wrangler when present, otherwise a
// ref to a provisioned namespace (declared under resources.kv).
func writeKVBindings(buf *strings.Builder, namespaces []WranglerBinding, detected bool) {
	switch {
	case len(namespaces) > 0:
		buf.WriteString("        kv:\n")

		for i := range namespaces {
			ns := &namespaces[i]
			if ns.ID != "" {
				fmt.Fprintf(buf, "          - { name: %s, namespace_id: %s }\n", ns.Name, ns.ID)
			} else {
				fmt.Fprintf(buf, "          - { name: %s, ref: %s }\n", ns.Name, kvRefName(ns.Name))
			}
		}
	case detected:
		buf.WriteString("        kv:\n          - { name: CACHE, ref: app-cache }\n")
	default:
	}
}

// writeHyperdriveBindings writes Hyperdrive (BYO Postgres/MySQL) bindings.
func writeHyperdriveBindings(buf *strings.Builder, hyperdrive []WranglerBinding, detected bool) {
	switch {
	case len(hyperdrive) > 0:
		buf.WriteString("        hyperdrive:\n")

		for i := range hyperdrive {
			hd := &hyperdrive[i]
			if hd.ID != "" {
				fmt.Fprintf(buf, "          - { name: %s, id: %s }\n", hd.Name, hd.ID)
			} else {
				fmt.Fprintf(buf, "          - { name: %s, ref: %s }\n", hd.Name, refName(hd.Resource, defaultHyperdriveName))
			}
		}
	case detected:
		buf.WriteString("        hyperdrive:\n          - { name: DB, ref: primary }\n")
	default:
	}
}

func writeVectorizeBindings(buf *strings.Builder, vectorize []WranglerBinding, detected bool) {
	switch {
	case len(vectorize) > 0:
		buf.WriteString("        vectorize:\n")

		for i := range vectorize {
			idx := &vectorize[i]
			fmt.Fprintf(buf, "          - { name: %s, index: %s }\n", idx.Name, refName(idx.Resource, defaultIndexName))
		}
	case detected:
		buf.WriteString("        vectorize:\n          - { name: VECTORIZE, index: app-index }\n")
	default:
	}
}

// writeQueueBindings writes queue producers and consumers.
func writeQueueBindings(
	buf *strings.Builder, producers []WranglerBinding, consumers []WranglerQueueConsumer, detected bool,
) {
	switch {
	case len(producers) > 0 || len(consumers) > 0:
		writeQueueSections(buf, producers, consumers)
	case detected:
		buf.WriteString("        queues:\n          producers:\n            - { name: QUEUE, queue: app-queue }\n")
	default:
	}
}

// writeQueueSections writes the declared producers and consumers.
func writeQueueSections(buf *strings.Builder, producers []WranglerBinding, consumers []WranglerQueueConsumer) {
	buf.WriteString("        queues:\n")

	if len(producers) > 0 {
		buf.WriteString("          producers:\n")

		for i := range producers {
			queue := &producers[i]
			fmt.Fprintf(buf, "            - { name: %s, queue: %s }\n",
				queue.Name, refName(queue.Resource, defaultQueueName))
		}
	}

	if len(consumers) > 0 {
		buf.WriteString("          consumers:\n")

		for i := range consumers {
			writeQueueConsumer(buf, &consumers[i])
		}
	}
}

// writeQueueConsumer writes one consumer entry, omitting unset settings.
func writeQueueConsumer(buf *strings.Builder, consumer *WranglerQueueConsumer) {
	fmt.Fprintf(buf, "            - queue: %s\n", consumer.Queue)

	if consumer.MaxBatchSize > 0 {
		fmt.Fprintf(buf, "              max_batch_size: %d\n", consumer.MaxBatchSize)
	}

	if consumer.MaxBatchTimeout > 0 {
		fmt.Fprintf(buf, "              max_batch_timeout: %d\n", consumer.MaxBatchTimeout)
	}

	if consumer.MaxRetries > 0 {
		fmt.Fprintf(buf, "              max_retries: %d\n", consumer.MaxRetries)
	}

	if consumer.DeadLetterQueue != "" {
		fmt.Fprintf(buf, "              dead_letter_queue: %s\n", consumer.DeadLetterQueue)
	}
}

func writeDOBindings(buf *strings.Builder, durableObjects []WranglerDOBinding, detected bool) {
	switch {
	case len(durableObjects) > 0:
		buf.WriteString("        durable_objects:\n")

		for _, durable := range durableObjects {
			if durable.Script != "" {
				fmt.Fprintf(buf, "          - { name: %s, class_name: %s, script: %s }\n",
					durable.Name, durable.ClassName, durable.Script)
			} else {
				fmt.Fprintf(buf, "          - { name: %s, class_name: %s }\n", durable.Name, durable.ClassName)
			}
		}
	case detected:
		buf.WriteString("        durable_objects:\n          - { name: DO, class_name: MyDurableObject }\n")
	default:
	}
}

// writeAIBinding writes the Workers AI binding, named after wrangler's ai
// binding when declared.
func writeAIBinding(buf *strings.Builder, wranglerAI string, detected bool) {
	switch {
	case wranglerAI != "":
		fmt.Fprintf(buf, "        ai:\n          - { name: %s }\n", wranglerAI)
	case detected:
		buf.WriteString("        ai:\n          - { name: AI }\n")
	default:
	}
}

// renderResources renders the `resources:` body: what `nextdeploy apply`
// should provision.
func renderResources(result *Result) string {
	cfg := wranglerOrZero(result.Wrangler)

	var buf strings.Builder

	writeD1Resources(&buf, d1ToProvision(cfg.D1, has(result, ResD1), result.MigrationsDir), result.MigrationsDir)
	writeHyperdriveResources(&buf, cfg.Hyperdrive, has(result, ResHyperdrive))
	writeNameList(&buf, "        kv:\n", kvToProvision(cfg.KV, has(result, ResKV)))
	writeQueueResources(&buf, cfg.Queues, has(result, ResQueue))

	// Vectorize indexes have immutable dimensions & metric, so emit a commented
	// stub rather than guessing values that would cause immutable drift.
	if has(result, ResVectorize) {
		writeVectorizeStub(&buf, vectorizeIndexName(cfg.Vectorize))
	}

	return buf.String()
}

// d1ToProvision returns the D1 databases to provision: only databases without
// an explicit ID, or one default database for a heuristic detection.
func d1ToProvision(databases []WranglerBinding, detected bool, migrationsDir string) []WranglerBinding {
	var out []WranglerBinding

	switch {
	case len(databases) > 0:
		for i := range databases {
			if databases[i].ID == "" {
				out = append(out, databases[i])
			}
		}
	case detected:
		out = append(out, WranglerBinding{Name: "", Resource: defaultD1Name, ID: "", MigrationsDir: migrationsDir})
	default:
	}

	return out
}

// writeD1Resources attaches migrations_dir only when wrangler declares it or
// the directory actually exists on disk (avoiding ENOENT in `plan`/`apply`).
func writeD1Resources(buf *strings.Builder, databases []WranglerBinding, migrationsDir string) {
	if len(databases) == 0 {
		return
	}

	buf.WriteString("        d1:\n")

	for i := range databases {
		name := refName(databases[i].Resource, defaultD1Name)

		migDir := refName(databases[i].MigrationsDir, migrationsDir)
		if migDir != "" {
			fmt.Fprintf(buf, "          - { name: %s, migrations_dir: %s }\n", name, migDir)
		} else {
			fmt.Fprintf(buf, "          - { name: %s }\n", name)
		}
	}
}

// writeHyperdriveResources declares Hyperdrive configs for BYO Postgres,
// skipping provisioning when every wrangler entry already carries an ID.
func writeHyperdriveResources(buf *strings.Builder, hyperdrive []WranglerBinding, detected bool) {
	switch {
	case len(hyperdrive) > 0:
		var names []string

		for i := range hyperdrive {
			if hyperdrive[i].ID == "" {
				names = append(names, refName(hyperdrive[i].Resource, defaultHyperdriveName))
			}
		}

		if len(names) > 0 {
			buf.WriteString("        hyperdrive:\n")

			for _, name := range names {
				fmt.Fprintf(buf, "          - { name: %s, origin_env: DATABASE_URL }\n", name)
			}
		}
	case detected:
		buf.WriteString("        hyperdrive:\n")
		buf.WriteString("          - { name: primary, origin_env: DATABASE_URL }\n")
	default:
	}
}

// kvToProvision returns one KV resource name per ID-less KV binding, or the
// default namespace for a heuristic detection.
func kvToProvision(namespaces []WranglerBinding, detected bool) []string {
	var names []string

	switch {
	case len(namespaces) > 0:
		for i := range namespaces {
			if namespaces[i].ID == "" {
				names = append(names, kvRefName(namespaces[i].Name))
			}
		}
	case detected:
		names = append(names, defaultKVName)
	default:
	}

	return names
}

// writeNameList writes header and one `- { name: X }` entry per name, or
// nothing when names is empty.
func writeNameList(buf *strings.Builder, header string, names []string) {
	if len(names) == 0 {
		return
	}

	buf.WriteString(header)

	for _, name := range names {
		fmt.Fprintf(buf, "          - { name: %s }\n", name)
	}
}

func writeQueueResources(buf *strings.Builder, queues []WranglerBinding, detected bool) {
	switch {
	case len(queues) > 0:
		names := make([]string, len(queues))
		for i := range queues {
			names[i] = refName(queues[i].Resource, defaultQueueName)
		}

		writeNameList(buf, "        queues:\n", names)
	case detected:
		buf.WriteString("        queues:\n          - { name: app-queue }\n")
	default:
	}
}

// vectorizeIndexName is the first wrangler index name, or the default.
func vectorizeIndexName(vectorize []WranglerBinding) string {
	if len(vectorize) > 0 && vectorize[0].Resource != "" {
		return vectorize[0].Resource
	}

	return defaultIndexName
}

func writeVectorizeStub(buf *strings.Builder, indexName string) {
	fmt.Fprintf(buf, "        # vectorize (fill in immutable dimensions & metric, then uncomment):\n"+
		"        # vectorize:\n"+
		"        #   - { name: %s, dimensions: 1536, metric: cosine }\n", indexName)
}

func protectionBlock() string {
	// Emitted disabled by default on existing apps: enabling rate_limit without
	// a bound RATE_LIMIT KV fails closed with HTTP 503, and enabling HMAC cookie
	// auth can conflict with existing auth libraries (Clerk, NextAuth, Better Auth).
	return strings.Join([]string{
		"      # Auth library detected — bind RATE_LIMIT KV and verify cookie contract before enabling:",
		"      protection:",
		"        enabled: false",
		"        public_paths: [\"/\", \"/login\", \"/api/health\"]",
		"        auth:",
		"          secret_env: AUTH_SECRET",
		"          protected_paths: [\"/app/*\"]",
		"          login_path: /login",
		"        rate_limit:",
		"          kv_binding: RATE_LIMIT",
		"          requests_per_minute: 60",
		"",
	}, "\n")
}

func kvRefName(bindingName string) string {
	slug := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(bindingName), "_", "-"))
	if slug == "" || slug == "cache" {
		return defaultKVName
	}

	return "app-" + slug
}

func has(r *Result, want Resource) bool {
	return slices.Contains(r.Resources(), want)
}

func refName(v, def string) string {
	if v != "" {
		return v
	}

	return def
}

// RenderNextDeployYAML composes a complete nextdeploy.yml for the "use my
// existing app" path: app + serverless headers plus the detected cloudflare
// block (or a minimal stub when nothing was detected).
func (r *Result) RenderNextDeployYAML(appName string) string {
	var buf strings.Builder
	buf.WriteString("# Generated by `nextdeploy init` from your existing app.\n")
	fmt.Fprintf(&buf, "app:\n  name: %s\n", appName)

	if r.Wrangler != nil && len(r.Wrangler.CustomDomains) > 0 {
		fmt.Fprintf(&buf, "  domain: %q # detected from wrangler routes\n", r.Wrangler.CustomDomains[0])
	} else {
		buf.WriteString(domainFieldYAML)
	}

	buf.WriteString("\nserverless:\n  provider: cloudflare\n")

	block := r.SuggestedCloudflareBlock()
	if block == "" {
		buf.WriteString("  cloudflare:\n")
		writeCompatibilityAt(&buf, compatStubIndent, "", nil)
	} else {
		// SuggestedCloudflareBlock is rendered two levels too deep for the
		// `serverless:` parent; dedent it so `cloudflare:` sits at 2 spaces.
		buf.WriteString(dedentBlock(block))
	}

	return buf.String()
}

// domainFieldYAML is the single active `domain:` line written under `app:`. It
// is valid YAML as-is (empty domain) so users edit the value rather than
// uncommenting and risking indentation/duplicate-key errors.
const domainFieldYAML = "  domain: \"\" # optional custom domain, e.g. example.com — attached automatically on ship\n"

// dedentBlock removes two leading spaces from every line, fixing a block that
// was rendered one nesting level too deep.
func dedentBlock(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = strings.TrimPrefix(ln, "  ")
	}

	return strings.Join(lines, "\n")
}

// SecretsChecklist returns the detected secrets sorted, for a post-init "set
// these with `nextdeploy secrets set`" reminder.
func (r *Result) SecretsChecklist() []string {
	out := append([]string{}, r.Secrets...)
	slices.Sort(out)

	return out
}
