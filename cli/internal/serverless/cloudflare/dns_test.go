package cloudflare

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/dns"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestDNSRecordFQDN(t *testing.T) {
	cases := []struct {
		name string
		zone string
		want string
	}{
		{"@", "example.com", "example.com"},
		{"*", "example.com", "*.example.com"},
		{"api", "example.com", "api.example.com"},
		// Multi-label subdomain not yet qualified — must get the zone appended.
		// The old strings.Contains(".") shortcut wrongly returned it unchanged,
		// breaking lookup idempotency (duplicate records every deploy).
		{"api.staging", "example.com", "api.staging.example.com"},
		{"api.example.com", "example.com", "api.example.com"},
		{"example.com", "example.com", "example.com"},
		{"deep.sub.example.com", "example.com", "deep.sub.example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"@"+tc.zone, func(t *testing.T) {
			if got := dnsRecordFQDN(tc.name, tc.zone); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildDNSRecordBody_Supported(t *testing.T) {
	cases := []string{"A", "AAAA", "CNAME", "TXT"}
	for _, recType := range cases {
		t.Run(recType, func(t *testing.T) {
			newBody, editBody, err := buildDNSRecordBody("api.example.com", recType, "1.2.3.4", 300, false)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if newBody == nil || editBody == nil {
				t.Errorf("expected non-nil bodies, got new=%v edit=%v", newBody, editBody)
			}
		})
	}
}

func TestBuildDNSRecordBody_Unsupported(t *testing.T) {
	_, _, err := buildDNSRecordBody("api.example.com", "NAPTR", "x", 300, false)
	if err == nil {
		t.Fatal("want error for NAPTR, got nil")
	}

	if !strings.Contains(err.Error(), "unsupported DNS record type") {
		t.Errorf("want 'unsupported DNS record type' in error, got %q", err.Error())
	}

	if !errors.Is(err, errDNSUnsupportedRecordType) {
		t.Errorf("error %v does not wrap errDNSUnsupportedRecordType", err)
	}
}

func TestBuildDNSRecordBodyWithPriority_WirePayload(t *testing.T) {
	prio := 5

	cases := []struct {
		name     string
		recType  string
		content  string
		priority *int
		want     []string
	}{
		{
			name: "A proxied", recType: "A", content: "1.2.3.4", priority: nil,
			want: []string{`"type":"A"`, `"content":"1.2.3.4"`, `"proxied":true`, `"ttl":300`},
		},
		{name: "AAAA", recType: "AAAA", content: "::1", priority: nil, want: []string{`"type":"AAAA"`, `"proxied":true`}},
		{name: "CNAME", recType: "CNAME", content: "x.com", priority: nil, want: []string{`"type":"CNAME"`}},
		{name: "TXT", recType: "TXT", content: "v=spf1", priority: nil, want: []string{`"type":"TXT"`}},
		{name: "NS", recType: "NS", content: "ns.com", priority: nil, want: []string{`"type":"NS"`}},
		{name: "MX default priority", recType: "MX", content: "mx.com", priority: nil, want: []string{`"priority":10`}},
		{name: "MX explicit priority", recType: "MX", content: "mx.com", priority: &prio, want: []string{`"priority":5`}},
		{
			name: "CAA", recType: "CAA", content: `0 issue "le.org"`, priority: nil,
			want: []string{`"flags":0`, `"tag":"issue"`, `"value":"le.org"`},
		},
		{
			name: "SRV four fields", recType: "SRV", content: "1 2 3 t.com", priority: nil,
			want: []string{`"priority":1`, `"weight":2`, `"port":3`, `"target":"t.com"`},
		},
		{
			name: "SRV three fields uses declared priority", recType: "SRV", content: "2 3 t.com", priority: &prio,
			want: []string{`"priority":5`, `"weight":2`, `"port":3`},
		},
		{
			name: "SRV three fields no priority", recType: "SRV", content: "2 3 t.com", priority: nil,
			want: []string{`"priority":0`},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			newBody, editBody, err := buildDNSRecordBodyWithPriority("n.example.com", testCase.recType,
				testCase.content, 300, true, testCase.priority)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			newJSON, err := json.Marshal(newBody)
			if err != nil {
				t.Fatalf("marshal new body: %v", err)
			}

			editJSON, err := json.Marshal(editBody)
			if err != nil {
				t.Fatalf("marshal edit body: %v", err)
			}

			if !bytes.Equal(newJSON, editJSON) {
				t.Errorf("new and edit bodies differ:\n%s\n%s", newJSON, editJSON)
			}

			for _, frag := range testCase.want {
				if !strings.Contains(string(newJSON), frag) {
					t.Errorf("body %s missing %s", newJSON, frag)
				}
			}
		})
	}
}

func TestBuildDNSRecordBodyWithPriority_Errors(t *testing.T) {
	cases := []struct {
		name     string
		recType  string
		content  string
		wantErr  error
		wantText string
	}{
		{
			name: "CAA too few parts", recType: "CAA", content: "0 issue", wantErr: errDNSMalformedCAAContent,
			wantText: `CAA record content must be '<flags> <tag> <value>' (got "0 issue")`,
		},
		{
			name: "CAA bad flags", recType: "CAA", content: `x issue "a"`, wantErr: nil,
			wantText: `CAA record invalid flags "x"`,
		},
		{
			name: "SRV wrong field count", recType: "SRV", content: "1 2", wantErr: errDNSMalformedSRVContent,
			wantText: `SRV record content must be '<priority> <weight> <port> <target>' (got "1 2")`,
		},
		{name: "SRV bad priority", recType: "SRV", content: "a 2 3 t", wantErr: nil, wantText: `SRV invalid priority "a"`},
		{name: "SRV bad weight", recType: "SRV", content: "1 b 3 t", wantErr: nil, wantText: `SRV invalid weight "b"`},
		{name: "SRV bad port", recType: "SRV", content: "1 2 c t", wantErr: nil, wantText: `SRV invalid port "c"`},
		{name: "SRV short bad weight", recType: "SRV", content: "b 3 t", wantErr: nil, wantText: `SRV invalid weight "b"`},
		{name: "SRV short bad port", recType: "SRV", content: "2 c t", wantErr: nil, wantText: `SRV invalid port "c"`},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			newBody, editBody, err := buildDNSRecordBodyWithPriority("n", testCase.recType, testCase.content, 1, false, nil)
			if err == nil {
				t.Fatal("expected an error")
			}

			if newBody != nil || editBody != nil {
				t.Errorf("bodies must be nil on error, got %v / %v", newBody, editBody)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Errorf("error %v does not wrap %v", err, testCase.wantErr)
			}

			if !strings.Contains(err.Error(), testCase.wantText) {
				t.Errorf("error %q does not contain %q", err.Error(), testCase.wantText)
			}
		})
	}
}

