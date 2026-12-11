package cloudflare

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6/dns"
)

func planTestResult(actions ...PlanAction) PlanResult {
	result := PlanResult{Items: nil, Warnings: nil}
	for _, action := range actions {
		result.Items = append(result.Items, PlanItem{Kind: "kv", Name: "x", Action: action, Detail: ""})
	}

	return result
}

func TestPlanResult_HasDrift(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		result PlanResult
		want   bool
	}{
		{"empty", planTestResult(), false},
		{"all noop", planTestResult(PlanNoOp, PlanNoOp), false},
		{"one create", planTestResult(PlanCreate), false},
		{"one drift", planTestResult(PlanNoOp, PlanImmutableDrift), true},
		{"only drift", planTestResult(PlanImmutableDrift), true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := testCase.result.HasDrift(); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestPlanZoneSettings_Validation(t *testing.T) {
	t.Parallel()

	provider := new(CloudflareProvider)

	_, err := provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "", MinTTL: 0})
	if err == nil {
		t.Fatal("expected error for empty zone")
	}

	_, err = provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "example.com", MinTTL: 1})
	if err == nil {
		t.Fatal("expected error for min_ttl=1")
	}

	item, err := provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "example.com", MinTTL: 0})
	if err != nil {
		t.Fatalf("unexpected error for min_ttl=0: %v", err)
	}

	if item.Action != PlanNoOp {
		t.Fatalf("got action %q, want %q", item.Action, PlanNoOp)
	}
}

// dnsRecordMatches is the no-op gate in ensureDNSRecord; if this lies, every
// deploy will issue redundant Edit calls (and worse, racy concurrent edits
// could clobber each other).
func TestDNSRecordMatches(t *testing.T) {
	t.Parallel()

	live := dns.RecordResponse{Content: "10.0.0.1", TTL: 300, Proxied: true}

	cases := []struct {
		name    string
		content string
		ttl     int
		proxied bool
		want    bool
	}{
		{"identical", "10.0.0.1", 300, true, true},
		{"content differs", "10.0.0.2", 300, true, false},
		{"ttl differs", "10.0.0.1", 60, true, false},
		{"proxied differs", "10.0.0.1", 300, false, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			want := dnsRecordValue{
				recType: "A", content: testCase.content, ttl: testCase.ttl, proxied: testCase.proxied,
				priority: 0, srv: dnsSRVValue{priority: 0, weight: 0, port: 0, target: ""},
			}
			if got := dnsRecordMatches(&live, &want); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}
