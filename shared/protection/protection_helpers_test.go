package protection

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBuildRateLimit(t *testing.T) {
	tests := []struct {
		name    string
		spec    *RateLimit
		want    *RateLimitRT
		wantErr error
	}{
		{name: "nil spec", spec: nil, want: nil, wantErr: nil},
		{
			name: "defaults",
			spec: newRateLimit(),
			want: &RateLimitRT{
				KVBinding: DefaultKVBinding, Binding: "", RequestsPerMinute: DefaultRequestsPerM, Paths: []string{"/*"},
			},
			wantErr: nil,
		},
		{
			name:    "native binding leaves kv blank",
			spec:    &RateLimit{KVBinding: "", Binding: "RL", RequestsPerMinute: 10, Paths: []string{"/api/*", ""}},
			want:    &RateLimitRT{KVBinding: "", Binding: "RL", RequestsPerMinute: 10, Paths: []string{"/api/*"}},
			wantErr: nil,
		},
		{
			name: "native binding keeps explicit kv",
			spec: &RateLimit{KVBinding: "KV", Binding: "RL", RequestsPerMinute: 0, Paths: nil},
			want: &RateLimitRT{
				KVBinding: "KV", Binding: "RL", RequestsPerMinute: DefaultRequestsPerM, Paths: []string{"/*"},
			},
			wantErr: nil,
		},
		{
			name:    "negative rpm",
			spec:    &RateLimit{KVBinding: "", Binding: "", RequestsPerMinute: -5, Paths: nil},
			want:    nil,
			wantErr: errNegativeRPM,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := buildRateLimit(testCase.spec)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("buildRateLimit() = %+v, want %+v", got, testCase.want)
			}
		})
	}
}

func TestBuildAuth_Nil(t *testing.T) {
	if got := buildAuth(nil); got != nil {
		t.Errorf("buildAuth(nil) = %+v, want nil", got)
	}
}

func TestHasRules(t *testing.T) {
	blankAllow := newConfig()
	blankAllow.Allow = []string{""}

	withDeny := newConfig()
	withDeny.Deny = []string{"1.1.1.1"}

	withRate := newConfig()
	withRate.RateLimit = newRateLimit()

	tests := []struct {
		name string
		cfg  *Config
		want bool
	}{
		{name: "none", cfg: newConfig(), want: false},
		{name: "blank allow only", cfg: blankAllow, want: false},
		{name: "deny", cfg: withDeny, want: true},
		{name: "rate limit", cfg: withRate, want: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := hasRules(testCase.cfg); got != testCase.want {
				t.Errorf("hasRules() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestBuildRuntime_TrustForwardedForEmittedOnlyWhenSet(t *testing.T) {
	cfg := newConfig()
	cfg.Deny = []string{"1.1.1.1"}

	if strings.Contains(string(mustJSON(t, cfg)), "trustForwardedFor") {
		t.Error("trustForwardedFor must be omitted when false")
	}

	cfg.TrustForwardedFor = true

	if !strings.Contains(string(mustJSON(t, cfg)), `"trustForwardedFor": true`) {
		t.Error("trustForwardedFor must be emitted when true")
	}
}

func TestAlwaysPublicPaths_FreshSlice(t *testing.T) {
	first := alwaysPublicPaths()
	first[0] = "mutated"

	if alwaysPublicPaths()[0] != "/_next/*" {
		t.Error("alwaysPublicPaths must return a fresh slice each call")
	}
}
