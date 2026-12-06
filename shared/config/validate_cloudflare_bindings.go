package config

import "strings"

// bindingNames records which binding kind first claimed each Worker binding
// name. All binding kinds share one env namespace, so a name may appear once.
type bindingNames map[string]string

// claim registers name for kind, rejecting blank and duplicate names.
func (seen bindingNames) claim(kind, name string) error {
	if strings.TrimSpace(name) == "" {
		return cfInvalid("serverless.cloudflare.bindings.%s: binding name is required", kind)
	}

	if prev, dup := seen[name]; dup {
		return cfInvalid("duplicate Cloudflare Worker binding name %q (declared in both %s and %s)", name, prev, kind)
	}

	seen[name] = kind

	return nil
}

// checkBindings claims the name of every entry in list and then runs extra (if
// non-nil) on it, entry by entry, so errors surface in declaration order.
func checkBindings[T any](
	seen bindingNames, kind string, list []T, nameOf func(*T) string, extra func(*T) error,
) error {
	for i := range list {
		item := &list[i]

		err := seen.claim(kind, nameOf(item))
		if err != nil {
			return err
		}

		if extra == nil {
			continue
		}

		err = extra(item)
		if err != nil {
			return err
		}
	}

	return nil
}

// validateCFBindings enforces unique, non-empty binding names across every
// Worker binding type, plus the per-type required fields.
func validateCFBindings(bindings *CFBindings) error {
	seen := bindingNames{}

	return firstError(
		func() error { return checkBindings(seen, "r2", bindings.R2, r2BindingName, nil) },
		func() error { return checkBindings(seen, "d1", bindings.D1, d1BindingName, nil) },
		func() error { return checkBindings(seen, "kv", bindings.KV, kvBindingName, nil) },
		func() error {
			return checkBindings(seen, "hyperdrive", bindings.Hyperdrive, hyperdriveBindingName, nil)
		},
		func() error {
			return checkBindings(seen, "queues.producers", bindings.Queues.producers(), queueProducerName, nil)
		},
		func() error { return checkBindings(seen, "vectorize", bindings.Vectorize, vectorizeBindingName, nil) },
		func() error { return checkBindings(seen, "ai", bindings.AI, aiBindingName, nil) },
		func() error {
			return checkBindings(seen, "durable_objects", bindings.DurableObjects, durableObjectName, checkDurableObject)
		},
		func() error {
			return checkBindings(seen, "workflows", bindings.Workflows, workflowBindingName, checkWorkflow)
		},
		func() error { return checkBindings(seen, "secrets_store", bindings.SecretsStore, secretStoreName, nil) },
		func() error { return checkBindings(seen, "images", bindings.Images, imagesBindingName, nil) },
		func() error {
			return checkBindings(seen, "services", bindings.Services, serviceBindingName, checkService)
		},
		func() error { return checkBindings(seen, "browser", bindings.Browser, browserBindingName, nil) },
		func() error {
			return checkBindings(seen, "analytics_engine", bindings.AnalyticsEngine, analyticsEngineName, checkAnalyticsEngine)
		},
		func() error {
			return checkBindings(seen, "dispatch_namespaces", bindings.DispatchNamespaces, dispatchNamespaceName, nil)
		},
		func() error {
			return checkBindings(seen, "mtls_certificates", bindings.MTLSCertificates, mtlsBindingName, nil)
		},
		func() error {
			return checkBindings(seen, "ratelimit", bindings.RateLimiters, rateLimiterName, checkRateLimiter)
		},
		func() error { return checkBindings(seen, "plain_text", bindings.PlainText, plainTextName, nil) },
		func() error {
			return checkBindings(seen, "version_metadata", bindings.versionMetadata(), versionMetadataName, nil)
		},
	)
}

// producers returns the queue producer bindings, or nil when queues is unset.
func (q *CFQueueBindings) producers() []CFQueueProducer {
	if q == nil {
		return nil
	}

	return q.Producers
}

// versionMetadata returns the single optional version-metadata binding as a
// zero- or one-element slice so it validates like every other kind.
func (b *CFBindings) versionMetadata() []CFVersionMetadataBinding {
	if b.VersionMetadata == nil {
		return nil
	}

	return []CFVersionMetadataBinding{*b.VersionMetadata}
}

func checkDurableObject(obj *CFDOBinding) error {
	if strings.TrimSpace(obj.ClassName) == "" {
		return cfInvalid("serverless.cloudflare.bindings.durable_objects[%s]: class (or class_name) is required", obj.Name)
	}

	return nil
}

func checkWorkflow(flow *CFWorkflowBinding) error {
	if strings.TrimSpace(flow.Name) == "" || strings.TrimSpace(flow.ClassName) == "" {
		return cfInvalid("serverless.cloudflare.bindings.workflows[%s]: name and class_name are required", flow.Binding)
	}

	return nil
}

func checkService(svc *CFServiceBinding) error {
	if strings.TrimSpace(svc.Service) == "" {
		return cfInvalid("serverless.cloudflare.bindings.services[%s]: target service name is required", svc.Name)
	}

	return nil
}

func checkAnalyticsEngine(ae *CFAnalyticsEngineBinding) error {
	if strings.TrimSpace(ae.Dataset) == "" {
		return cfInvalid("serverless.cloudflare.bindings.analytics_engine[%s]: dataset is required", ae.Name)
	}

	return nil
}

func checkRateLimiter(rl *CFRateLimiterBinding) error {
	if rl.Period != rateLimitPeriodShort && rl.Period != rateLimitPeriodLong {
		return cfInvalid("serverless.cloudflare.bindings.ratelimit[%s]: period must be 10 or 60 seconds (got %d)",
			rl.Name, rl.Period)
	}

	return nil
}

// Name accessors, one per binding type, for the generic helpers above and in
// normalize_cloudflare.go. A workflow's env name is its Binding field.

func r2BindingName(b *CFR2Binding) string                        { return b.Name }
func d1BindingName(b *CFD1Binding) string                        { return b.Name }
func kvBindingName(b *CFKVBinding) string                        { return b.Name }
func hyperdriveBindingName(b *CFHyperdriveBinding) string        { return b.Name }
func queueProducerName(b *CFQueueProducer) string                { return b.Name }
func vectorizeBindingName(b *CFVectorizeBinding) string          { return b.Name }
func aiBindingName(b *CFAIBinding) string                        { return b.Name }
func durableObjectName(b *CFDOBinding) string                    { return b.Name }
func workflowBindingName(b *CFWorkflowBinding) string            { return b.Binding }
func secretStoreName(b *CFSecretStoreBinding) string             { return b.Name }
func imagesBindingName(b *CFImagesBinding) string                { return b.Name }
func serviceBindingName(b *CFServiceBinding) string              { return b.Name }
func browserBindingName(b *CFBrowserBinding) string              { return b.Name }
func analyticsEngineName(b *CFAnalyticsEngineBinding) string     { return b.Name }
func dispatchNamespaceName(b *CFDispatchNamespaceBinding) string { return b.Name }
func mtlsBindingName(b *CFMTLSBinding) string                    { return b.Name }
func rateLimiterName(b *CFRateLimiterBinding) string             { return b.Name }
func plainTextName(b *CFPlainTextBinding) string                 { return b.Name }
func versionMetadataName(b *CFVersionMetadataBinding) string     { return b.Name }
