package config

// normalizeCloudflareShortcuts folds backward-compatible alias fields
// (`class_name` → `class`, `id` → `namespace_id`, `index_name` → `index`,
// `script_name` → `script`) and synthesizes explicit `bindings.*` entries from
// inline `binding:` shorthands on `resources.*` so downstream consumers only
// handle one canonical representation.
func normalizeCloudflareShortcuts(cfg *NextDeployConfig) {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return
	}

	cloudflare := cfg.Serverless.Cloudflare

	if cloudflare.Bindings != nil {
		normalizeBindingAliases(cloudflare.Bindings)
	}

	if cloudflare.Resources != nil {
		synthesizeStorageBindings(cloudflare)
		synthesizeServiceBindings(cloudflare)
	}
}

// normalizeBindingAliases moves every alias field into its canonical field
// (the canonical value wins when both are set) and clears the alias.
func normalizeBindingAliases(bindings *CFBindings) {
	for i := range bindings.DurableObjects {
		obj := &bindings.DurableObjects[i]
		obj.ClassName = foldAlias(obj.ClassName, &obj.ClassNameAlias)
		obj.Script = foldAlias(obj.Script, &obj.ScriptAlias)
	}

	for i := range bindings.KV {
		kv := &bindings.KV[i]
		kv.NamespaceID = foldAlias(kv.NamespaceID, &kv.IDAlias)
	}

	for i := range bindings.Vectorize {
		vec := &bindings.Vectorize[i]
		vec.Index = foldAlias(vec.Index, &vec.IndexNameAlias)
	}
}

// foldAlias returns canonical, or the alias value when canonical is empty, and
// always clears the alias so only one representation survives.
func foldAlias(canonical string, alias *string) string {
	if canonical == "" {
		canonical = *alias
	}

	*alias = ""

	return canonical
}

// ensureBindings returns cloudflare.Bindings, allocating it on first use.
func ensureBindings(cloudflare *CloudflareConfig) *CFBindings {
	if cloudflare.Bindings == nil {
		cloudflare.Bindings = new(CFBindings)
	}

	return cloudflare.Bindings
}

// addBinding appends binding to list unless an entry with the same name is
// already declared; an explicit `bindings:` entry always wins over a shorthand.
func addBinding[T any](list []T, binding T, nameOf func(*T) string) []T {
	name := nameOf(&binding)
	for i := range list {
		if nameOf(&list[i]) == name {
			return list
		}
	}

	return append(list, binding)
}

// synthesizeStorageBindings turns `binding:` shorthands on R2, D1, KV and
// Hyperdrive resources into explicit bindings that reference the resource.
// The UUID-style fields stay empty: the provisioner resolves them from Ref.
func synthesizeStorageBindings(cloudflare *CloudflareConfig) {
	res := cloudflare.Resources

	for i := range res.R2 {
		if r2 := &res.R2[i]; r2.Binding != "" {
			b := ensureBindings(cloudflare)
			b.R2 = addBinding(b.R2, CFR2Binding{Name: r2.Binding, Bucket: r2.Name, Ref: r2.Name}, r2BindingName)
		}
	}

	for i := range res.D1 {
		if d1 := &res.D1[i]; d1.Binding != "" {
			b := ensureBindings(cloudflare)
			b.D1 = addBinding(b.D1, CFD1Binding{Name: d1.Binding, ID: "", Ref: d1.Name}, d1BindingName)
		}
	}

	for i := range res.KV {
		if kv := &res.KV[i]; kv.Binding != "" {
			b := ensureBindings(cloudflare)
			b.KV = addBinding(b.KV, CFKVBinding{Name: kv.Binding, NamespaceID: "", IDAlias: "", Ref: kv.Name}, kvBindingName)
		}
	}

	for i := range res.Hyperdrive {
		if hd := &res.Hyperdrive[i]; hd.Binding != "" {
			b := ensureBindings(cloudflare)
			b.Hyperdrive = addBinding(b.Hyperdrive,
				CFHyperdriveBinding{Name: hd.Binding, ID: "", Ref: hd.Name}, hyperdriveBindingName)
		}
	}
}

// synthesizeServiceBindings does the same for Queues (producer side),
// Vectorize and dispatch namespaces.
func synthesizeServiceBindings(cloudflare *CloudflareConfig) {
	res := cloudflare.Resources

	for i := range res.Queues {
		if queue := &res.Queues[i]; queue.Binding != "" {
			b := ensureBindings(cloudflare)
			if b.Queues == nil {
				b.Queues = new(CFQueueBindings)
			}

			b.Queues.Producers = addBinding(b.Queues.Producers, CFQueueProducer{
				Name:          queue.Binding,
				Queue:         queue.Name,
				DeliveryDelay: queue.DeliveryDelay,
			}, queueProducerName)
		}
	}

	for i := range res.Vectorize {
		if vec := &res.Vectorize[i]; vec.Binding != "" {
			b := ensureBindings(cloudflare)
			b.Vectorize = addBinding(b.Vectorize,
				CFVectorizeBinding{Name: vec.Binding, Index: vec.Name, IndexNameAlias: ""}, vectorizeBindingName)
		}
	}

	for i := range res.DispatchNamespaces {
		if ns := &res.DispatchNamespaces[i]; ns.Binding != "" {
			b := ensureBindings(cloudflare)
			b.DispatchNamespaces = addBinding(b.DispatchNamespaces, CFDispatchNamespaceBinding{
				Name:      ns.Binding,
				Namespace: ns.Name,
				Ref:       ns.Name,
			}, dispatchNamespaceName)
		}
	}
}
