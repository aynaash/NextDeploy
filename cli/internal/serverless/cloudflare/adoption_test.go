package cloudflare

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
)

func TestIsUnmanaged(t *testing.T) {
	declared := map[string]struct{}{"shop-db": {}}

	cases := []struct {
		name string
		want bool
		why  string
	}{
		{"shop-db", false, "declared → managed"},
		{"shop-db-old", true, "matches prefix, not declared → looks like a rename leftover"},
		{"shop", true, "bare app name matches the convention"},
		{"other-db", false, "different app on the same account → not our business"},
		{"shopify-db", false, "prefix must be followed by a hyphen, not just any suffix"},
		{"SHOP-CACHE", true, "match is case-insensitive"},
		{"", false, "empty name is never reported"},
	}
	for _, c := range cases {
		if got := isUnmanaged(c.name, "shop", declared); got != c.want {
			t.Errorf("isUnmanaged(%q) = %v, want %v (%s)", c.name, got, c.want, c.why)
		}
	}
}

func TestUnmanagedScanPrefix_EmptyAppDisablesScan(t *testing.T) {
	if got := unmanagedScanPrefix("  "); got != "" {
		t.Errorf("blank app name should disable the scan, got %q", got)
	}

	if got := unmanagedScanPrefix("  Shop "); got != "shop" {
		t.Errorf("prefix = %q, want shop", got)
	}
}

func TestUnmanagedWarnings(t *testing.T) {
	if got := unmanagedWarnings(nil); got != nil {
		t.Errorf("no findings should produce no warnings, got %v", got)
	}

	lines := unmanagedWarnings([]UnmanagedResource{
		{Kind: "d1", Name: "shop-db-old"},
		{Kind: "kv", Name: "shop-cache-v1"},
	})

	joined := strings.Join(lines, "\n")
	for _, want := range []string{"shop-db-old", "shop-cache-v1", "will NOT rename", "orphaned"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warning text missing %q:\n%s", want, joined)
		}
	}
}

// newAdoptionTestConsumer returns a queue consumer with only Queue set.
func newAdoptionTestConsumer(queue string) config.CFQueueConsumer {
	var consumer config.CFQueueConsumer

	consumer.Queue = queue

	return consumer
}

func TestQueueConsumerWarnings(t *testing.T) {
	res := new(config.CFResources)
	res.Queues = []config.CFQueueResource{{Name: "jobs", Binding: "", DeliveryDelay: 0, Shared: false}}

	bindings := new(config.CFBindings)
	bindings.Queues = &config.CFQueueBindings{
		Producers: nil,
		Consumers: []config.CFQueueConsumer{
			newAdoptionTestConsumer("jobs"),    // declared → no warning.
			newAdoptionTestConsumer("unknown"), // not declared → warning.
			newAdoptionTestConsumer(""),        // ignored.
		},
	}

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Resources = res
	cfCfg.Bindings = bindings

	got := queueConsumerWarnings(cfCfg)
	if len(got) != 1 {
		t.Fatalf("want 1 warning, got %d: %v", len(got), got)
	}

	if !strings.Contains(got[0], "unknown") {
		t.Errorf("warning should name the undeclared queue: %q", got[0])
	}
}

func TestQueueConsumerWarnings_NilSafe(t *testing.T) {
	if got := queueConsumerWarnings(nil); got != nil {
		t.Errorf("nil config should yield no warnings, got %v", got)
	}

	if got := queueConsumerWarnings(new(config.CloudflareConfig)); got != nil {
		t.Errorf("empty config should yield no warnings, got %v", got)
	}
}

