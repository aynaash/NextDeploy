package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"
)

func (p *CloudflareProvider) findDispatchNamespace(ctx context.Context, name string) (string, error) {
	path := fmt.Sprintf("/accounts/%s/workers/dispatch/namespaces/%s", p.accountID, name)
	err := p.cf.Get(ctx, path, nil, nil)
	if err != nil {
		if isCFNotFound(err) {
			return "", nil
		}

		return "", err
	}

	return name, nil
}

func (p *CloudflareProvider) planDispatchNamespace(ctx context.Context, decl config.CFDispatchNamespaceResource) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errors.New("dispatch_namespace: name is required")
	}

	existing, err := p.findDispatchNamespace(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan dispatch_namespace %q: %w", decl.Name, err)
	}

	if existing == "" {
		return PlanItem{Kind: "dispatch_namespace", Name: decl.Name, Action: PlanCreate}, nil
	}

	return PlanItem{Kind: "dispatch_namespace", Name: decl.Name, Action: PlanNoOp}, nil
}

func (p *CloudflareProvider) ensureDispatchNamespace(ctx context.Context, decl config.CFDispatchNamespaceResource) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errors.New("dispatch_namespace: name is required")
	}

	existing, err := p.findDispatchNamespace(ctx, decl.Name)
	if err != nil {
		return "", fmt.Errorf("get dispatch_namespace %q: %w", decl.Name, err)
	}

	if existing != "" {
		p.log.Info("Dispatch Namespace already exists: %s", decl.Name)

		return decl.Name, nil
	}

	path := fmt.Sprintf("/accounts/%s/workers/dispatch/namespaces", p.accountID)
	if err := p.cf.Post(ctx, path, map[string]string{"name": decl.Name}, nil); err != nil {
		return "", fmt.Errorf("create dispatch_namespace %q: %w", decl.Name, err)
	}

	p.markCreated("dispatch_namespace", decl.Name)
	p.log.Info("Dispatch Namespace created: %s", decl.Name)

	return decl.Name, nil
}

func (p *CloudflareProvider) deleteDispatchNamespace(ctx context.Context, name string) error {
	path := fmt.Sprintf("/accounts/%s/workers/dispatch/namespaces/%s", p.accountID, name)

	return p.cf.Delete(ctx, path, nil, nil)
}
