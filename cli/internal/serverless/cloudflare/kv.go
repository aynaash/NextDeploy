package cloudflare

import (
	"context"
	"fmt"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/kv"
)

// ensureKVNamespace creates a KV namespace with the given title if one doesn't
// already exist (titles are unique per account). Returns the namespace UUID.
//
// KV namespaces back the protection guard's per-IP rate limiter, so this is how
// `cloudflare.protection.rate_limit` becomes turnkey: declare a resources.kv
// entry + a ref binding and the namespace is provisioned automatically.
func (p *CloudflareProvider) ensureKVNamespace(ctx context.Context, title string) (string, error) {
	existingID, err := p.findKVNamespaceID(ctx, title)
	if err != nil {
		return "", fmt.Errorf("list kv namespaces: %w", err)
	}

	if existingID != "" {
		p.log.Info("KV namespace already exists: %s (id=%s)", title, existingID)

		return existingID, nil
	}

	created, err := p.cf.KV.Namespaces.New(ctx, kv.NamespaceNewParams{
		AccountID: cloudflare.F(p.accountID),
		Title:     cloudflare.F(title),
	})
	if err != nil {
		return "", fmt.Errorf("create kv namespace %q: %w", title, err)
	}

	p.markCreated(cfResourceKindKV, title)
	p.log.Info("KV namespace created: %s (id=%s)", title, created.ID)

	return created.ID, nil
}

// findKVNamespaceID returns the UUID of the namespace with the given title, or
// "" if none. Titles are the unique key; there is no get-by-title endpoint.
func (p *CloudflareProvider) findKVNamespaceID(ctx context.Context, title string) (string, error) {
	iter := p.cf.KV.Namespaces.ListAutoPaging(ctx, kv.NamespaceListParams{
		AccountID: cloudflare.F(p.accountID),
	})

	return findIDInCFListPager(iter, func(ns kv.Namespace) (string, bool) {
		return ns.ID, ns.Title == title
	})
}