func dnsDecl(zone, name, recType, content string) config.CFDNSRecord {
	return config.CFDNSRecord{
		Zone: zone, Name: name, Type: recType, Content: content, TTL: 0, Proxied: false, Priority: nil,
	}
}

func TestValidateDNSRecordDecl(t *testing.T) {
	cases := []struct {
		name    string
		decl    config.CFDNSRecord
		wantErr error
	}{
		{name: "ok", decl: dnsDecl("z", "n", "A", "c"), wantErr: nil},
		{name: "no zone", decl: dnsDecl("", "n", "A", "c"), wantErr: errDNSZoneRequired},
		{name: "no name", decl: dnsDecl("z", "", "A", "c"), wantErr: errDNSNameRequired},
		{name: "no type", decl: dnsDecl("z", "n", "", "c"), wantErr: errDNSTypeRequired},
		{name: "no content", decl: dnsDecl("z", "n", "A", ""), wantErr: errDNSContentRequired},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateDNSRecordDecl(&testCase.decl)
			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}

	decl := dnsDecl("z", "www", "A", "")

	err := validateDNSRecordDecl(&decl)
	if err == nil || err.Error() != "dns A/www: content is required" {
		t.Errorf("content error text changed: %v", err)
	}
}

func TestDNSEffectiveTTL(t *testing.T) {
	for ttl, want := range map[int]int{-5: 1, 0: 1, 1: 1, 300: 300} {
		if got := dnsEffectiveTTL(ttl); got != want {
			t.Errorf("dnsEffectiveTTL(%d) = %d, want %d", ttl, got, want)
		}
	}
}

