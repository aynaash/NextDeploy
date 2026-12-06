package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6/vectorize"
)

const (
	vectorizeTestIndexesSuffix   = "/vectorize/v2/indexes"
	vectorizeTestMetaNewSuffix   = "/vectorize/v2/indexes/memory/metadata_index/create"
	vectorizeTestLiveIndexDims   = 768
	vectorizeTestLiveIndexMetric = "cosine"
)

func vectorizeTestLiveIndex() map[string]any {
	return map[string]any{
		"name":   "memory",
		"config": map[string]any{"dimensions": vectorizeTestLiveIndexDims, "metric": vectorizeTestLiveIndexMetric},
	}
}

func TestNormalizeVectorizeMetric_Accepted(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want vectorize.IndexDimensionConfigurationMetric
	}{
		{"cosine", vectorize.IndexDimensionConfigurationMetricCosine},
		{"COSINE", vectorize.IndexDimensionConfigurationMetricCosine},
		{" cosine ", vectorize.IndexDimensionConfigurationMetricCosine},
		{"euclidean", vectorize.IndexDimensionConfigurationMetricEuclidean},
		{"dot-product", vectorize.IndexDimensionConfigurationMetricDOTProduct},
		{"dot_product", vectorize.IndexDimensionConfigurationMetricDOTProduct},
		{"dotproduct", vectorize.IndexDimensionConfigurationMetricDOTProduct},
	}
	for _, testCase := range cases {
		t.Run(testCase.in, func(t *testing.T) {
			t.Parallel()

			got, err := normalizeVectorizeMetric(testCase.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestNormalizeVectorizeMetric_Rejected(t *testing.T) {
	t.Parallel()

	cases := []string{"", "manhattan", "l2", "cosin"}
	for _, metric := range cases {
		t.Run(metric, func(t *testing.T) {
			t.Parallel()

			_, err := normalizeVectorizeMetric(metric)
			if !errors.Is(err, errUnknownVectorizeMetric) {
				t.Fatalf("want errUnknownVectorizeMetric for %q, got %v", metric, err)
			}

			want := `unknown metric "` + metric + `" (want cosine|euclidean|dot-product)`
			if err.Error() != want {
				t.Errorf("error text = %q, want %q", err.Error(), want)
			}
		})
	}
}

func TestCheckVectorizeImmutableSettings_MessageText(t *testing.T) {
	t.Parallel()

	live := &vectorize.IndexDimensionConfiguration{Dimensions: 768, Metric: "cosine"}

	err := checkVectorizeImmutableSettings("memory", 768, "cosine", live)
	if err != nil {
		t.Fatalf("matching settings: %v", err)
	}

	cases := []struct {
		name   string
		dims   int
		metric vectorize.IndexDimensionConfigurationMetric
		want   string
	}{
		{
			name: "dimensions", dims: 1024, metric: "cosine",
			want: `vectorize "memory" drift: declared dimensions=1024, existing=768. Vectorize dimensions are ` +
				"immutable; manually delete the index if you really want to recreate (this destroys all embeddings)",
		},
		{
			name: "metric", dims: 768, metric: "euclidean",
			want: `vectorize "memory" drift: declared metric="euclidean", existing="cosine". Vectorize metric is immutable`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			driftErr := checkVectorizeImmutableSettings("memory", testCase.dims, testCase.metric, live)
			if !errors.Is(driftErr, errVectorizeImmutableDrift) {
				t.Fatalf("want errVectorizeImmutableDrift, got %v", driftErr)
			}

			if driftErr.Error() != testCase.want {
				t.Errorf("error text changed:\n got %q\nwant %q", driftErr.Error(), testCase.want)
			}
		})
	}
}

func TestEnsureVectorizeIndex_Validation(t *testing.T) {
	t.Parallel()

	// No Cloudflare client: validation must fail before any API call.
	provider := new(CloudflareProvider)

	cases := []struct {
		name string
		decl *config.CFVectorizeResource
		want error
		text string
	}{
		{"missing name", newPlanTestVectorizeNamed("", 8), errVectorizeNameRequired, ""},
		{"zero dims", newPlanTestVectorize(0, "cosine"), errVectorizeDimsNotPositive, `vectorize "memory": dimensions must be > 0`},
		{"bad metric", newPlanTestVectorize(8, "l1"), errUnknownVectorizeMetric, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := provider.ensureVectorizeIndex(t.Context(), *testCase.decl)
			if !errors.Is(err, testCase.want) {
				t.Fatalf("want %v, got %v", testCase.want, err)
			}

			if testCase.text != "" && err.Error() != testCase.text {
				t.Errorf("error text = %q, want %q", err.Error(), testCase.text)
			}
		})
	}
}

func TestEnsureVectorizeIndex_AdoptsExistingAndCreatesMetadataIndex(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		object(http.MethodPost, vectorizeTestMetaNewSuffix, map[string]any{"mutationId": "m1"}).
		object(http.MethodGet, planTestMetaSuffix, map[string]any{"metadataIndexes": []any{}}).
		object(http.MethodGet, planTestIndexSuffix, vectorizeTestLiveIndex())

	decl := newPlanTestVectorize(768, "cosine", config.CFVectorizeMetaIndex{PropertyName: "tag", Type: " String "})

	name, err := newPlanFakeProvider(t, api).ensureVectorizeIndex(t.Context(), *decl)
	if err != nil || name != "memory" {
		t.Fatalf("got %q, %v", name, err)
	}

	if !containsRequest(api.requestLog(), "POST", vectorizeTestMetaNewSuffix) {
		t.Errorf("metadata index was not created: %v", api.requestLog())
	}
}

func TestEnsureVectorizeIndex_RefusesDrift(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).object(http.MethodGet, planTestIndexSuffix, vectorizeTestLiveIndex())

	_, err := newPlanFakeProvider(t, api).ensureVectorizeIndex(t.Context(), *newPlanTestVectorize(1536, "cosine"))
	if !errors.Is(err, errVectorizeImmutableDrift) {
		t.Fatalf("want errVectorizeImmutableDrift, got %v", err)
	}
}

func TestEnsureVectorizeIndex_CreatesMissing(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, planTestIndexSuffix, http.StatusNotFound).
		object(http.MethodPost, vectorizeTestIndexesSuffix, vectorizeTestLiveIndex())
	provider := newPlanFakeProvider(t, api)
	provider.provisioned = newResourceMap()

	decl := newPlanTestVectorize(768, "cosine")
	decl.Description = "agent memory"

	name, err := provider.ensureVectorizeIndex(t.Context(), *decl)
	if err != nil || name != "memory" {
		t.Fatalf("got %q, %v", name, err)
	}

	if !provider.provisioned.created["vectorize:memory"] {
		t.Error("created index was not marked as created")
	}
}

