package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var cfCompatDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// normalizeCloudflareShortcuts folds backward-compatible alias fields
// (`class_name` → `class`, `id` → `namespace_id`, `index_name` → `index`,
// `script_name` → `script`) and synthesizes explicit `bindings.*` entries from
// inline `binding:` shorthands on `resources.*` so downstream consumers only
// handle one canonical representation.
func normalizeCloudflareShortcuts(cfg *NextDeployConfig) {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return
	}

	cf := cfg.Serverless.Cloudflare

	// Normalize alias fields on bindings.
	if cf.Bindings != nil {
		b := cf.Bindings
		for i := range b.DurableObjects {
			if b.DurableObjects[i].ClassName == "" && b.DurableObjects[i].ClassNameAlias != "" {
				b.DurableObjects[i].ClassName = b.DurableObjects[i].ClassNameAlias
			}

			b.DurableObjects[i].ClassNameAlias = ""
			if b.DurableObjects[i].Script == "" && b.DurableObjects[i].ScriptAlias != "" {
				b.DurableObjects[i].Script = b.DurableObjects[i].ScriptAlias
			}

			b.DurableObjects[i].ScriptAlias = ""
		}

		for i := range b.KV {
			if b.KV[i].NamespaceID == "" && b.KV[i].IDAlias != "" {
				b.KV[i].NamespaceID = b.KV[i].IDAlias
			}

			b.KV[i].IDAlias = ""
		}

		for i := range b.Vectorize {
			if b.Vectorize[i].Index == "" && b.Vectorize[i].IndexNameAlias != "" {
				b.Vectorize[i].Index = b.Vectorize[i].IndexNameAlias
			}

			b.Vectorize[i].IndexNameAlias = ""
		}
	}

	if cf.Resources == nil {
		return
	}

	res := cf.Resources
	ensureBindings := func() *CFBindings {
		if cf.Bindings == nil {
			cf.Bindings = &CFBindings{}
		}

		return cf.Bindings
	}

	hasR2 := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.R2 {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.R2 {
		if r.Binding != "" && !hasR2(r.Binding) {
			b := ensureBindings()
			b.R2 = append(b.R2, CFR2Binding{Name: r.Binding, Bucket: r.Name, Ref: r.Name})
		}
	}

	hasD1 := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.D1 {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.D1 {
		if r.Binding != "" && !hasD1(r.Binding) {
			b := ensureBindings()
			b.D1 = append(b.D1, CFD1Binding{Name: r.Binding, Ref: r.Name})
		}
	}

	hasKV := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.KV {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.KV {
		if r.Binding != "" && !hasKV(r.Binding) {
			b := ensureBindings()
			b.KV = append(b.KV, CFKVBinding{Name: r.Binding, Ref: r.Name})
		}
	}

	hasHD := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.Hyperdrive {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.Hyperdrive {
		if r.Binding != "" && !hasHD(r.Binding) {
			b := ensureBindings()
			b.Hyperdrive = append(b.Hyperdrive, CFHyperdriveBinding{Name: r.Binding, Ref: r.Name})
		}
	}

	hasQueueProducer := func(name string) bool {
		if cf.Bindings == nil || cf.Bindings.Queues == nil {
			return false
		}

		for _, x := range cf.Bindings.Queues.Producers {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.Queues {
		if r.Binding != "" && !hasQueueProducer(r.Binding) {
			b := ensureBindings()
			if b.Queues == nil {
				b.Queues = &CFQueueBindings{}
			}

			b.Queues.Producers = append(b.Queues.Producers, CFQueueProducer{
				Name:          r.Binding,
				Queue:         r.Name,
				DeliveryDelay: r.DeliveryDelay,
			})
		}
	}

	hasVec := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.Vectorize {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.Vectorize {
		if r.Binding != "" && !hasVec(r.Binding) {
			b := ensureBindings()
			b.Vectorize = append(b.Vectorize, CFVectorizeBinding{Name: r.Binding, Index: r.Name})
		}
	}

	hasDispatchNS := func(name string) bool {
		if cf.Bindings == nil {
			return false
		}

		for _, x := range cf.Bindings.DispatchNamespaces {
			if x.Name == name {
				return true
			}
		}

		return false
	}
	for _, r := range res.DispatchNamespaces {
		if r.Binding != "" && !hasDispatchNS(r.Binding) {
			b := ensureBindings()
			b.DispatchNamespaces = append(b.DispatchNamespaces, CFDispatchNamespaceBinding{
				Name:      r.Binding,
				Namespace: r.Name,
				Ref:       r.Name,
			})
		}
	}
}

// ValidateCloudflareConfig runs fast pre-flight checks on serverless.cloudflare
// so typos, duplicate binding names, invalid compatibility settings, and
// malformed resource declarations fail immediately at config load time.
func ValidateCloudflareConfig(cfg *NextDeployConfig) error {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return nil
	}

	cf := cfg.Serverless.Cloudflare

	if cf.Engine != "" {
		switch strings.ToLower(strings.TrimSpace(cf.Engine)) {
		case "auto", "nextserver", "legacy":
		default:
			return fmt.Errorf("serverless.cloudflare.engine %q is invalid (must be auto, nextserver, or legacy)", cf.Engine)
		}
	}

	if cf.CompatibilityDate != "" && !cfCompatDateRe.MatchString(strings.TrimSpace(cf.CompatibilityDate)) {
		return fmt.Errorf("serverless.cloudflare.compatibility_date %q must use YYYY-MM-DD format", cf.CompatibilityDate)
	}

	if cf.Placement != nil && cf.Placement.Mode != "" {
		switch strings.ToLower(strings.TrimSpace(cf.Placement.Mode)) {
		case "smart", "off":
		default:
			return fmt.Errorf("serverless.cloudflare.placement.mode %q is invalid (must be smart or off)", cf.Placement.Mode)
		}
	}

	if cf.Limits != nil && cf.Limits.CPUMs != 0 && (cf.Limits.CPUMs < 10 || cf.Limits.CPUMs > 300000) {
		return fmt.Errorf("serverless.cloudflare.limits.cpu_ms=%d out of range (10..300000)", cf.Limits.CPUMs)
	}

	if cf.StaticAssets != nil && cf.StaticAssets.Mode != "" {
		switch strings.ToLower(strings.TrimSpace(cf.StaticAssets.Mode)) {
		case "r2", "workers_assets":
		default:
			return fmt.Errorf("serverless.cloudflare.static_assets.mode %q is invalid (must be r2 or workers_assets)", cf.StaticAssets.Mode)
		}
	}

	if cf.CachePurge != nil && cf.CachePurge.Strategy != "" {
		switch strings.ToLower(strings.TrimSpace(cf.CachePurge.Strategy)) {
		case "hosts", "prefixes", "tags", "everything", "none":
		default:
			return fmt.Errorf("serverless.cloudflare.cache_purge.strategy %q is invalid (must be hosts, prefixes, tags, everything, or none)", cf.CachePurge.Strategy)
		}
	}

	// Validate resource declarations and index declared names for ref checks.
	if cf.Resources != nil {
		for _, v := range cf.Resources.Vectorize {
			if v.Name == "" {
				return errors.New("serverless.cloudflare.resources.vectorize entry requires name")
			}

			if v.Dimensions <= 0 {
				return fmt.Errorf("serverless.cloudflare.resources.vectorize[%s]: dimensions must be > 0", v.Name)
			}

			switch strings.ToLower(strings.TrimSpace(v.Metric)) {
			case "cosine", "euclidean", "dot-product":
			default:
				return fmt.Errorf("serverless.cloudflare.resources.vectorize[%s]: metric %q must be cosine, euclidean, or dot-product", v.Name, v.Metric)
			}

			for _, idx := range v.MetadataIndexes {
				switch strings.ToLower(strings.TrimSpace(idx.Type)) {
				case "string", "number", "boolean":
				default:
					return fmt.Errorf("serverless.cloudflare.resources.vectorize[%s].metadata_indexes[%s]: type %q must be string, number, or boolean", v.Name, idx.PropertyName, idx.Type)
				}
			}
		}

		for _, d := range cf.Resources.D1 {
			if d.ReadReplication != "" {
				switch strings.ToLower(strings.TrimSpace(d.ReadReplication)) {
				case "auto", "disabled":
				default:
					return fmt.Errorf("serverless.cloudflare.resources.d1[%s]: read_replication %q must be auto or disabled", d.Name, d.ReadReplication)
				}
			}
		}

		for _, dnsRec := range cf.Resources.DNS {
			switch strings.ToUpper(strings.TrimSpace(dnsRec.Type)) {
			case "A", "AAAA", "CNAME", "TXT", "MX", "CAA", "NS", "SRV":
			default:
				return fmt.Errorf("serverless.cloudflare.resources.dns[%s]: unsupported record type %q", dnsRec.Name, dnsRec.Type)
			}
		}
	}

	// Validate binding uniqueness across all Worker binding types.
	if cf.Bindings != nil {
		seen := make(map[string]string)
		checkName := func(kind, name string) error {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("serverless.cloudflare.bindings.%s: binding name is required", kind)
			}

			if prev, dup := seen[name]; dup {
				return fmt.Errorf("duplicate Cloudflare Worker binding name %q (declared in both %s and %s)", name, prev, kind)
			}

			seen[name] = kind

			return nil
		}

		b := cf.Bindings
		for _, x := range b.R2 {
			err := checkName("r2", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.D1 {
			err := checkName("d1", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.KV {
			err := checkName("kv", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.Hyperdrive {
			err := checkName("hyperdrive", x.Name)
			if err != nil {
				return err
			}
		}

		if b.Queues != nil {
			for _, x := range b.Queues.Producers {
				err := checkName("queues.producers", x.Name)
				if err != nil {
					return err
				}
			}
		}

		for _, x := range b.Vectorize {
			err := checkName("vectorize", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.AI {
			err := checkName("ai", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.DurableObjects {
			err := checkName("durable_objects", x.Name)
			if err != nil {
				return err
			}

			if strings.TrimSpace(x.ClassName) == "" {
				return fmt.Errorf("serverless.cloudflare.bindings.durable_objects[%s]: class (or class_name) is required", x.Name)
			}
		}

		for _, x := range b.Workflows {
			err := checkName("workflows", x.Binding)
			if err != nil {
				return err
			}

			if strings.TrimSpace(x.Name) == "" || strings.TrimSpace(x.ClassName) == "" {
				return fmt.Errorf("serverless.cloudflare.bindings.workflows[%s]: name and class_name are required", x.Binding)
			}
		}

		for _, x := range b.SecretsStore {
			err := checkName("secrets_store", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.Images {
			err := checkName("images", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.Services {
			err := checkName("services", x.Name)
			if err != nil {
				return err
			}

			if strings.TrimSpace(x.Service) == "" {
				return fmt.Errorf("serverless.cloudflare.bindings.services[%s]: target service name is required", x.Name)
			}
		}

		for _, x := range b.Browser {
			err := checkName("browser", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.AnalyticsEngine {
			err := checkName("analytics_engine", x.Name)
			if err != nil {
				return err
			}

			if strings.TrimSpace(x.Dataset) == "" {
				return fmt.Errorf("serverless.cloudflare.bindings.analytics_engine[%s]: dataset is required", x.Name)
			}
		}

		for _, x := range b.DispatchNamespaces {
			err := checkName("dispatch_namespaces", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.MTLSCertificates {
			err := checkName("mtls_certificates", x.Name)
			if err != nil {
				return err
			}
		}

		for _, x := range b.RateLimiters {
			err := checkName("ratelimit", x.Name)
			if err != nil {
				return err
			}

			if x.Period != 10 && x.Period != 60 {
				return fmt.Errorf("serverless.cloudflare.bindings.ratelimit[%s]: period must be 10 or 60 seconds (got %d)", x.Name, x.Period)
			}
		}

		for _, x := range b.PlainText {
			err := checkName("plain_text", x.Name)
			if err != nil {
				return err
			}
		}

		if b.VersionMetadata != nil {
			err := checkName("version_metadata", b.VersionMetadata.Name)
			if err != nil {
				return err
			}
		}
	}

	return nil
}