func TestScanUnmanaged_ReportsUndeclaredSorted(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		list(http.MethodGet, planFlowD1Suffix, []map[string]any{
			{"uuid": "1", "name": "shop-db"},
			{"uuid": "2", "name": "shop-db-old"},
			{"uuid": "3", "name": "other-db"},
		}).
		list(http.MethodGet, planFlowKVSuffix, []map[string]any{
			{"id": "k2", "title": "shop-sessions"},
			{"id": "k1", "title": "shop-cache"},
		}).
		list(http.MethodGet, planFlowQueueSuffix, []map[string]any{{"queue_id": "q1", "queue_name": "shop"}})

	res := new(config.CFResources)
	res.D1 = []config.CFD1Resource{{Name: "shop-db"}}

	got, err := newPlanFakeProvider(t, api).scanUnmanaged(t.Context(), newPlanTestConfig("Shop", res))
	if err != nil {
		t.Fatalf("scanUnmanaged: %v", err)
	}

	want := []UnmanagedResource{
		{Kind: "d1", Name: "shop-db-old"},
		{Kind: "kv", Name: "shop-cache"},
		{Kind: "kv", Name: "shop-sessions"},
		{Kind: "queue", Name: "shop"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestScanUnmanaged_ErrorsAreJoinedAndNotFoundIgnored(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, planFlowD1Suffix, http.StatusNotFound).
		fail(http.MethodGet, planFlowKVSuffix, http.StatusForbidden).
		list(http.MethodGet, planFlowQueueSuffix, []map[string]any{{"queue_id": "q1", "queue_name": "shop-jobs"}})

	got, err := newPlanFakeProvider(t, api).scanUnmanaged(t.Context(), newPlanTestConfig("shop", nil))
	if err == nil || !strings.Contains(err.Error(), "list kv") {
		t.Fatalf("want a list kv error, got %v", err)
	}

	if strings.Contains(err.Error(), "list d1") {
		t.Errorf("a 404 from d1 must be ignored, got %v", err)
	}

	if !reflect.DeepEqual(got, []UnmanagedResource{{Kind: "queue", Name: "shop-jobs"}}) {
		t.Errorf("partial results lost: %+v", got)
	}
}

func TestScanUnmanaged_BlankAppSkipsScan(t *testing.T) {
	t.Parallel()

	// No routes: any API call would fail the test.
	got, err := newPlanFakeProvider(t, newPlanFakeCFAPI(t)).scanUnmanaged(t.Context(), newPlanTestConfig(" ", nil))
	if err != nil || got != nil {
		t.Fatalf("got %v, %v; want nil, nil", got, err)
	}
}

func TestAppendAdvisories_ScanFailureBecomesWarning(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, planFlowD1Suffix, http.StatusInternalServerError).
		list(http.MethodGet, planFlowKVSuffix, []any{}).
		list(http.MethodGet, planFlowQueueSuffix, []any{})

	out := &PlanResult{Items: nil, Warnings: nil}
	newPlanFakeProvider(t, api).appendAdvisories(t.Context(), newPlanTestConfig("shop", nil), out)

	if len(out.Warnings) != 1 || !strings.HasPrefix(out.Warnings[0], "could not check for orphaned resources: list d1") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

func TestCompareUnmanagedResources(t *testing.T) {
	t.Parallel()

	cases := []struct {
		left, right UnmanagedResource
		want        int
	}{
		{UnmanagedResource{Kind: "d1", Name: "z"}, UnmanagedResource{Kind: "kv", Name: "a"}, -1},
		{UnmanagedResource{Kind: "kv", Name: "b"}, UnmanagedResource{Kind: "kv", Name: "a"}, 1},
		{UnmanagedResource{Kind: "kv", Name: "a"}, UnmanagedResource{Kind: "kv", Name: "a"}, 0},
	}
	for _, tc := range cases {
		if got := compareUnmanagedResources(tc.left, tc.right); got != tc.want {
			t.Errorf("compare(%v, %v) = %d, want %d", tc.left, tc.right, got, tc.want)
		}
	}
}

func TestIgnoreNotFound(t *testing.T) {
	t.Parallel()

	errOther := errors.New("boom")

	if err := ignoreNotFound(nil); err != nil {
		t.Errorf("nil: got %v", err)
	}

	if err := ignoreNotFound(errOther); !errors.Is(err, errOther) {
		t.Errorf("other error must pass through, got %v", err)
	}

	if err := ignoreNotFound(&cloudflare.Error{StatusCode: http.StatusNotFound}); err != nil {
		t.Errorf("404 must be ignored, got %v", err)
	}
}
