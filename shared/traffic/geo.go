package traffic

import (
	"net/netip"
	"strings"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DefaultGeoDBPath is where `nextdeployd prepare` installs the DB-IP Lite
// country database.
const DefaultGeoDBPath = "/var/lib/nextdeploy/geo/dbip-country-lite.mmdb"

// GeoAttribution is required by the DB-IP Lite license (CC BY 4.0) wherever
// its data is shown.
const GeoAttribution = "IP Geolocation by DB-IP (https://db-ip.com)"

// Country sources, reported so the reader knows how much to trust the column.
const (
	GeoSourceCloudflare = "cloudflare-header"
	GeoSourceDB         = "dbip-lite"
	GeoSourceNone       = "none"
)

// CountryLookup maps an IP to an ISO 3166-1 alpha-2 code ("" if unknown).
type CountryLookup interface {
	Country(ip netip.Addr) string
	Close() error
}

// MMDBLookup reads a MaxMind-format country database (DB-IP Lite or
// GeoLite2-Country — both use the same "country.iso_code" layout).
type MMDBLookup struct{ r *maxminddb.Reader }

// OpenMMDB opens a .mmdb file.
func OpenMMDB(path string) (*MMDBLookup, error) {
	r, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}

	return &MMDBLookup{r: r}, nil
}

func (m *MMDBLookup) Country(ip netip.Addr) string {
	if m == nil || m.r == nil || !ip.IsValid() || isPrivate(ip) {
		return ""
	}

	var rec struct {
		Country struct {
			ISOCode string `maxminddb:"iso_code"`
		} `maxminddb:"country"`
	}
	err := m.r.Lookup(ip).Decode(&rec)
	if err != nil {
		return ""
	}

	return strings.ToUpper(rec.Country.ISOCode)
}

func (m *MMDBLookup) Close() error {
	if m == nil || m.r == nil {
		return nil
	}

	return m.r.Close()
}

func isPrivate(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// ResolveCountry picks the best country for a request and says where it came
// from. CF-IPCountry wins, but ONLY when the TCP peer is a Cloudflare edge:
// a client connecting straight to the origin can send any CF-IPCountry it
// likes. "T1" (Tor) is kept as a pseudo-country because it is useful signal.
func ResolveCountry(e Entry, geo CountryLookup) (country, source string) {
	if e.ViaCloudflare() {
		if c := strings.ToUpper(Header(e.ReqHeaders, "CF-IPCountry")); c != "" && c != "XX" {
			return c, GeoSourceCloudflare
		}
	}

	if geo != nil {
		if c := geo.Country(e.Addr()); c != "" {
			return c, GeoSourceDB
		}
	}

	return "", GeoSourceNone
}
