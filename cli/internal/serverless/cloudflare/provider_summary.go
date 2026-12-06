package cloudflare

import (
	"fmt"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// Binding types reported in core.BindingSummary.Type by GetResourceMap.
const (
	bindingSummaryTypeR2              = "r2"
	bindingSummaryTypeD1              = "d1"
	bindingSummaryTypeKV              = "kv"
	bindingSummaryTypeHyperdrive      = "hyperdrive"
	bindingSummaryTypeQueue           = "queue"
	bindingSummaryTypeVectorize       = "vectorize"
	bindingSummaryTypeAI              = "ai"
	bindingSummaryTypeDurableObject   = "durable_object"
	bindingSummaryTypeWorkflow        = "workflow"
	bindingSummaryTypeImages          = "images"
	bindingSummaryTypeService         = "service"
	bindingSummaryTypeBrowser         = "browser"
	bindingSummaryTypeAnalytics       = "analytics_engine"
	bindingSummaryTypeDispatch        = "dispatch_namespace"
	bindingSummaryTypeMTLS            = "mtls_certificate"
	bindingSummaryTypeRateLimit       = "ratelimit"
	bindingSummaryTypeSecretsStore    = "secrets_store"
	bindingSummaryTypeVersionMetadata = "version_metadata"
	bindingSummaryTypePlainText       = "plain_text"
)

// bindingSummarizer turns one kind of declared binding into report rows.
type bindingSummarizer func(bindings *config.CFBindings) []core.BindingSummary

// summarizeCloudflareBindings lists every declared binding for the resource
// map, with the implicit ASSETS R2 binding first when it isn't declared.
func summarizeCloudflareBindings(cfBlock *config.CloudflareConfig, defaultBucket string) []core.BindingSummary {
	out := summarizeR2Bindings(cfBlock.Bindings, defaultBucket)

	if cfBlock.Bindings == nil {
		return out
	}

	for _, summarize := range bindingSummarizers() {
		out = append(out, summarize(cfBlock.Bindings)...)
	}

	return out
}

// bindingSummarizers returns the per-kind summarizers in report order.
func bindingSummarizers() []bindingSummarizer {
	return []bindingSummarizer{
		summarizeD1Bindings,
		summarizeKVBindings,
		summarizeHyperdriveBindings,
		summarizeQueueProducerBindings,
		summarizeVectorizeBindings,
		summarizeAIBindings,
		summarizeDurableObjectBindings,
		summarizeWorkflowBindings,
		summarizeImagesBindings,
		summarizeServiceBindings,
		summarizeBrowserBindings,
		summarizeAnalyticsEngineBindings,
		summarizeDispatchNamespaceBindings,
		summarizeMTLSBindings,
		summarizeRateLimiterBindings,
		summarizeSecretsStoreBindings,
		summarizeVersionMetadataBinding,
		summarizePlainTextBindings,
	}
}

// summarizeEach maps every item of a binding list to one summary row.
func summarizeEach[T any](items []T, summarize func(item *T) core.BindingSummary) []core.BindingSummary {
	out := make([]core.BindingSummary, 0, len(items))
	for i := range items {
		out = append(out, summarize(&items[i]))
	}

	return out
}

// bindingTargetOr returns primary, or fallback when primary is empty.
func bindingTargetOr(primary, fallback string) string {
	if primary == "" {
		return fallback
	}

	return primary
}

// summarizeR2Bindings lists declared R2 bindings and prepends the implicit
// ASSETS binding to defaultBucket when no binding already uses that name.
func summarizeR2Bindings(bindings *config.CFBindings, defaultBucket string) []core.BindingSummary {
	var out []core.BindingSummary

	hasAssets := false

	if bindings != nil {
		for i := range bindings.R2 {
			binding := &bindings.R2[i]
			if binding.Name == defaultR2AssetsBindingName {
				hasAssets = true
			}

			target := bindingTargetOr(bindingTargetOr(binding.Bucket, binding.Ref), defaultBucket)
			out = append(out, core.BindingSummary{Name: binding.Name, Type: bindingSummaryTypeR2, Target: target})
		}
	}

	if !hasAssets && defaultBucket != "" {
		assets := core.BindingSummary{Name: defaultR2AssetsBindingName, Type: bindingSummaryTypeR2, Target: defaultBucket}
		out = append([]core.BindingSummary{assets}, out...)
	}

	return out
}

func summarizeD1Bindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.D1, func(item *config.CFD1Binding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeD1, Target: bindingTargetOr(item.Ref, item.ID)}
	})
}

func summarizeKVBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.KV, func(item *config.CFKVBinding) core.BindingSummary {
		return core.BindingSummary{
			Name: item.Name, Type: bindingSummaryTypeKV, Target: bindingTargetOr(item.Ref, item.NamespaceID),
		}
	})
}

func summarizeHyperdriveBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Hyperdrive, func(item *config.CFHyperdriveBinding) core.BindingSummary {
		return core.BindingSummary{
			Name: item.Name, Type: bindingSummaryTypeHyperdrive, Target: bindingTargetOr(item.Ref, item.ID),
		}
	})
}

func summarizeQueueProducerBindings(bindings *config.CFBindings) []core.BindingSummary {
	if bindings.Queues == nil {
		return nil
	}

	return summarizeEach(bindings.Queues.Producers, func(item *config.CFQueueProducer) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeQueue, Target: item.Queue}
	})
}

func summarizeVectorizeBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Vectorize, func(item *config.CFVectorizeBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeVectorize, Target: item.Index}
	})
}

func summarizeAIBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.AI, func(item *config.CFAIBinding) core.BindingSummary {
		target := "workers-ai"
		if item.Gateway != nil && item.Gateway.ID != "" {
			target = "gateway:" + item.Gateway.ID
		}

		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeAI, Target: target}
	})
}

func summarizeDurableObjectBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.DurableObjects, func(item *config.CFDOBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeDurableObject, Target: item.ClassName}
	})
}

func summarizeWorkflowBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Workflows, func(item *config.CFWorkflowBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Binding, Type: bindingSummaryTypeWorkflow, Target: item.Name}
	})
}

func summarizeImagesBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Images, func(item *config.CFImagesBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeImages, Target: "cloudflare-images"}
	})
}

func summarizeServiceBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Services, func(item *config.CFServiceBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeService, Target: item.Service}
	})
}

func summarizeBrowserBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.Browser, func(item *config.CFBrowserBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeBrowser, Target: "browser-rendering"}
	})
}

func summarizeAnalyticsEngineBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.AnalyticsEngine, func(item *config.CFAnalyticsEngineBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeAnalytics, Target: item.Dataset}
	})
}

func summarizeDispatchNamespaceBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.DispatchNamespaces, func(item *config.CFDispatchNamespaceBinding) core.BindingSummary {
		return core.BindingSummary{
			Name: item.Name, Type: bindingSummaryTypeDispatch, Target: bindingTargetOr(item.Namespace, item.Ref),
		}
	})
}

func summarizeMTLSBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.MTLSCertificates, func(item *config.CFMTLSBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeMTLS, Target: item.CertificateID}
	})
}

func summarizeRateLimiterBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.RateLimiters, func(item *config.CFRateLimiterBinding) core.BindingSummary {
		target := fmt.Sprintf("%d/%ds", item.Limit, item.Period)

		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeRateLimit, Target: target}
	})
}

func summarizeSecretsStoreBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.SecretsStore, func(item *config.CFSecretStoreBinding) core.BindingSummary {
		target := bindingTargetOr(item.Ref, item.StoreID) + "/" + item.SecretName

		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypeSecretsStore, Target: target}
	})
}

func summarizeVersionMetadataBinding(bindings *config.CFBindings) []core.BindingSummary {
	if bindings.VersionMetadata == nil || bindings.VersionMetadata.Name == "" {
		return nil
	}

	return []core.BindingSummary{{
		Name:   bindings.VersionMetadata.Name,
		Type:   bindingSummaryTypeVersionMetadata,
		Target: "worker-version",
	}}
}

func summarizePlainTextBindings(bindings *config.CFBindings) []core.BindingSummary {
	return summarizeEach(bindings.PlainText, func(item *config.CFPlainTextBinding) core.BindingSummary {
		return core.BindingSummary{Name: item.Name, Type: bindingSummaryTypePlainText, Target: item.Value}
	})
}

// summarizeProvisionedResources lists the resources recorded in the local
// cf-state manifest. Any failure to read it yields nil: the report is
// informational and must not fail a status call.
func (p *CloudflareProvider) summarizeProvisionedResources() []core.ResourceSummary {
	if p.apiToken == "" {
		return nil
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return nil
	}

	manifest, err := p.loadResourceManifest(p.cfStatePath(), key)
	if err != nil {
		return nil
	}

	recs := manifest.List()

	out := make([]core.ResourceSummary, 0, len(recs))
	for i := range recs {
		out = append(out, core.ResourceSummary{
			Kind: recs[i].Kind,
			Name: recs[i].Name,
			ID:   recs[i].ID,
		})
	}

	return out
}