func TestAnyDNSRecordMatches(t *testing.T) {
	noSRV := dnsSRVValue{priority: 0, weight: 0, port: 0, target: ""}
	records := []dns.RecordResponse{
		{Content: "1.1.1.1", TTL: 1, Proxied: false},
		{Content: "2.2.2.2", TTL: 300, Proxied: true},
	}

	cases := []struct {
		want dnsRecordValue
		hit  bool
	}{
		{want: dnsRecordValue{recType: "A", content: "2.2.2.2", ttl: 300, proxied: true, priority: 0, srv: noSRV}, hit: true},
		{want: dnsRecordValue{recType: "A", content: "2.2.2.2", ttl: 300, proxied: false, priority: 0, srv: noSRV}, hit: false},
		{want: dnsRecordValue{recType: "A", content: "1.1.1.1", ttl: 60, proxied: false, priority: 0, srv: noSRV}, hit: false},
		{want: dnsRecordValue{recType: "A", content: "3.3.3.3", ttl: 1, proxied: false, priority: 0, srv: noSRV}, hit: false},
	}

	for _, testCase := range cases {
		if got := anyDNSRecordMatches(records, &testCase.want); got != testCase.hit {
			t.Errorf("anyDNSRecordMatches(%+v) = %v, want %v", testCase.want, got, testCase.hit)
		}
	}

	if anyDNSRecordMatches(nil, &cases[0].want) {
		t.Error("nil records matched")
	}
}

const (
	dnsTestZonesPath   = "/zones"
	dnsTestRecordsPath = "/zones/zone1/dns_records"
	dnsTestZoneResult  = `[{"id":"zone1","name":"example.com"}]`
)

