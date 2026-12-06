package cloudflare

import (
	"context"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// reconcileWorkflows registers every self-hosted Workflow declared under
// serverless.cloudflare.bindings.workflows after the Worker upload completes
// and records them in provisioned state so `nextdeploy destroy` cleans them up.
func (p *CloudflareProvider) reconcileWorkflows(
	ctx context.Context, workerName string, cfBlock *config.CloudflareConfig,
) error {
	if cfBlock == nil || cfBlock.Bindings == nil || len(cfBlock.Bindings.Workflows) == 0 {
		return nil
	}

	for _, workflow := range cfBlock.Bindings.Workflows {
		targetScript := strings.TrimSpace(workflow.ScriptName)
		if targetScript == "" {
			targetScript = workerName
		}

		path := fmt.Sprintf("/accounts/%s/workflows/%s", p.accountID, workflow.Name)

		body := map[string]string{
			"class_name":  workflow.ClassName,
			"script_name": targetScript,
		}

		err := p.cf.Put(ctx, path, body, nil)
		if err != nil {
			return fmt.Errorf("reconcile workflow %q (class=%s script=%s): %w",
				workflow.Name, workflow.ClassName, targetScript, err)
		}

		p.log.Info("Workflow reconciled: %s (class=%s, script=%s)", workflow.Name, workflow.ClassName, targetScript)

		if p.provisioned == nil {
			p.provisioned = newResourceMap()
		}

		p.provisioned.set(cfResourceKindWorkflow, workflow.Name, workflow.Name)
	}

	return nil
}

func (p *CloudflareProvider) deleteWorkflow(ctx context.Context, name string) error {
	path := fmt.Sprintf("/accounts/%s/workflows/%s", p.accountID, name)

	err := p.cf.Delete(ctx, path, nil, nil)
	if err != nil {
		return fmt.Errorf("delete workflow %q: %w", name, err)
	}

	return nil
}
