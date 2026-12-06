package traffic

import (
	"fmt"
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

// isoCountry is the "country" record of a MaxMind-format country database.
type isoCountry struct {
	ISOCode string `maxminddb:"iso_code"`
}

type countryRecord struct {
	Country isoCountry `maxminddb:"country"`
}

// OpenMMDB opens a .mmdb file.
func OpenMMDB(path string) (*MMDBLookup, error) {
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open geo database %s: %w", path, err)
	}

	return &MMDBLookup{r: reader}, nil
}

// Country returns addr's upper-case ISO country code, or "" for private,
// invalid or unknown addresses.
func (m *MMDBLookup) Country(addr netip.Addr) string {
	if m == nil || m.r == nil || !addr.IsValid() || isPrivate(addr) {
		return ""
	}

	var rec countryRecord

	err := m.r.Lookup(addr).Decode(&rec)
	if err != nil {
		return ""
	}

	return strings.ToUpper(rec.Country.ISOCode)
}

// Close releases the database; safe on a nil or unopened lookup.
func (m *MMDBLookup) Close() error {
	if m == nil || m.r == nil {
		return nil
	}

	err := m.r.Close()
	if err != nil {
		return fmt.Errorf("close geo database: %w", err)
	}

	return nil
}

func isPrivate(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// ResolveCountry picks the best country for a request and says where it came
// from. CF-IPCountry wins, but ONLY when the TCP peer is a Cloudflare edge:
// a client connecting straight to the origin can send any CF-IPCountry it
// likes. "T1" (Tor) is kept as a pseudo-country because it is useful signal.
func ResolveCountry(entry *Entry, geo CountryLookup) (country, source string) {
	if entry.ViaCloudflare() {
		if code := strings.ToUpper(Header(entry.ReqHeaders, "CF-IPCountry")); code != "" && code != "XX" {
			return code, GeoSourceCloudflare
		}
	}

	if geo != nil {
		if code := geo.Country(entry.Addr()); code != "" {
			return code, GeoSourceDB
		}
	}

	return "", GeoSourceNone
}