func TestEnsureDNSRecord(t *testing.T) {
	cnameRecord := `[{"id":"rec1","name":"www.example.com","type":"CNAME","content":"old.example.com",` +
		`"ttl":1,"proxied":false}]`
	currentA := `[{"id":"rec2","name":"api.example.com","type":"A","content":"1.2.3.4","ttl":1,"proxied":false},` +
		`{"id":"rec3","name":"api.example.com","type":"TXT","content":"x","ttl":1,"proxied":false}]`
	otherA := `[{"id":"rec4","name":"api.example.com","type":"A","content":"9.9.9.9","ttl":1,"proxied":false}]`

	cases := []struct {
		name       string
		decl       config.CFDNSRecord
		setup      func(stub *cfRouteStub)
		wantErr    string
		wantEdit   int
		wantCreate int
	}{
		{
			name:       "validation runs before any API call",
			decl:       dnsDecl("", "www", "CNAME", "new.example.com"),
			setup:      func(*cfRouteStub) {},
			wantErr:    "dns: zone is required",
			wantEdit:   0,
			wantCreate: 0,
		},
		{
			name:       "zone lookup failure",
			decl:       dnsDecl("example.com", "www", "CNAME", "new.example.com"),
			setup:      func(*cfRouteStub) {},
			wantErr:    `dns CNAME www: resolve zone "example.com"`,
			wantEdit:   0,
			wantCreate: 0,
		},
		{
			name: "unsupported type",
			decl: dnsDecl("example.com", "www", "NAPTR", "x"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult)
			},
			wantErr:    "dns NAPTR www.example.com: unsupported DNS record type",
			wantEdit:   0,
			wantCreate: 0,
		},
		{
			name: "list failure",
			decl: dnsDecl("example.com", "www", "CNAME", "new.example.com"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult)
			},
			wantErr:    "dns CNAME www.example.com: list:",
			wantEdit:   0,
			wantCreate: 0,
		},
		{
			name: "already current is a no-op",
			decl: dnsDecl("example.com", "api", "a", "1.2.3.4"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, currentA)
			},
			wantErr:    "",
			wantEdit:   0,
			wantCreate: 0,
		},
		{
			name: "single CNAME is edited in place",
			decl: dnsDecl("example.com", "www", "CNAME", "new.example.com"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, cnameRecord).
					on(http.MethodPatch, dnsTestRecordsPath+"/rec1", 0, `{"id":"rec1"}`)
			},
			wantEdit:   1,
			wantErr:    "",
			wantCreate: 0,
		},
		{
			name: "edit failure",
			decl: dnsDecl("example.com", "www", "CNAME", "new.example.com"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, cnameRecord)
			},
			wantErr:    "dns CNAME www.example.com: update:",
			wantEdit:   1,
			wantCreate: 0,
		},
		{
			name: "multi-valued A creates a sibling instead of editing",
			decl: dnsDecl("example.com", "api", "A", "5.6.7.8"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, otherA).
					on(http.MethodPost, dnsTestRecordsPath, 0, `{"id":"rec5"}`)
			},
			wantCreate: 1,
			wantErr:    "",
			wantEdit:   0,
		},
		{
			name: "create failure",
			decl: dnsDecl("example.com", "api", "A", "5.6.7.8"),
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, `[]`)
			},
			wantErr:    "dns A api.example.com: create:",
			wantCreate: 1,
			wantEdit:   0,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			testCase.setup(stub)

			provider := newCFRouteStubProvider(t, stub)

			err := provider.ensureDNSRecord(t.Context(), &testCase.decl)
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if got := stub.calls(http.MethodPatch, dnsTestRecordsPath); got != testCase.wantEdit {
				t.Errorf("edits = %d, want %d", got, testCase.wantEdit)
			}

			if got := stub.calls(http.MethodPost, dnsTestRecordsPath); got != testCase.wantCreate {
				t.Errorf("creates = %d, want %d", got, testCase.wantCreate)
			}
		})
	}
}

func TestEnsureDNSRecord_EditSendsNewContent(t *testing.T) {
	stub := newCFRouteStub(t).
		on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
		on(http.MethodGet, dnsTestRecordsPath, 0,
			`[{"id":"rec1","name":"www.example.com","type":"CNAME","content":"old","ttl":1,"proxied":false}]`).
		on(http.MethodPatch, dnsTestRecordsPath+"/rec1", 0, `{"id":"rec1"}`)
	provider := newCFRouteStubProvider(t, stub)

	decl := dnsDecl("example.com", "www", "CNAME", "new.example.com")
	decl.Proxied = true

	err := provider.ensureDNSRecord(t.Context(), &decl)
	if err != nil {
		t.Fatalf("ensureDNSRecord: %v", err)
	}

	body := stub.lastBody(http.MethodPatch, dnsTestRecordsPath+"/rec1")
	for _, frag := range []string{`"content":"new.example.com"`, `"proxied":true`, `"ttl":1`, `"type":"CNAME"`} {
		if !strings.Contains(body, frag) {
			t.Errorf("edit body %s missing %s", body, frag)
		}
	}
}

