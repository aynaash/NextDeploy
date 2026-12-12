package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// probe says how to test one override path against the Go loader.
type probe struct {
	// base returns a config the loader accepts, around the key; value is
	// the probe value about to be set. nil means minimalDoc.
	base func(value any) doc
	// extra are probe values beyond those derived from the keywords. A
	// pattern or anyOf override needs some.
	extra []any
	// resolve returns what the Go code uses when the key is unset; needed
	// for every override with a default.
	resolve func() any
}

const probeApp = "probe-app"

func minimalDoc(any) doc { return doc{"app": doc{"name": probeApp}} }

// lbDoc is a config with a Cloudflare load balancer, which the lb-only
// ingress keys need.
func lbDoc(any) doc {
	return doc{
		"app":     doc{"name": probeApp, "domain": "example.com", "behind_cloudflare": true},
		"ingress": doc{"type": config.IngressCloudflareLB},
	}
}

// withItem returns a base that holds item at itemPath (a list item or block).
func withItem(itemPath string, item doc) func(any) doc {
	return func(any) doc {
		out := minimalDoc(nil)
		setAt(out, itemPath, deepCopy(item))

		return out
	}
}

// bindingItems are valid entries of every Worker binding kind, keyed by the
// item path under serverless.cloudflare.bindings.
func bindingItems() map[string]doc {
	return map[string]doc{
		"r2[]":                  {"name": "R2"},
		"d1[]":                  {"name": "DB", "id": "db-id"},
		"kv[]":                  {"name": "KV", "namespace_id": "kv-id"},
		"hyperdrive[]":          {"name": "HD", "id": "hd-id"},
		"queues.producers[]":    {"name": "Q", "queue": "jobs"},
		"vectorize[]":           {"name": "VEC"},
		"ai[]":                  {"name": "AI"},
		"durable_objects[]":     {"name": "DO", "class": "Room"},
		"workflows[]":           {"name": "wf", "binding": "WF", "class_name": "Flow"},
		"secrets_store[]":       {"name": "SS", "store_id": "store", "secret_name": "key"},
		"images[]":              {"name": "IMAGES"},
		"services[]":            {"name": "SVC", "service": "auth"},
		"browser[]":             {"name": "BROWSER"},
		"analytics_engine[]":    {"name": "AE", "dataset": "events"},
		"dispatch_namespaces[]": {"name": "DN", "namespace": "tenants"},
		"mtls_certificates[]":   {"name": "MTLS", "certificate_id": "cert"},
		"ratelimit[]":           {"name": "RL", "namespace_id": "1", "limit": 10, "period": 10},
		"plain_text[]":          {"name": "PT", "value": "v"},
		"version_metadata":      {"name": "CF_VERSION_METADATA"},
	}
}

