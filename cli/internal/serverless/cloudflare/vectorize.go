package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/vectorize"
)

var (
	errVectorizeNameRequired = errors.New("vectorize: name is required")
	// errVectorizeImmutableDrift marks a declared dimensions/metric that differs
	// from the live index. Rendered as the word "drift" inside the message.
	errVectorizeImmutableDrift = errors.New("drift")
	errUnknownVectorizeMetric  = errors.New("unknown metric")
)

// ensureVectorizeIndex creates or validates a Vectorize index against the
// declared dimensions + metric.
//
// Idempotency note (Pesastream §10): dimensions and metric are IMMUTABLE
// after creation. If the existing index has different values from the
// declaration, we error loudly rather than recreate — destroying a Vectorize
// index also destroys every embedding stored in it. Operator must drop the
// index manually if they really want a recreate.
//
// Returns the index name (CF uses name-as-ID for Vectorize, so there is no
// separate UUID — we still stash it in the resource map for symmetry).
//
//nolint:gocritic // hugeParam: by-value signature is called from resources.go, which is outside this slice.
func (p *CloudflareProvider) ensureVectorizeIndex(
	ctx context.Context,
	decl config.CFVectorizeResource,
) (string, error) {
	if decl.Name == "" {
		return "", errVectorizeNameRequired
	}

	if decl.Dimensions <= 0 {
		return "", fmt.Errorf("vectorize %q: %w", decl.Name, errVectorizeDimsNotPositive)
	}

	metric, err := normalizeVectorizeMetric(decl.Metric)
	if err != nil {
		return "", fmt.Errorf("vectorize %q: %w", decl.Name, err)
	}

	existing, err := p.cf.Vectorize.Indexes.Get(ctx, decl.Name, vectorize.IndexGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err == nil {
		return p.adoptExistingVectorizeIndex(ctx, &decl, metric, existing)
	}

	if !isCFNotFound(err) {
		return "", fmt.Errorf("vectorize %q: get: %w", decl.Name, err)
	}

	return p.createVectorizeIndex(ctx, &decl, metric)
}

// adoptExistingVectorizeIndex validates that the live index matches the
// immutable declared settings, then reconciles its metadata indexes.
func (p *CloudflareProvider) adoptExistingVectorizeIndex(
	ctx context.Context,
	decl *config.CFVectorizeResource,
	metric vectorize.IndexDimensionConfigurationMetric,
	existing *vectorize.CreateIndex,
) (string, error) {
	err := checkVectorizeImmutableSettings(decl.Name, decl.Dimensions, metric, &existing.Config)
	if err != nil {
		return "", err
	}

	p.log.Info("Vectorize index already exists: %s (dims=%d, metric=%s)",
		decl.Name, existing.Config.Dimensions, existing.Config.Metric)

	err = p.reconcileVectorizeMetadataIndexes(ctx, decl.Name, decl.MetadataIndexes)
	if err != nil {
		return "", err
	}

	return decl.Name, nil
}

// checkVectorizeImmutableSettings returns an errVectorizeImmutableDrift error
// when the live index's dimensions or metric differ from the declaration.
func checkVectorizeImmutableSettings(
	name string,
	dimensions int,
	metric vectorize.IndexDimensionConfigurationMetric,
	existing *vectorize.IndexDimensionConfiguration,
) error {
	if int64(dimensions) != existing.Dimensions {
		return fmt.Errorf(
			"vectorize %q %w: declared dimensions=%d, existing=%d. Vectorize dimensions are immutable; "+
				"manually delete the index if you really want to recreate (this destroys all embeddings)",
			name, errVectorizeImmutableDrift, dimensions, existing.Dimensions,
		)
	}

	if existing.Metric != metric {
		return fmt.Errorf(
			"vectorize %q %w: declared metric=%q, existing=%q. Vectorize metric is immutable",
			name, errVectorizeImmutableDrift, metric, existing.Metric,
		)
	}

	return nil
}

// createVectorizeIndex creates the declared index and its metadata indexes.
func (p *CloudflareProvider) createVectorizeIndex(
	ctx context.Context,
	decl *config.CFVectorizeResource,
	metric vectorize.IndexDimensionConfigurationMetric,
) (string, error) {
	createParams := vectorize.IndexNewParams{
		AccountID: cloudflare.F(p.accountID),
		Name:      cloudflare.F(decl.Name),
		Config: cloudflare.F[vectorize.IndexNewParamsConfigUnion](vectorize.IndexDimensionConfigurationParam{
			Dimensions: cloudflare.F(int64(decl.Dimensions)),
			Metric:     cloudflare.F(metric),
		}),
	}
	if decl.Description != "" {
		createParams.Description = cloudflare.F(decl.Description)
	}

	created, err := p.cf.Vectorize.Indexes.New(ctx, createParams)
	if err != nil {
		return "", fmt.Errorf("vectorize %q: create: %w", decl.Name, err)
	}

	p.markCreated(planItemKindVectorize, decl.Name)
	p.log.Info("Vectorize index created: %s (dims=%d, metric=%s)", created.Name, decl.Dimensions, metric)

	err = p.reconcileVectorizeMetadataIndexes(ctx, created.Name, decl.MetadataIndexes)
	if err != nil {
		return "", err
	}

	return created.Name, nil
}

// missingVectorizeMetadataIndexes returns the desired metadata indexes that do
// not exist on the live index with the declared type.
func (p *CloudflareProvider) missingVectorizeMetadataIndexes(
	ctx context.Context,
	indexName string,
	desired []config.CFVectorizeMetaIndex,
) ([]config.CFVectorizeMetaIndex, error) {
	if len(desired) == 0 {
		return nil, nil
	}

	resp, err := p.cf.Vectorize.Indexes.MetadataIndex.List(ctx, indexName, vectorize.IndexMetadataIndexListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return nil, fmt.Errorf("cloudflare api: %w", err)
	}

	existing := make(map[string]string, len(resp.MetadataIndexes))
	for i := range resp.MetadataIndexes {
		index := &resp.MetadataIndexes[i]
		existing[index.PropertyName] = strings.ToLower(string(index.IndexType))
	}

	var missing []config.CFVectorizeMetaIndex

	for _, want := range desired {
		if existing[want.PropertyName] != strings.ToLower(strings.TrimSpace(want.Type)) {
			missing = append(missing, want)
		}
	}

	return missing, nil
}

// reconcileVectorizeMetadataIndexes creates every missing metadata index.
func (p *CloudflareProvider) reconcileVectorizeMetadataIndexes(
	ctx context.Context,
	indexName string,
	desired []config.CFVectorizeMetaIndex,
) error {
	if len(desired) == 0 {
		return nil
	}

	missing, err := p.missingVectorizeMetadataIndexes(ctx, indexName, desired)
	if err != nil {
		return fmt.Errorf("vectorize %q list metadata indexes: %w", indexName, err)
	}

	for _, index := range missing {
		indexType := vectorize.IndexMetadataIndexNewParamsIndexType(strings.ToLower(strings.TrimSpace(index.Type)))

		_, err = p.cf.Vectorize.Indexes.MetadataIndex.New(ctx, indexName, vectorize.IndexMetadataIndexNewParams{
			AccountID:    cloudflare.F(p.accountID),
			PropertyName: cloudflare.F(index.PropertyName),
			IndexType:    cloudflare.F(indexType),
		})
		if err != nil {
			return fmt.Errorf("vectorize %q create metadata index %q: %w", indexName, index.PropertyName, err)
		}

		p.log.Info("Vectorize %s: created metadata index %s (%s)", indexName, index.PropertyName, index.Type)
	}

	return nil
}

// normalizeVectorizeMetric maps user-friendly metric strings to the SDK enum.
// Accepts "cosine"/"euclidean"/"dot-product" (with hyphens or underscores).
func normalizeVectorizeMetric(metric string) (vectorize.IndexDimensionConfigurationMetric, error) {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(metric), "_", "-")) {
	case "cosine":
		return vectorize.IndexDimensionConfigurationMetricCosine, nil
	case "euclidean":
		return vectorize.IndexDimensionConfigurationMetricEuclidean, nil
	case "dot-product", "dotproduct":
		return vectorize.IndexDimensionConfigurationMetricDOTProduct, nil
	default:
		return "", fmt.Errorf("%w %q (want cosine|euclidean|dot-product)", errUnknownVectorizeMetric, metric)
	}
}
