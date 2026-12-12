package cloudflare

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestBuildDNSRecordBodyWithPriority_ExtendedTypes(t *testing.T) {
	prio := 20
	cases := []struct {
		name      string
		recType   string
		content   string
		prio      *int
		wantFrags []string
	}{
		{
			name:      "MX with explicit priority",
			recType:   "MX",
			content:   "mail.example.com",
			prio:      &prio,
			wantFrags: []string{`"type":"MX"`, `"content":"mail.example.com"`, `"priority":20`},
		},
		{
			name:      "NS record",
			recType:   "NS",
			content:   "ns1.example.com",
			prio:      nil,
			wantFrags: []string{`"type":"NS"`, `"content":"ns1.example.com"`},
		},
		{
			name:      "CAA record",
			recType:   "CAA",
			content:   `0 issue "letsencrypt.org"`,
			prio:      nil,
			wantFrags: []string{`"type":"CAA"`, `"tag":"issue"`, `"value":"letsencrypt.org"`},
		},
		{
			name:      "SRV 4-field record",
			recType:   "SRV",
			content:   "10 5 443 sip.example.com",
			prio:      nil,
			wantFrags: []string{`"type":"SRV"`, `"priority":10`, `"weight":5`, `"port":443`, `"target":"sip.example.com"`},
		},
		{
			name:      "SRV 3-field with priority field",
			recType:   "SRV",
			content:   "5 5060 sip.example.com",
			prio:      &prio,
			wantFrags: []string{`"type":"SRV"`, `"priority":20`, `"weight":5`, `"port":5060`, `"target":"sip.example.com"`},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			newBody, _, err := buildDNSRecordBodyWithPriority(
				"example.com", testCase.recType, testCase.content, 300, false, testCase.prio)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			raw, err := json.Marshal(newBody)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			got := string(raw)
			for _, frag := range testCase.wantFrags {
				if !strings.Contains(got, frag) {
					t.Errorf("JSON missing %q\ngot: %s", frag, got)
				}
			}
		})
	}
}

func TestHashHyperdriveConfig_DetectsOriginAndCachingChanges(t *testing.T) {
	base := hyperdriveOrigin{
		scheme: "postgres", host: "db.example.com", port: 5432,
		user: "app", password: "pw", database: "prod",
	}
	noAccess := hyperdriveAccess{clientID: "", clientSecret: ""}
	hashFirst := hashHyperdriveConfig(&base, &noAccess, nil)

	hashSecond := hashHyperdriveConfig(&base, &noAccess, nil)
	if hashFirst != hashSecond {
		t.Fatalf("expected deterministic hash, got %q vs %q", hashFirst, hashSecond)
	}

	hashCaching := hashHyperdriveConfig(&base, &noAccess, &config.CFHyperdriveCaching{Disabled: false, MaxAge: 60, StaleWhileRevalidate: 15})
	if hashFirst == hashCaching {
		t.Fatal("expected caching change to alter config hash")
	}

	hashAccess := hashHyperdriveConfig(&base, &hyperdriveAccess{clientID: "cf-access-id", clientSecret: ""}, nil)
	if hashFirst == hashAccess {
		t.Fatal("expected Access client ID change to alter config hash")
	}
}
