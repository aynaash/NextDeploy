package config

import (
	"slices"
	"strings"
)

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
		func() error { return checkBindings(seen, "d1", bindings.D1, d1BindingName, checkD1Binding) },
		func() error { return checkBindings(seen, "kv", bindings.KV, kvBindingName, checkKVBinding) },
		func() error {
			return checkBindings(seen, "hyperdrive", bindings.Hyperdrive, hyperdriveBindingName, checkHyperdriveBinding)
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
		func() error {
			return checkBindings(seen, "secrets_store", bindings.SecretsStore, secretStoreName, checkSecretStoreBinding)
		},
		func() error { return checkBindings(seen, "images", bindings.Images, imagesBindingName, nil) },
		func() error {
			return checkBindings(seen, "services", bindings.Services, serviceBindingName, checkService)
		},
		func() error { return checkBindings(seen, "browser", bindings.Browser, browserBindingName, nil) },
		func() error {
			return checkBindings(seen, "analytics_engine", bindings.AnalyticsEngine, analyticsEngineName, checkAnalyticsEngine)
		},
		func() error {
			return checkBindings(seen, "dispatch_namespaces", bindings.DispatchNamespaces, dispatchNamespaceName,
				checkDispatchNamespace)
		},
		func() error {
			return checkBindings(seen, "mtls_certificates", bindings.MTLSCertificates, mtlsBindingName, checkMTLS)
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

func checkRateLimiter(limiter *CFRateLimiterBinding) error {
	if limiter.NamespaceID == "" {
		return cfInvalid("serverless.cloudflare.bindings.ratelimit[%s]: namespace_id is required", limiter.Name)
	}

	if limiter.Limit < 1 {
		return cfInvalid("serverless.cloudflare.bindings.ratelimit[%s]: limit must be 1 or more (got %d)",
			limiter.Name, limiter.Limit)
	}

	if limiter.Period != rateLimitPeriodShort && limiter.Period != rateLimitPeriodLong {
		return cfInvalid("serverless.cloudflare.bindings.ratelimit[%s]: period must be 10 or 60 seconds (got %d)",
			limiter.Name, limiter.Period)
	}

	return nil
}

// The checks below mirror what the Worker upload (cli/internal/serverless/
// cloudflare/bindings.go) refuses, so a missing id fails at load instead of
// after a build. Aliases are already folded (normalizeBindingAliases).

// checkD1Binding requires id or ref.
func checkD1Binding(db *CFD1Binding) error {
	return needOneOf("d1", db.Name, "id or ref", db.ID, db.Ref)
}

// checkKVBinding requires namespace_id (or its alias id) or ref.
func checkKVBinding(kv *CFKVBinding) error {
	return needOneOf("kv", kv.Name, "namespace_id or ref", kv.NamespaceID, kv.IDAlias, kv.Ref)
}

// checkHyperdriveBinding requires id or ref.
func checkHyperdriveBinding(hd *CFHyperdriveBinding) error {
	return needOneOf("hyperdrive", hd.Name, "id or ref", hd.ID, hd.Ref)
}

// checkSecretStoreBinding requires secret_name and store_id or ref.
func checkSecretStoreBinding(store *CFSecretStoreBinding) error {
	if store.SecretName == "" {
		return cfInvalid("serverless.cloudflare.bindings.secrets_store[%s]: secret_name is required", store.Name)
	}

	return needOneOf("secrets_store", store.Name, "store_id or ref", store.StoreID, store.Ref)
}

// checkDispatchNamespace requires namespace or ref.
func checkDispatchNamespace(dispatch *CFDispatchNamespaceBinding) error {
	return needOneOf("dispatch_namespaces", dispatch.Name, "namespace or ref", dispatch.Namespace, dispatch.Ref)
}

// checkMTLS requires certificate_id.
func checkMTLS(cert *CFMTLSBinding) error {
	return needOneOf("mtls_certificates", cert.Name, "certificate_id", cert.CertificateID)
}

// needOneOf fails unless one of values is non-empty.
func needOneOf(kind, name, keys string, values ...string) error {
	if slices.ContainsFunc(values, func(v string) bool { return v != "" }) {
		return nil
	}

	return cfInvalid("serverless.cloudflare.bindings.%s[%s]: %s is required", kind, name, keys)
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
