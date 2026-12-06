package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// dispatchNSKind is the resource kind (plan items, cfstate, ref resolver) for
// Workers for Platforms dispatch namespaces.
const (
	dispatchNSKind = "dispatch_namespace"
	// dispatchNSCreateNameField is the JSON field naming a namespace on create.
	dispatchNSCreateNameField = "name"
)

var errDispatchNSNameRequired = errors.New("dispatch_namespace: name is required")

// dispatchNSPath returns the API path of one dispatch namespace.
func (p *CloudflareProvider) dispatchNSPath(name string) string {
	return fmt.Sprintf("/accounts/%s/workers/dispatch/namespaces/%s", p.accountID, name)
}

// findDispatchNamespace returns name when the namespace exists, "" when it
// does not, or an error for any other API failure.
func (p *CloudflareProvider) findDispatchNamespace(ctx context.Context, name string) (string, error) {
	err := p.cf.Get(ctx, p.dispatchNSPath(name), nil, nil)
	if err != nil {
		if isCFNotFound(err) {
			return "", nil
		}

		return "", fmt.Errorf("get dispatch namespace %q: %w", name, err)
	}

	return name, nil
}

func (p *CloudflareProvider) planDispatchNamespace(
	ctx context.Context, decl config.CFDispatchNamespaceResource,
) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errDispatchNSNameRequired
	}

	existing, err := p.findDispatchNamespace(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan dispatch_namespace %q: %w", decl.Name, err)
	}

	action := PlanNoOp
	if existing == "" {
		action = PlanCreate
	}

	return PlanItem{Kind: dispatchNSKind, Name: decl.Name, Action: action, Detail: ""}, nil
}

func (p *CloudflareProvider) ensureDispatchNamespace(
	ctx context.Context, decl config.CFDispatchNamespaceResource,
) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errDispatchNSNameRequired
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

	err = p.cf.Post(ctx, path, map[string]string{dispatchNSCreateNameField: decl.Name}, nil)
	if err != nil {
		return "", fmt.Errorf("create dispatch_namespace %q: %w", decl.Name, err)
	}

	p.markCreated(dispatchNSKind, decl.Name)
	p.log.Info("Dispatch Namespace created: %s", decl.Name)

	return decl.Name, nil
}

func (p *CloudflareProvider) deleteDispatchNamespace(ctx context.Context, name string) error {
	err := p.cf.Delete(ctx, p.dispatchNSPath(name), nil, nil)
	if err != nil {
		return fmt.Errorf("delete dispatch namespace %q: %w", name, err)
	}

	return nil
}