// probes returns how to probe every override path.
func probes(t *testing.T) map[string]probe {
	t.Helper()

	healthPaths := []any{
		"/", "/api/health", "/healthz?full=1", "/a/b/c", "/?", "/%41", "/a?%zz",
		"//evil", "http://x", "api", "/a b", "/a#b", "/%zz", "/%4", "/café", strings.Repeat("/a", 257),
	}
	vector := doc{"name": "vec", "dimensions": 3, "metric": "cosine"}
	gosidecar := func() *config.GoSidecarConfig {
		return &config.GoSidecarConfig{Enabled: true, ImageOptimization: nil, MaxImageWorkers: 0, ISRCache: nil}
	}

	out := map[string]probe{
		"app": {base: minimalDoc, extra: nil, resolve: nil},
		"app.name": {base: minimalDoc, extra: []any{
			"my-app", "abc", "a1b", "-app", "app-", "My-App", "my_app", "my.app", "ab", "a-b-c",
		}, resolve: nil},
		"app.waf.mode": {base: minimalDoc, extra: nil, resolve: func() any {
			return (*config.WAFConfig)(nil).ResolvedMode()
		}},
		cfPath + "engine": {base: minimalDoc, extra: nil, resolve: func() any {
			t.Setenv("NEXTDEPLOY_CF_ENGINE", "")

			return (*config.CloudflareConfig)(nil).ResolveEngine()
		}},
		cfPath + "compatibility_date": {base: minimalDoc, extra: []any{
			"2025-04-01", "2026-12-01", "2025-4-1", "20250401", "latest", "2025-04-01x",
		}, resolve: func() any { return config.LatestCFCompatDate }},
		cfPath + "placement.mode":     {base: minimalDoc, extra: nil, resolve: nil},
		cfPath + "limits.cpu_ms":      {base: minimalDoc, extra: nil, resolve: nil},
		cfPath + "static_assets.mode": {base: minimalDoc, extra: nil, resolve: nil},
		cfPath + "static_assets.not_found_handling": {base: minimalDoc, extra: []any{
			"single-page-application", "404-page",
		}, resolve: nil},
		cfPath + "static_assets.run_worker_first[]": {base: minimalDoc, extra: []any{"/api/*", "!/x", "api", "!x"}, resolve: nil},
		cfPath + "static_assets.run_worker_first": {base: minimalDoc, extra: []any{
			[]any{}, []any{"/a"}, []any{"!/a", "/b"}, []any{"!/a"}, []any{"!/a", "!/b"},
		}, resolve: nil},
		cfPath + "cache_purge.strategy":                 {base: minimalDoc, extra: nil, resolve: nil},
		resPath + "d1[].read_replication":               {base: withItem(resPath+"d1[]", doc{"name": "db"}), extra: nil, resolve: nil},
		resPath + "dns[].type":                          {base: withItem(resPath+"dns[]", doc{"zone": "example.com", "name": "@", "content": "1.2.3.4"}), extra: nil, resolve: nil},
		resPath + "vectorize[].name":                    {base: withItem(resPath+"vectorize[]", vector), extra: nil, resolve: nil},
		resPath + "vectorize[].dimensions":              {base: withItem(resPath+"vectorize[]", vector), extra: []any{768}, resolve: nil},
		resPath + "vectorize[].metric":                  {base: withItem(resPath+"vectorize[]", vector), extra: nil, resolve: nil},
		resPath + "vectorize[].metadata_indexes[].type": {base: withItem(resPath+"vectorize[]", doc{"name": "vec", "dimensions": 3, "metric": "cosine", "metadata_indexes": []any{doc{"property_name": "p"}}}), extra: nil, resolve: nil},
		bndPath + "durable_objects[]": {base: minimalDoc, extra: []any{
			doc{"name": "DO", "class": "Room"},
			doc{"name": "DO", "class_name": "Room"},
			doc{"name": "DO", "class": "", "class_name": "Room"},
			doc{"name": "DO", "class": "Room", "class_name": ""},
			doc{"name": "DO"},
			doc{"name": "DO", "class": " "},
			doc{"name": "DO", "class": " ", "class_name": "Room"},
			doc{"name": "DO", "class_name": "  "},
		}, resolve: nil},
		"target_type":                  {base: minimalDoc, extra: nil, resolve: nil},
		"target":                       {base: minimalDoc, extra: nil, resolve: nil},
		"serverless.provider":          {base: minimalDoc, extra: nil, resolve: nil},
		resPath + "zone_settings.zone": {base: withItem(resPath+"zone_settings", doc{"min_ttl": 60}), extra: nil, resolve: nil},
		resPath + "zone_settings.min_ttl": {
			base: withItem(resPath+"zone_settings", doc{"zone": "example.com"}), extra: []any{1, 0, 60}, resolve: nil,
		},
		"deployment.batch_size": {base: minimalDoc, extra: []any{3}, resolve: func() any {
			return (*config.DeploymentConfig)(nil).Batch()
		}},
		"deployment.on_failure": {base: minimalDoc, extra: nil, resolve: func() any {
			return (*config.DeploymentConfig)(nil).Failure()
		}},
		"deployment.shared_cache": {base: minimalDoc, extra: nil, resolve: nil},
		"deployment.health_path":  {base: minimalDoc, extra: healthPaths, resolve: nil},
		"ingress.health_path": {base: lbDoc, extra: healthPaths, resolve: func() any {
			return (*config.IngressConfig)(nil).Health()
		}},
		"ingress.type": {base: ingressBase, extra: nil, resolve: nil},
		"ingress.session_affinity": {base: lbDoc, extra: nil, resolve: func() any {
			return (*config.IngressConfig)(nil).Affinity()
		}},
		"ingress.drain_seconds": {base: lbDoc, extra: nil, resolve: func() any {
			return (*config.IngressConfig)(nil).Drain()
		}},
		"ingress.tls_challenge": {base: lbDoc, extra: nil, resolve: nil},
	}

	for _, prefix := range []string{"gosidecar.", "app.gosidecar."} {
		out[prefix+"max_image_workers"] = probe{base: minimalDoc, extra: nil, resolve: func() any {
			return (*config.GoSidecarConfig)(nil).Workers()
		}}
		out[prefix+"image_optimization"] = probe{base: minimalDoc, extra: nil, resolve: func() any {
			return gosidecar().ImageOptEnabled()
		}}
		out[prefix+"isr_cache"] = probe{base: minimalDoc, extra: nil, resolve: func() any {
			return gosidecar().ISRCacheEnabled()
		}}
	}

	overridden := map[string]bool{}

	for _, rule := range overrides() {
		for _, path := range rule.paths {
			overridden[path] = true
		}
	}

	resourceItems := map[string]doc{
		"r2[]": {"name": "bucket"}, "d1[]": {"name": "db"}, "kv[]": {"name": "kv"},
		"secrets_store[]": {"name": "store"}, "dispatch_namespaces[]": {"name": "tenants"},
		"ai_gateway[]": {"slug": "gw"},
		"dns[]":        {"zone": "example.com", "name": "@", "type": "A", "content": "1.2.3.4"},
	}

	for itemPath, item := range resourceItems {
		for field := range item {
			if path := resPath + itemPath + "." + field; overridden[path] {
				out[path] = probe{base: withItem(resPath+itemPath, item), extra: nil, resolve: nil}
			}
		}
	}

	for _, kind := range []string{"d1[]", "kv[]", "hyperdrive[]", "secrets_store[]", "dispatch_namespaces[]"} {
		out[bndPath+kind] = probe{base: minimalDoc, extra: oneOfItems(bindingItems()[kind]), resolve: nil}
	}

	for itemPath, item := range bindingItems() {
		for field := range item {
			if path := bndPath + itemPath + "." + field; overridden[path] {
				out[path] = probe{base: withItem(bndPath+itemPath, item), extra: nil, resolve: nil}
			}
		}
	}

	return out
}

