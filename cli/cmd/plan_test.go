package cmd

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
)

func TestFilterPlanByModules(t *testing.T) {
	full := &serverless.PlanResult{
		Items: []serverless.PlanItem{
			{Kind: "d1", Name: "app-db", Action: serverless.PlanCreate, Detail: ""},
			{Kind: "kv", Name: "rate-limit", Action: serverless.PlanNoOp, Detail: ""},
			{Kind: "hyperdrive", Name: "db", Action: serverless.PlanCreate, Detail: ""},
			{Kind: "queue", Name: "q1", Action: serverless.PlanNoOp, Detail: ""},
			{Kind: "vectorize", Name: "v1", Action: serverless.PlanCreate, Detail: ""},
			{Kind: "ai_gateway", Name: "g1", Action: serverless.PlanNoOp, Detail: ""},
			{Kind: "dns", Name: "A/api.example.com", Action: serverless.PlanUpdate, Detail: ""},
		},
		Warnings: nil,
	}

	cases := []struct {
		name      string
		only      string
		wantCount int
		wantKinds []string
		wantErr   bool
	}{
		{"empty passes through", "", 7, nil, false},
		{"dataplane only", "dataplane", 6, []string{"d1", "kv", "hyperdrive", "queue", "vectorize", "ai_gateway"}, false},
		{"edge only", "edge", 1, []string{"dns"}, false},
		{"both modules", "dataplane,edge", 7, nil, false},
		{"whitespace + case", " Dataplane , EDGE ", 7, nil, false},
		{"unknown module", "frontend", 0, nil, true},
		{"one valid one invalid", "dataplane,frontend", 0, nil, true},
	}
	for _, tcase := range cases {
		t.Run(tcase.name, func(t *testing.T) {
			got, err := filterPlanByModules(full, tcase.only)
			if tcase.wantErr {
				if err == nil {
					t.Fatal("want error, got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(got.Items) != tcase.wantCount {
				t.Errorf("got %d items, want %d", len(got.Items), tcase.wantCount)
			}

			if tcase.wantKinds != nil {
				for i, want := range tcase.wantKinds {
					if got.Items[i].Kind != want {
						t.Errorf("item %d: got kind %q, want %q", i, got.Items[i].Kind, want)
					}
				}
			}
		})
	}
}

// TestPlanKindModule_AllPlanKindsCovered guards against adding a new resource
// kind to Plan() but forgetting to register it in planKindModule — without this
// guard, `--only dataplane` would silently drop the new resource.
func TestPlanKindModule_AllPlanKindsCovered(t *testing.T) {
	knownKinds := []string{"d1", "kv", "hyperdrive", "queue", "vectorize", "ai_gateway", "dns"}
	for _, kind := range knownKinds {
		if planKindModule(kind) == "" {
			t.Errorf("kind %q is emitted by Plan() but missing from planKindModule — --only would silently drop it", kind)
		}
	}
}
