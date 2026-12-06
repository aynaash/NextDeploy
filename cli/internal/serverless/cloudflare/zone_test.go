package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func zoneSettings(zone string, minTTL int) config.CFZoneSettings {
	return config.CFZoneSettings{Zone: zone, MinTTL: minTTL}
}

func TestEnsureZoneSettings_Validation(t *testing.T) {
	cases := []struct {
		name     string
		settings config.CFZoneSettings
		wantErr  error
	}{
		{name: "zone required", settings: zoneSettings("", 300), wantErr: errZoneSettingsZoneRequired},
		{name: "no min ttl is a no-op", settings: zoneSettings("example.com", 0), wantErr: nil},
		{name: "negative min ttl is a no-op", settings: zoneSettings("example.com", -1), wantErr: nil},
		{name: "auto ttl is not a floor", settings: zoneSettings("example.com", 1), wantErr: errZoneSettingsAutoMinTTL},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			provider := newCFRouteStubProvider(t, stub)

			err := provider.ensureZoneSettings(t.Context(), testCase.settings)
			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want %v", err, testCase.wantErr)
			}

			if stub.calls(http.MethodGet, "/") != 0 {
				t.Error("validation path made API calls")
			}
		})
	}
}

const zoneTestRecords = `[` +
	`{"id":"a1","name":"example.com","type":"A","content":"1.2.3.4","ttl":3600,"proxied":false},` +
	`{"id":"auto","name":"auto.example.com","type":"A","content":"1.2.3.4","ttl":1,"proxied":false},` +
	`{"id":"low","name":"low.example.com","type":"A","content":"1.2.3.4","ttl":60,"proxied":false},` +
	`{"id":"srv","name":"_sip._tcp.example.com","type":"SRV","content":"5 5060 sip.example.com","ttl":3600},` +
	`{"id":"mx","name":"example.com","type":"MX","content":"mail.example.com","ttl":3600,"priority":20}` +
	`]`

func TestEnsureZoneSettings_LowersOnlyHighTTLRecords(t *testing.T) {
	stub := newCFRouteStub(t).
		on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
		on(http.MethodGet, dnsTestRecordsPath, 0, zoneTestRecords).
		on(http.MethodPatch, dnsTestRecordsPath+"/a1", 0, `{"id":"a1"}`).
		on(http.MethodPatch, dnsTestRecordsPath+"/mx", 0, `{"id":"mx"}`)
	provider := newCFRouteStubProvider(t, stub)

	err := provider.ensureZoneSettings(t.Context(), zoneSettings("example.com", 300))
	if err != nil {
		t.Fatalf("ensureZoneSettings: %v", err)
	}

	if got := stub.calls(http.MethodPatch, dnsTestRecordsPath); got != 2 {
		t.Errorf("edits = %d, want 2 (A + MX only)", got)
	}

	mxBody := stub.lastBody(http.MethodPatch, dnsTestRecordsPath+"/mx")
	if !strings.Contains(mxBody, `"priority":20`) || !strings.Contains(mxBody, `"ttl":300`) {
		t.Errorf("MX edit must keep priority 20 and set ttl 300, got %s", mxBody)
	}
}

func TestEnsureZoneSettings_Errors(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(stub *cfRouteStub)
		wantErr string
	}{
		{
			name:    "zone lookup fails",
			setup:   func(*cfRouteStub) {},
			wantErr: `zone_settings "example.com": resolve zone`,
		},
		{
			name: "record list fails",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult)
			},
			wantErr: `zone_settings "example.com": list records`,
		},
		{
			name: "edit fails",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, zoneTestRecords).
					on(http.MethodPatch, dnsTestRecordsPath+"/a1", http.StatusInternalServerError, "")
			},
			wantErr: `zone_settings "example.com": lower TTL for A example.com`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			testCase.setup(stub)

			provider := newCFRouteStubProvider(t, stub)

			err := provider.ensureZoneSettings(t.Context(), zoneSettings("example.com", 300))
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Errorf("err = %v, want containing %q", err, testCase.wantErr)
			}
		})
	}
}
