package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const dispatchNSTestPath = "/accounts/acc123/workers/dispatch/namespaces"

func dispatchNSDecl(name string) config.CFDispatchNamespaceResource {
	decl := new(config.CFDispatchNamespaceResource)
	decl.Name = name

	return *decl
}

func TestFindDispatchNamespace(t *testing.T) {
	stub := newCFRouteStub(t).
		on(http.MethodGet, dispatchNSTestPath+"/live", 0, `{"namespace_name":"live"}`).
		on(http.MethodGet, dispatchNSTestPath+"/broken", http.StatusInternalServerError, "")
	provider := newCFRouteStubProvider(t, stub)

	got, err := provider.findDispatchNamespace(t.Context(), "live")
	if err != nil || got != "live" {
		t.Errorf("live = %q, %v", got, err)
	}

	got, err = provider.findDispatchNamespace(t.Context(), "missing")
	if err != nil || got != "" {
		t.Errorf("missing = %q, %v; want empty, nil", got, err)
	}

	_, err = provider.findDispatchNamespace(t.Context(), "broken")
	if err == nil || !strings.Contains(err.Error(), `get dispatch namespace "broken"`) {
		t.Errorf("broken = %v, want wrapped error", err)
	}
}

func TestPlanDispatchNamespace(t *testing.T) {
	stub := newCFRouteStub(t).
		on(http.MethodGet, dispatchNSTestPath+"/live", 0, `{}`).
		on(http.MethodGet, dispatchNSTestPath+"/broken", http.StatusInternalServerError, "")
	provider := newCFRouteStubProvider(t, stub)

	cases := []struct {
		name       string
		nsName     string
		wantAction PlanAction
		wantErr    string
	}{
		{name: "blank name", nsName: "  ", wantAction: "", wantErr: "dispatch_namespace: name is required"},
		{name: "existing is a no-op", nsName: "live", wantAction: PlanNoOp, wantErr: ""},
		{name: "missing is created", nsName: "new", wantAction: PlanCreate, wantErr: ""},
		{name: "lookup failure", nsName: "broken", wantAction: "", wantErr: `plan dispatch_namespace "broken"`},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			item, err := provider.planDispatchNamespace(t.Context(), dispatchNSDecl(testCase.nsName))
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if item.Kind != dispatchNSKind || item.Name != testCase.nsName || item.Action != testCase.wantAction {
				t.Errorf("item = %+v", item)
			}
		})
	}
}

func TestEnsureDispatchNamespace(t *testing.T) {
	cases := []struct {
		name       string
		nsName     string
		setup      func(stub *cfRouteStub)
		wantErr    string
		wantCreate int
	}{
		{name: "blank name", nsName: "", setup: func(*cfRouteStub) {}, wantErr: "name is required", wantCreate: 0},
		{
			name: "existing is reused", nsName: "live",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dispatchNSTestPath+"/live", 0, `{}`)
			},
			wantErr: "", wantCreate: 0,
		},
		{
			name: "missing is created", nsName: "new",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodPost, dispatchNSTestPath, 0, `{"namespace_name":"new"}`)
			},
			wantErr: "", wantCreate: 1,
		},
		{
			name: "lookup failure", nsName: "broken",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dispatchNSTestPath+"/broken", http.StatusInternalServerError, "")
			},
			wantErr: `get dispatch_namespace "broken"`, wantCreate: 0,
		},
		{
			name: "create failure", nsName: "new",
			setup:   func(*cfRouteStub) {},
			wantErr: `create dispatch_namespace "new"`, wantCreate: 1,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			testCase.setup(stub)

			provider := newCFRouteStubProvider(t, stub)

			got, err := provider.ensureDispatchNamespace(t.Context(), dispatchNSDecl(testCase.nsName))
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
				}
			} else if err != nil || got != testCase.nsName {
				t.Fatalf("got %q, %v; want %q", got, err, testCase.nsName)
			}

			if creates := stub.calls(http.MethodPost, dispatchNSTestPath); creates != testCase.wantCreate {
				t.Errorf("creates = %d, want %d", creates, testCase.wantCreate)
			}
		})
	}
}

func TestEnsureDispatchNamespace_CreateBody(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodPost, dispatchNSTestPath, 0, `{}`)
	provider := newCFRouteStubProvider(t, stub)

	_, err := provider.ensureDispatchNamespace(t.Context(), dispatchNSDecl("tenants"))
	if err != nil {
		t.Fatalf("ensureDispatchNamespace: %v", err)
	}

	if body := strings.TrimSpace(stub.lastBody(http.MethodPost, dispatchNSTestPath)); body != `{"name":"tenants"}` {
		t.Errorf("create body = %s", body)
	}
}

func TestDeleteDispatchNamespace(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodDelete, dispatchNSTestPath+"/old", 0, `{}`)
	provider := newCFRouteStubProvider(t, stub)

	err := provider.deleteDispatchNamespace(t.Context(), "old")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}

	err = provider.deleteDispatchNamespace(t.Context(), "gone")
	if !isCFNotFound(err) || !strings.Contains(err.Error(), `delete dispatch namespace "gone"`) {
		t.Errorf("want wrapped 404, got %v", err)
	}
}

func TestDispatchNamespace_BlankNameSentinel(t *testing.T) {
	provider := newCFRouteStubProvider(t, newCFRouteStub(t))

	_, err := provider.ensureDispatchNamespace(t.Context(), dispatchNSDecl(" "))
	if !errors.Is(err, errDispatchNSNameRequired) {
		t.Errorf("ensure: want errDispatchNSNameRequired, got %v", err)
	}

	_, err = provider.planDispatchNamespace(t.Context(), dispatchNSDecl(""))
	if !errors.Is(err, errDispatchNSNameRequired) {
		t.Errorf("plan: want errDispatchNSNameRequired, got %v", err)
	}
}