func TestFindDNSRecords_FiltersByType(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodGet, dnsTestRecordsPath, 0,
		`[{"id":"a","name":"x.example.com","type":"A","content":"1.1.1.1","ttl":1},`+
			`{"id":"t","name":"x.example.com","type":"TXT","content":"v","ttl":1},`+
			`{"id":"b","name":"x.example.com","type":"A","content":"2.2.2.2","ttl":1}]`)
	provider := newCFRouteStubProvider(t, stub)

	records, err := provider.findDNSRecords(t.Context(), "zone1", "x.example.com", "A")
	if err != nil {
		t.Fatalf("findDNSRecords: %v", err)
	}

	if len(records) != 2 || records[0].ID != "a" || records[1].ID != "b" {
		t.Errorf("got %+v, want records a and b", records)
	}

	_, err = provider.findDNSRecords(t.Context(), "missing-zone", "x.example.com", "A")
	if err == nil || !strings.Contains(err.Error(), "page dns records") {
		t.Errorf("want wrapped list error, got %v", err)
	}
}

// A priority change alone must reach Cloudflare: the no-op check used to
// compare content, TTL and proxied only, so it reported "already current".
func TestEnsureDNSRecord_PriorityChange(t *testing.T) {
	mxRecord := `[{"id":"mx1","name":"example.com","type":"MX","content":"mail.example.com",` +
		`"priority":10,"ttl":1,"proxied":false}]`
	srvRecord := `[{"id":"srv1","name":"_sip._tcp.example.com","type":"SRV","content":"5 443 sip.example.com",` +
		`"data":{"priority":10,"weight":5,"port":443,"target":"sip.example.com"},"ttl":1,"proxied":false}]`
	prio := func(n int) *int { return &n }

	cases := []struct {
		name     string
		decl     config.CFDNSRecord
		records  string
		path     string
		wantEdit int
		wantBody string
	}{
		{
			name: "MX priority change edits the record", decl: config.CFDNSRecord{
				Zone: "example.com", Name: "@", Type: "MX", Content: "mail.example.com", TTL: 0, Proxied: false,
				Priority: prio(20),
			},
			records: mxRecord, path: "/mx1", wantEdit: 1, wantBody: `"priority":20`,
		},
		{
			name: "MX with the same priority is a no-op", decl: config.CFDNSRecord{
				Zone: "example.com", Name: "@", Type: "MX", Content: "mail.example.com", TTL: 0, Proxied: false,
				Priority: nil,
			},
			records: mxRecord, path: "/mx1", wantEdit: 0, wantBody: "",
		},
		{
			name: "SRV priority change edits the record", decl: dnsDecl("example.com", "_sip._tcp", "SRV",
				"20 5 443 sip.example.com"),
			records: srvRecord, path: "/srv1", wantEdit: 1, wantBody: `"priority":20`,
		},
		{
			name: "SRV with the same data is a no-op", decl: dnsDecl("example.com", "_sip._tcp", "SRV",
				"10 5 443 sip.example.com"),
			records: srvRecord, path: "/srv1", wantEdit: 0, wantBody: "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t).
				on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
				on(http.MethodGet, dnsTestRecordsPath, 0, testCase.records).
				on(http.MethodPatch, dnsTestRecordsPath+testCase.path, 0, `{"id":"x"}`)
			provider := newCFRouteStubProvider(t, stub)

			err := provider.ensureDNSRecord(t.Context(), &testCase.decl)
			if err != nil {
				t.Fatalf("ensureDNSRecord: %v", err)
			}

			if got := stub.calls(http.MethodPatch, dnsTestRecordsPath); got != testCase.wantEdit {
				t.Errorf("edits = %d, want %d", got, testCase.wantEdit)
			}

			if got := stub.calls(http.MethodPost, dnsTestRecordsPath); got != 0 {
				t.Errorf("creates = %d, want 0 (a duplicate record)", got)
			}

			body := stub.lastBody(http.MethodPatch, dnsTestRecordsPath+testCase.path)
			if !strings.Contains(body, testCase.wantBody) {
				t.Errorf("edit body %s missing %s", body, testCase.wantBody)
			}
		})
	}
}