// oneOfItems are probe items for an "id or ref" rule: the valid item, the
// item with each id key and ref alone, empty, or missing altogether.
func oneOfItems(valid doc) []any {
	out := []any{deepCopy(valid)}
	keys := []string{"id", "namespace_id", "store_id", "namespace", "ref"}

	bare := doc{}

	for key, value := range valid {
		if !slices.Contains(keys, key) {
			bare[key] = value
		}
	}

	out = append(out, deepCopy(bare))

	for _, key := range keys {
		for _, value := range []any{"x", ""} {
			item, isDoc := deepCopy(bare).(doc)
			if isDoc {
				item[key] = value
				out = append(out, item)
			}
		}
	}

	return out
}

// ingressBase gives each ingress type the rest of the config it needs.
func ingressBase(value any) doc {
	switch value {
	case config.IngressCloudflareLB:
		return lbDoc(nil)
	case config.IngressExternal:
		return doc{
			"app":     doc{"name": probeApp},
			"ingress": doc{"trusted_proxies": []any{"10.0.0.0/16"}},
		}
	default:
		return minimalDoc(nil)
	}
}

// derivedValues are the probe values each keyword implies: every enum value
// and one outside it, each bound and one past it, the empty and blank strings
// for a non-blank rule, and leaving out a required key.
func derivedValues(rule *override) []any {
	var out []any

	if rule.required {
		out = append(out, absent)
	}

	if values, ok := rule.set["enum"].([]any); ok {
		out = append(out, values...)
		if _, isString := values[0].(string); isString {
			out = append(out, "not-a-listed-value")
		} else {
			out = append(out, 7)
		}
	}

	if minimum, ok := rule.set["minimum"].(int); ok {
		out = append(out, minimum, minimum-1)
	}

	if maximum, ok := rule.set["maximum"].(int); ok {
		out = append(out, maximum, maximum+1)
	}

	if minLen, ok := rule.set["minLength"].(int); ok {
		out = append(out, strings.Repeat("a", minLen), strings.Repeat("a", minLen-1))
	}

	if maxLen, ok := rule.set["maxLength"].(int); ok && maxLen > 0 {
		out = append(out, strings.Repeat("a", maxLen), strings.Repeat("a", maxLen+1))
	}

	if rule.set["pattern"] == nonBlank {
		out = append(out, "x", "", "  ")
	}

	return out
}

