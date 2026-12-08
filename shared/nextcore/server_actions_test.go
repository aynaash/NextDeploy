package nextcore

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The bytes package's parse, which Next applies to serverActions.bodySizeLimit
// (bytes@3.1.2, compiled into next/dist/compiled/bytes): 1024-based units,
// any case, optional spaces; a unitless string is its leading integer.
func TestParseByteSize_MatchesNextBytesParse(t *testing.T) {
	t.Parallel()

	const mib = 1024 * 1024

	cases := []struct {
		raw  any
		want int64
	}{
		{"1 MB", mib},
		{"5mb", 5 * mib},
		{"5MB", 5 * mib},
		{"500kb", 500 * 1024},
		{"1.5mb", mib + mib/2},
		{"2gb", 2 * 1024 * mib},
		{"1tb", 1024 * 1024 * mib},
		{"1pb", 1024 * 1024 * 1024 * mib},
		{"2048", 2048},
		{" 42 bytes", 42},
		{"10b", 10},
		{float64(3000), 3000},
		{float64(1500.9), 1500},
		{json.Number("4096"), 4096},
		{json.Number("x"), 0},
		{4096, 4096},
		{"lots", 0},
		{"", 0},
		{"0", 0},
		{"-5mb", 0},
		{float64(0.5), 0},
		{true, 0},
		{nil, 0},
	}
	for _, tc := range cases {
		if got := parseByteSize(tc.raw); got != tc.want {
			t.Errorf("parseByteSize(%#v) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestParseExperimentalConfig_ServerActionsObject(t *testing.T) {
	t.Parallel()

	exp := parseExperimentalConfig(map[string]any{
		"serverActions": map[string]any{
			"bodySizeLimit":  "5mb",
			"allowedOrigins": []any{"my-proxy.com", "*.my-proxy.com", 7},
		},
	})
	want := &ServerActionsConfig{BodySizeLimit: 5 * 1024 * 1024, AllowedOrigins: []string{"my-proxy.com", "*.my-proxy.com"}}

	if exp == nil || !reflect.DeepEqual(exp.ServerActionsOptions, want) {
		t.Fatalf("serverActions object not projected: %+v", exp)
	}

	for _, raw := range []any{nil, true, map[string]any{}, map[string]any{"bodySizeLimit": "nope"}} {
		got := parseExperimentalConfig(map[string]any{"serverActions": raw})
		if got.ServerActionsOptions != nil {
			t.Errorf("serverActions %#v: want no options, got %+v", raw, got.ServerActionsOptions)
		}
	}
}

// NextDeploy's own frontend sets experimental.serverActions.bodySizeLimit
// "5mb"; that must reach the payload the compiler reads.
func TestApplyNextConfigProjection_ServerActions(t *testing.T) {
	t.Parallel()

	config, err := parseConfigObject(map[string]any{
		"experimental": map[string]any{"serverActions": map[string]any{"bodySizeLimit": "5mb"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	var metadata NextCorePayload

	applyNextConfigProjection(&metadata, config)

	if metadata.ServerActions == nil || metadata.ServerActions.BodySizeLimit != 5*1024*1024 {
		t.Fatalf("serverActions not projected: %+v", metadata.ServerActions)
	}

	var (
		bare       NextCorePayload
		bareConfig NextConfig
	)

	applyNextConfigProjection(&bare, &bareConfig)

	if bare.ServerActions != nil {
		t.Errorf("no experimental config must leave serverActions nil: %+v", bare.ServerActions)
	}
}
