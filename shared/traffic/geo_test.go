package traffic

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// mmdbString encodes a short (< 29 byte) UTF-8 string in MaxMind DB
// data-section format: a control byte with type 2 and the size, then bytes.
func mmdbString(text string) []byte {
	const (
		typeString   byte = 2 << 5
		maxShortSize      = 28
	)

	size := len(text)
	if size < 0 || size > maxShortSize {
		panic("mmdbString: string too long for a one-byte control: " + text)
	}

	return append([]byte{typeString | byte(size)}, text...)
}

// buildTestMMDB hand-assembles a minimal IPv4 MaxMind DB (spec v2.0) whose
// single search-tree node maps every address to {country: {iso_code: iso}}.
func buildTestMMDB(t *testing.T, iso string) []byte {
	t.Helper()

	var image bytes.Buffer

	// Search tree: node_count=1, 24-bit records. Both records point at data
	// offset 0, encoded as node_count + 16.
	image.Write([]byte{0x00, 0x00, 0x11, 0x00, 0x00, 0x11})
	image.Write(make([]byte, 16)) // data section separator.

	// Data section: {"country": {"iso_code": iso}}.
	image.WriteByte(0xE1)
	image.Write(mmdbString("country"))
	image.WriteByte(0xE1)
	image.Write(mmdbString("iso_code"))
	image.Write(mmdbString(iso))

	// Metadata.
	image.WriteString("\xAB\xCD\xEFMaxMind.com")
	image.WriteByte(0xE9) // map, 9 entries.
	image.Write(mmdbString("node_count"))
	image.Write([]byte{0xC1, 0x01}) // uint32 1.
	image.Write(mmdbString("record_size"))
	image.Write([]byte{0xA1, 24}) // uint16 24.
	image.Write(mmdbString("ip_version"))
	image.Write([]byte{0xA1, 4}) // uint16 4.
	image.Write(mmdbString("database_type"))
	image.Write(mmdbString("Test"))
	image.Write(mmdbString("languages"))
	image.Write([]byte{0x00, 0x04}) // empty array (extended type 11).
	image.Write(mmdbString("binary_format_major_version"))
	image.Write([]byte{0xA1, 2})
	image.Write(mmdbString("binary_format_minor_version"))
	image.WriteByte(0xA0) // uint16 0.
	image.Write(mmdbString("build_epoch"))
	image.Write([]byte{0x00, 0x02}) // uint64 0 (extended type 9).
	image.Write(mmdbString("description"))
	image.WriteByte(0xE0) // empty map.

	return image.Bytes()
}

func writeTestMMDB(t *testing.T, iso string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "country.mmdb")

	err := os.WriteFile(path, buildTestMMDB(t, iso), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestMMDBLookupCountry(t *testing.T) {
	lookup, err := OpenMMDB(writeTestMMDB(t, "gb"))
	if err != nil {
		t.Fatalf("OpenMMDB: %v", err)
	}

	cases := []struct {
		name string
		addr netip.Addr
		want string
	}{
		{"public v4 is upper-cased", netip.MustParseAddr("81.2.69.142"), "GB"},
		{"private", netip.MustParseAddr("10.0.0.1"), ""},
		{"loopback", netip.MustParseAddr("127.0.0.1"), ""},
		{"link-local", netip.MustParseAddr("169.254.1.1"), ""},
		{"unspecified", netip.MustParseAddr("0.0.0.0"), ""},
		{"invalid", netip.Addr{}, ""},
		{"v6 in a v4 database errors", netip.MustParseAddr("2001:db8::1"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lookup.Country(tc.addr); got != tc.want {
				t.Errorf("Country(%s) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}

	err = lookup.Close()
	if err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestMMDBLookupNilSafe(t *testing.T) {
	var nilDB *MMDBLookup

	if got := nilDB.Country(netip.MustParseAddr("81.2.69.142")); got != "" {
		t.Errorf("nil Country = %q", got)
	}

	err := nilDB.Close()
	if err != nil {
		t.Errorf("nil Close = %v", err)
	}

	empty := &MMDBLookup{r: nil}

	err = empty.Close()
	if err != nil {
		t.Errorf("empty Close = %v", err)
	}
}

func TestOpenMMDBErrors(t *testing.T) {
	_, err := OpenMMDB(filepath.Join(t.TempDir(), "missing.mmdb"))
	if err == nil {
		t.Fatal("OpenMMDB(missing) = nil error")
	}

	bad := filepath.Join(t.TempDir(), "bad.mmdb")

	err = os.WriteFile(bad, []byte("not an mmdb"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = OpenMMDB(bad)
	if err == nil {
		t.Fatal("OpenMMDB(garbage) = nil error")
	}
}

func TestResolveCountry(t *testing.T) {
	geo := mapGeo{"81.2.69.142": "GB"}
	cfEdge := "172.70.1.1"

	cases := []struct {
		name       string
		entry      Entry
		geo        CountryLookup
		wantCode   string
		wantSource string
	}{
		{
			name:       "cloudflare header from an edge",
			entry:      testEntry("81.2.69.142", cfEdge, map[string][]string{"Cf-Ipcountry": {"so"}}),
			geo:        geo,
			wantCode:   "SO",
			wantSource: GeoSourceCloudflare,
		},
		{
			name:       "XX from cloudflare falls back to the database",
			entry:      testEntry("81.2.69.142", cfEdge, map[string][]string{"Cf-Ipcountry": {"XX"}}),
			geo:        geo,
			wantCode:   "GB",
			wantSource: GeoSourceDB,
		},
		{
			name:       "Tor pseudo-country is kept",
			entry:      testEntry("81.2.69.142", cfEdge, map[string][]string{"Cf-Ipcountry": {"T1"}}),
			geo:        nil,
			wantCode:   "T1",
			wantSource: GeoSourceCloudflare,
		},
		{
			name:       "no database and no header",
			entry:      testEntry("81.2.69.142", "81.2.69.142", nil),
			geo:        nil,
			wantCode:   "",
			wantSource: GeoSourceNone,
		},
		{
			name:       "database has no answer",
			entry:      testEntry("9.9.9.9", "9.9.9.9", nil),
			geo:        geo,
			wantCode:   "",
			wantSource: GeoSourceNone,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, source := ResolveCountry(&tc.entry, tc.geo)
			if code != tc.wantCode || source != tc.wantSource {
				t.Errorf("ResolveCountry = %q/%q, want %q/%q", code, source, tc.wantCode, tc.wantSource)
			}
		})
	}
}

// testEntry builds an Entry with only the fields geo/IP logic reads.
func testEntry(clientIP, remoteIP string, reqHeaders map[string][]string) Entry {
	return Entry{
		Time: testStart(), RemoteIP: remoteIP, ClientIP: clientIP, Method: "GET", Host: "example.com",
		URI: "/", Path: "/", Proto: "HTTP/2.0", Status: 200, Size: 0, Duration: 0,
		ReqHeaders: reqHeaders, ResHeaders: nil,
	}
}
