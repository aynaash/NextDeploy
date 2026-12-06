package traffic

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

func TestParseLine(t *testing.T) {
	cases := []struct {
		name       string
		line       string
		wantOK     bool
		wantErr    bool
		wantPath   string
		wantHost   string
		wantClient string
	}{
		{name: "blank", line: "  \n", wantOK: false, wantErr: false, wantPath: "", wantHost: "", wantClient: ""},
		{name: "malformed", line: "{not json", wantOK: false, wantErr: true, wantPath: "", wantHost: "", wantClient: ""},
		{
			name: "non-access logger", line: `{"msg":"tls handshake","request":{}}`,
			wantOK: false, wantErr: false, wantPath: "", wantHost: "", wantClient: "",
		},
		{
			name: "query and fragment stripped, port stripped, client falls back to remote",
			line: `{"ts":1700000000.5,"request":{"remote_ip":"9.9.9.9","method":"GET",` +
				`"host":"Example.COM:443","uri":"/a/b?x=1#frag"},"status":200,"duration":0.25}`,
			wantOK: true, wantErr: false, wantPath: "/a/b", wantHost: "example.com", wantClient: "9.9.9.9",
		},
		{
			name: "client ip kept when set",
			line: `{"request":{"remote_ip":"172.70.1.1","client_ip":"81.2.69.142","method":"GET",` +
				`"host":"[::1]:8080","uri":"/"}}`,
			wantOK: true, wantErr: false, wantPath: "/", wantHost: "::1", wantClient: "81.2.69.142",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			entry, isAccess, err := ParseLine([]byte(testCase.line))
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if isAccess != testCase.wantOK {
				t.Fatalf("ok = %v, want %v", isAccess, testCase.wantOK)
			}

			if !isAccess {
				return
			}

			if entry.Path != testCase.wantPath || entry.Host != testCase.wantHost || entry.ClientIP != testCase.wantClient {
				t.Errorf("entry = path %q host %q client %q", entry.Path, entry.Host, entry.ClientIP)
			}
		})
	}
}

func TestParseLineFields(t *testing.T) {
	line := `{"ts":1700000000.25,"request":{"remote_ip":"1.2.3.4","proto":"HTTP/2.0","method":"POST",` +
		`"host":"a.com","uri":"/api","headers":{"User-Agent":["ua/1"]}},"status":201,"size":42,` +
		`"duration":0.5,"resp_headers":{"Server":["Caddy"]}}`

	entry, ok, err := ParseLine([]byte(line))
	if err != nil || !ok {
		t.Fatalf("ParseLine: ok=%v err=%v", ok, err)
	}

	if entry.Method != http.MethodPost || entry.Proto != "HTTP/2.0" || entry.Status != 201 || entry.Size != 42 {
		t.Errorf("entry = %+v", entry)
	}

	if entry.Duration != 500*time.Millisecond {
		t.Errorf("duration = %v", entry.Duration)
	}

	if entry.UserAgent() != "ua/1" || Header(entry.ResHeaders, "server") != "Caddy" {
		t.Errorf("headers = %v / %v", entry.ReqHeaders, entry.ResHeaders)
	}

	if want := time.Unix(1700000000, 250_000_000).UTC(); !entry.Time.Equal(want) {
		t.Errorf("time = %v, want %v", entry.Time, want)
	}
}

func TestParseTS(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Time
	}{
		{`1700000000`, time.Unix(1700000000, 0).UTC()},
		{`"2026-12-02T10:00:00.123Z"`, time.Date(2026, 12, 2, 10, 0, 0, 123000000, time.UTC)},
		{`"2026/12/02 10:00:00.500"`, time.Date(2026, 12, 2, 10, 0, 0, 500000000, time.UTC)},
		{`"2026-12-02T12:00:00.000+0200"`, time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)},
		{`""`, time.Time{}},
		{``, time.Time{}},
		{`"yesterday"`, time.Time{}},
	}
	for _, testCase := range cases {
		got := parseTS(json.RawMessage(testCase.raw))
		if !got.Equal(testCase.want) {
			t.Errorf("parseTS(%s) = %v, want %v", testCase.raw, got, testCase.want)
		}
	}
}

func TestStripPort(t *testing.T) {
	cases := map[string]string{
		"example.com":      "example.com",
		"example.com:8443": "example.com",
		"[2001:db8::1]:80": "2001:db8::1",
		"[2001:db8::1]":    "2001:db8::1",
		"2001:db8::1":      "2001:db8::1",
		"[broken":          "[broken",
		"":                 "",
	}
	for in, want := range cases {
		if got := stripPort(in); got != want {
			t.Errorf("stripPort(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHeader(t *testing.T) {
	headers := map[string][]string{"Cf-Ipcountry": {"SO", "XX"}, "Empty": {}}

	if got := Header(headers, "CF-IPCountry"); got != "SO" {
		t.Errorf("Header = %q, want first value", got)
	}

	if got := Header(headers, "Empty"); got != "" {
		t.Errorf("Header(empty values) = %q", got)
	}

	if got := Header(nil, "X"); got != "" {
		t.Errorf("Header(nil) = %q", got)
	}
}

func TestEntryAddrAndViaCloudflare(t *testing.T) {
	cases := []struct {
		name     string
		client   string
		remote   string
		wantAddr netip.Addr
		wantCF   bool
	}{
		{"v4 direct", "81.2.69.142", "81.2.69.142", netip.MustParseAddr("81.2.69.142"), false},
		{"v4-mapped client is unmapped", "::ffff:81.2.69.142", "172.70.1.1", netip.MustParseAddr("81.2.69.142"), true},
		{"v4-mapped edge", "81.2.69.142", "::ffff:172.70.1.1", netip.MustParseAddr("81.2.69.142"), true},
		{"invalid ips", "nope", "nope", netip.Addr{}, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			entry := testEntry(testCase.client, testCase.remote, nil)

			if got := entry.Addr(); got != testCase.wantAddr {
				t.Errorf("Addr = %v, want %v", got, testCase.wantAddr)
			}

			if got := entry.ViaCloudflare(); got != testCase.wantCF {
				t.Errorf("ViaCloudflare = %v, want %v", got, testCase.wantCF)
			}
		})
	}
}
