package cloudflare

import (
	"context"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"
)

// reconcileWorkflows registers every self-hosted Workflow declared under
// serverless.cloudflare.bindings.workflows after the Worker upload completes
// and records them in provisioned state so `nextdeploy destroy` cleans them up.
func (p *CloudflareProvider) reconcileWorkflows(ctx context.Context, workerName string, cfBlock *config.CloudflareConfig) error {
	if cfBlock == nil || cfBlock.Bindings == nil || len(cfBlock.Bindings.Workflows) == 0 {
		return nil
	}

	for _, wf := range cfBlock.Bindings.Workflows {
		targetScript := strings.TrimSpace(wf.ScriptName)
		if targetScript == "" {
			targetScript = workerName
		}

		path := fmt.Sprintf("/accounts/%s/workflows/%s", p.accountID, wf.Name)

		body := map[string]string{
			"class_name":  wf.ClassName,
			"script_name": targetScript,
		}
		err := p.cf.Put(ctx, path, body, nil)
		if err != nil {
			return fmt.Errorf("reconcile workflow %q (class=%s script=%s): %w", wf.Name, wf.ClassName, targetScript, err)
		}

		p.log.Info("Workflow reconciled: %s (class=%s, script=%s)", wf.Name, wf.ClassName, targetScript)

		if p.provisioned == nil {
			p.provisioned = newResourceMap()
		}

		p.provisioned.set("workflow", wf.Name, wf.Name)
	}

	return nil
}

func (p *CloudflareProvider) deleteWorkflow(ctx context.Context, name string) error {
	path := fmt.Sprintf("/accounts/%s/workflows/%s", p.accountID, name)

	return p.cf.Delete(ctx, path, nil, nil)
}