// validationKeywords are the override keywords that change what validates.
func validationKeywords(rule *override) bool {
	if rule.required {
		return true
	}

	for key := range rule.set {
		if key != "default" {
			return true
		}
	}

	return false
}

// TestOverridesMatchGo loads a config through config.LoadFromPath with each
// probe value at each override path, and checks the generated schema accepts
// exactly the configs the Go loader accepts. Defaults are checked against the
// Go code that resolves them.
func TestOverridesMatchGo(t *testing.T) {
	schema := compileSchema(t)
	table := probes(t)
	list := overrides()
	pool := literalPool(t)

	for i := range list {
		rule := &list[i]
		for _, path := range rule.paths {
			t.Run(path, func(t *testing.T) {
				spec, found := table[path]
				if !found {
					t.Fatalf("no probe for override %q (%s): add one to probes()", path, rule.mirror)
				}

				checkDefault(t, rule, &spec)

				if !validationKeywords(rule) {
					return
				}

				if rule.set["pattern"] != nil && rule.set["pattern"] != nonBlank && len(spec.extra) == 0 {
					t.Fatal("a pattern override needs sample values in extra")
				}

				accepted, refused := 0, 0

				values := append([]any{nil}, append(derivedValues(rule), spec.extra...)...)
				if enumValues, isEnum := rule.set["enum"].([]any); isEnum {
					values = append(values, pool.forEnum(enumValues)...)
				}

				for _, value := range values {
					base := spec.base(value)
					if value != nil {
						setAt(base, path, value)
					}

					goErr := goVerdict(t, base)
					schemaErr := schemaVerdict(t, schema, base)

					if (goErr == nil) != (schemaErr == nil) {
						t.Errorf("value %s: Go loader err=%v; schema err=%v", show(value), goErr, schemaErr)
					}

					if goErr == nil {
						accepted++
					} else {
						refused++
					}
				}

				if accepted == 0 || refused == 0 {
					t.Errorf("probes should include accepted and refused values (accepted %d, refused %d)",
						accepted, refused)
				}
			})
		}
	}
}

// checkDefault compares an override's default with the Go resolver.
func checkDefault(t *testing.T, rule *override, spec *probe) {
	t.Helper()

	want, hasDefault := rule.set["default"]
	if !hasDefault {
		return
	}

	if spec.resolve == nil {
		t.Fatalf("override has a default but its probe has no resolve (%s)", rule.mirror)
	}

	if got := spec.resolve(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("default = %v, but the Go code resolves an unset key to %v (%s)", want, got, rule.mirror)
	}
}

// TestProbesHaveOverrides keeps probes() from collecting dead entries.
func TestProbesHaveOverrides(t *testing.T) {
	paths := map[string]bool{}

	for _, rule := range overrides() {
		for _, path := range rule.paths {
			paths[path] = true
		}
	}

	for _, path := range slices.Sorted(maps.Keys(probes(t))) {
		if !paths[path] {
			t.Errorf("probe %q has no override", path)
		}
	}
}

// TestDomainFormMatchesGo checks app.domain's scalar-or-block form.
func TestDomainFormMatchesGo(t *testing.T) {
	schema := compileSchema(t)

	values := []any{
		"example.com", "",
		doc{"name": "example.com"},
		doc{"name": "example.com", "provider": "cloudflare", "dns": "auto", "zone": "example.com"},
		doc{"name": "example.com", "ssl": true},
		[]any{"example.com"},
	}

	for _, value := range values {
		base := minimalDoc(nil)
		setAt(base, "app.domain", value)

		goErr := goVerdict(t, base)
		schemaErr := schemaVerdict(t, schema, base)

		if (goErr == nil) != (schemaErr == nil) {
			t.Errorf("app.domain %s: Go loader err=%v; schema err=%v", show(value), goErr, schemaErr)
		}
	}
}