func TestEnsureVectorizeIndex_APIErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		api  func(api *planFakeCFAPI)
		want string
	}{
		{
			name: "get fails",
			api:  func(api *planFakeCFAPI) { api.fail(http.MethodGet, planTestIndexSuffix, http.StatusForbidden) },
			want: `vectorize "memory": get: `,
		},
		{
			name: "create fails",
			api: func(api *planFakeCFAPI) {
				api.fail(http.MethodGet, planTestIndexSuffix, http.StatusNotFound)
				api.fail(http.MethodPost, vectorizeTestIndexesSuffix, http.StatusBadRequest)
			},
			want: `vectorize "memory": create: `,
		},
		{
			name: "metadata list fails",
			api: func(api *planFakeCFAPI) {
				api.fail(http.MethodGet, planTestMetaSuffix, http.StatusInternalServerError)
				api.object(http.MethodGet, planTestIndexSuffix, vectorizeTestLiveIndex())
			},
			want: `vectorize "memory" list metadata indexes: `,
		},
		{
			name: "metadata create fails",
			api: func(api *planFakeCFAPI) {
				api.fail(http.MethodPost, vectorizeTestMetaNewSuffix, http.StatusBadRequest)
				api.object(http.MethodGet, planTestMetaSuffix, map[string]any{"metadataIndexes": []any{}})
				api.object(http.MethodGet, planTestIndexSuffix, vectorizeTestLiveIndex())
			},
			want: `vectorize "memory" create metadata index "tag": `,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			api := newPlanFakeCFAPI(t)
			testCase.api(api)

			decl := newPlanTestVectorize(768, "cosine", config.CFVectorizeMetaIndex{PropertyName: "tag", Type: "string"})

			_, err := newPlanFakeProvider(t, api).ensureVectorizeIndex(t.Context(), *decl)
			if err == nil || !strings.HasPrefix(err.Error(), testCase.want) {
				t.Fatalf("got %v, want prefix %q", err, testCase.want)
			}
		})
	}
}

func TestMissingVectorizeMetadataIndexes_EmptyDesiredSkipsAPI(t *testing.T) {
	t.Parallel()

	missing, err := new(CloudflareProvider).missingVectorizeMetadataIndexes(t.Context(), "memory", nil)
	if missing != nil || err != nil {
		t.Fatalf("got %v, %v", missing, err)
	}

	err = new(CloudflareProvider).reconcileVectorizeMetadataIndexes(t.Context(), "memory", nil)
	if err != nil {
		t.Fatalf("reconcile(nil) = %v", err)
	}
}

func containsRequest(requests []string, method, suffix string) bool {
	for _, req := range requests {
		if strings.HasPrefix(req, method+" ") && strings.HasSuffix(req, suffix) {
			return true
		}
	}

	return false
}
