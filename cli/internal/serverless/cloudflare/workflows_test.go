package cloudflare

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func cfConfigWithWorkflows(workflows ...config.CFWorkflowBinding) *config.CloudflareConfig {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.Workflows = workflows

	return cfBlock
}

func TestReconcileWorkflows_NothingDeclared(t *testing.T) {
	prov := newOfflineCFTestProvider()
	ctx := context.Background()

	for _, cfBlock := range []*config.CloudflareConfig{nil, new(config.CloudflareConfig), cfConfigWithWorkflows()} {
		err := prov.reconcileWorkflows(ctx, "app", cfBlock)
		if err != nil {
			t.Fatalf("reconcileWorkflows: %v", err)
		}
	}

	if prov.provisioned != nil {
		t.Error("nothing declared: provisioned must stay untouched")
	}
}

func TestReconcileWorkflows_PutsAndRecords(t *testing.T) {
	var (
		bodiesMu sync.Mutex
		bodies   = map[string]map[string]string{}
	)

	api := newFakeCFAPI(t)
	api.on(http.MethodPut, "", func(writer http.ResponseWriter, req *http.Request) {
		var body map[string]string

		decodeFakeCFBody(t, req, &body)
		bodiesMu.Lock()
		bodies[req.URL.Path] = body
		bodiesMu.Unlock()
		writeFakeCFResult(t, writer, map[string]any{})
	})

	prov := api.provider()

	cfBlock := cfConfigWithWorkflows(
		config.CFWorkflowBinding{Name: "ingest", Binding: "INGEST", ClassName: "Ingest", ScriptName: ""},
		config.CFWorkflowBinding{Name: "mail", Binding: "MAIL", ClassName: "Mailer", ScriptName: " mailer-worker "},
	)

	err := prov.reconcileWorkflows(context.Background(), "app-production", cfBlock)
	if err != nil {
		t.Fatalf("reconcileWorkflows: %v", err)
	}

	ingest := bodies["/accounts/acc123/workflows/ingest"]
	if ingest["class_name"] != "Ingest" || ingest["script_name"] != "app-production" {
		t.Errorf("ingest body = %v, want the current worker as script", ingest)
	}

	if mail := bodies["/accounts/acc123/workflows/mail"]; mail["script_name"] != "mailer-worker" {
		t.Errorf("mail body = %v, want the trimmed explicit script", mail)
	}

	if id, ok := prov.provisioned.get("workflow", "mail"); !ok || id != "mail" {
		t.Errorf("workflow not recorded: (%q, %v)", id, ok)
	}
}

func TestReconcileWorkflows_PutFailure(t *testing.T) {
	api := newFakeCFAPI(t) // every request 404s.

	cfBlock := cfConfigWithWorkflows(config.CFWorkflowBinding{Name: "ingest", Binding: "", ClassName: "Ingest", ScriptName: ""})

	err := api.provider().reconcileWorkflows(context.Background(), "app", cfBlock)
	if err == nil || !strings.Contains(err.Error(), `reconcile workflow "ingest" (class=Ingest script=app)`) {
		t.Fatalf("got %v, want wrapped PUT failure", err)
	}
}

func TestDeleteWorkflow(t *testing.T) {
	api := newFakeCFAPI(t)
	api.on(http.MethodDelete, "/workflows/ingest", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, map[string]any{})
	})

	prov := api.provider()

	err := prov.deleteWorkflow(context.Background(), "ingest")
	if err != nil {
		t.Fatalf("deleteWorkflow: %v", err)
	}

	err = prov.deleteWorkflow(context.Background(), "missing")
	if !isCFNotFound(err) || !strings.Contains(err.Error(), `delete workflow "missing"`) {
		t.Fatalf("got %v, want a wrapped 404 that isCFNotFound still sees", err)
	}
}