// setAt sets value at a dotted override path, creating maps and one-item
// lists on the way. absent deletes the key.
func setAt(root doc, path string, value any) {
	parts := strings.Split(path, ".")
	cur := root

	for i, part := range parts {
		name, isList := strings.CutSuffix(part, "[]")
		last := i == len(parts)-1

		switch {
		case last && !isList:
			if value == absent {
				delete(cur, name)
			} else {
				cur[name] = value
			}
		case last:
			cur[name] = []any{value}
		case isList:
			cur = listItem(cur, name)
		default:
			cur = child(cur, name)
		}
	}
}

// child returns the object at key, creating it.
func child(parent doc, key string) doc {
	next, ok := parent[key].(doc)
	if !ok {
		next = doc{}
		parent[key] = next
	}

	return next
}

// listItem returns the first object of the list at key, creating both.
func listItem(parent doc, key string) doc {
	list, isList := parent[key].([]any)
	if !isList || len(list) == 0 {
		list = []any{doc{}}
		parent[key] = list
	}

	item, ok := list[0].(doc)
	if !ok {
		item = doc{}
		list[0] = item
	}

	return item
}

// show prints a probe value for a failure message.
func show(value any) string {
	if value == absent {
		return "(absent)"
	}

	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}

	if len(data) > 80 {
		return string(data[:80]) + "..."
	}

	return string(data)
}

// literals are the short string and integer literals in the config package's
// source. An enum is probed with every one of them, so a value the Go
// validator accepts but the enum leaves out fails the test.
type literals struct {
	strs []any
	ints []any
}

// forEnum returns the literals of the enum's JSON type. A literal that is an
// enum value in another case ("VPS") is left out: several validators ignore
// case, while the schema lists the canonical spelling only.
func (l *literals) forEnum(values []any) []any {
	if _, isString := values[0].(string); !isString {
		return l.ints
	}

	var out []any

	for _, literal := range l.strs {
		if !otherCaseOf(literal, values) {
			out = append(out, literal)
		}
	}

	return out
}

// otherCaseOf reports whether literal matches one of values only when case is
// ignored.
func otherCaseOf(literal any, values []any) bool {
	text, isString := literal.(string)
	if !isString {
		return false
	}

	for _, value := range values {
		if want, ok := value.(string); ok && want != text && strings.EqualFold(want, text) {
			return true
		}
	}

	return false
}

var shortLiteral = regexp.MustCompile(`^[A-Za-z0-9_-]{1,24}$`)

// literalPool collects the literals of shared/config's non-test files.
func literalPool(t *testing.T) *literals {
	t.Helper()

	dir := filepath.Join(repoRoot, configDir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	strs, ints := map[string]bool{}, map[int]bool{}
	fset := token.NewFileSet()

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if parseErr != nil {
			t.Fatal(parseErr)
		}

		ast.Inspect(file, func(n ast.Node) bool {
			collectLiteral(n, strs, ints)

			return true
		})
	}

	pool := &literals{strs: nil, ints: nil}
	for _, s := range slices.Sorted(maps.Keys(strs)) {
		pool.strs = append(pool.strs, s)
	}

	for _, i := range slices.Sorted(maps.Keys(ints)) {
		pool.ints = append(pool.ints, i)
	}

	return pool
}

// collectLiteral records n when it is a short string or an int literal.
func collectLiteral(n ast.Node, strs map[string]bool, ints map[int]bool) {
	lit, ok := n.(*ast.BasicLit)
	if !ok {
		return
	}

	switch lit.Kind { //nolint:exhaustive // only strings and ints can be enum values here.
	case token.STRING:
		value, err := strconv.Unquote(lit.Value)
		if err == nil && shortLiteral.MatchString(value) {
			strs[value] = true
		}
	case token.INT:
		value, err := strconv.Atoi(lit.Value)
		if err == nil {
			ints[value] = true
		}
	default:
	}
}
