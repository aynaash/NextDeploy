package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/dns"
)

// DNS record types NextDeploy can create.
const (
	dnsRecTypeA     = "A"
	dnsRecTypeAAAA  = "AAAA"
	dnsRecTypeCNAME = "CNAME"
	dnsRecTypeTXT   = "TXT"
	dnsRecTypeMX    = "MX"
	dnsRecTypeNS    = "NS"
	dnsRecTypeCAA   = "CAA"
	dnsRecTypeSRV   = "SRV"
)

const (
	// dnsAutoTTL is Cloudflare's "automatic" TTL value.
	dnsAutoTTL = 1
	// dnsDefaultMXPriority is used when an MX declaration has no priority.
	dnsDefaultMXPriority = 10.0
	// dnsCAAContentParts is the field count of `<flags> <tag> "<value>"`.
	dnsCAAContentParts = 3
	// SRV content field counts with and without a leading priority.
	dnsSRVFieldsWithPriority    = 4
	dnsSRVFieldsWithoutPriority = 3
	// dnsFloatBits is the bit size for strconv.ParseFloat on DNS numbers.
	dnsFloatBits = 64
)

var (
	errDNSZoneRequired          = errors.New("dns: zone is required")
	errDNSNameRequired          = errors.New("dns: name is required")
	errDNSTypeRequired          = errors.New("dns: type is required")
	errDNSContentRequired       = errors.New("content is required")
	errDNSMalformedCAAContent   = errors.New("CAA record content must be '<flags> <tag> <value>'")
	errDNSMalformedSRVContent   = errors.New("SRV record content must be '<priority> <weight> <port> <target>'")
	errDNSUnsupportedRecordType = errors.New("unsupported DNS record type")
)

// ensureDNSRecord creates or updates the record decl declares, skipping the
// write when an identical record already exists.
func (p *CloudflareProvider) ensureDNSRecord(ctx context.Context, decl *config.CFDNSRecord) error {
	err := validateDNSRecordDecl(decl)
	if err != nil {
		return err
	}

	zoneID, err := p.getZoneID(ctx, decl.Zone)
	if err != nil {
		return fmt.Errorf("dns %s %s: resolve zone %q: %w", decl.Type, decl.Name, decl.Zone, err)
	}

	fqdn := dnsRecordFQDN(decl.Name, decl.Zone)
	recType := strings.ToUpper(decl.Type)
	ttl := dnsEffectiveTTL(decl.TTL)

	newBody, editBody, err := buildDNSRecordBodyWithPriority(fqdn, recType, decl.Content, ttl, decl.Proxied,
		decl.Priority)
	if err != nil {
		return fmt.Errorf("dns %s %s: %w", recType, fqdn, err)
	}

	existing, err := p.findDNSRecords(ctx, zoneID, fqdn, recType)
	if err != nil {
		return fmt.Errorf("dns %s %s: list: %w", recType, fqdn, err)
	}

	// Already-current if ANY existing record carries the declared value — never
	// rewrite a sibling to reach this state.
	want := newDNSRecordValue(decl, recType, ttl)
	if anyDNSRecordMatches(existing, &want) {
		p.log.Info("DNS record already current: %s %s → %s", recType, fqdn, decl.Content)

		return nil
	}

	// Edit in place the record that is this declaration with other settings
	// (or a lone CNAME); otherwise CREATE — editing would clobber a
	// round-robin leg or an SPF/verification sibling.
	if idx := dnsRecordToEdit(existing, &want); idx >= 0 {
		_, err = p.cf.DNS.Records.Edit(ctx, existing[idx].ID, dns.RecordEditParams{
			ZoneID: cloudflare.F(zoneID),
			Body:   editBody,
		})
		if err != nil {
			return fmt.Errorf("dns %s %s: update: %w", recType, fqdn, err)
		}

		p.log.Info("DNS record updated: %s %s → %s (ttl=%d, proxied=%v)", recType, fqdn, decl.Content, ttl, decl.Proxied)

		return nil
	}

	_, err = p.cf.DNS.Records.New(ctx, dns.RecordNewParams{
		ZoneID: cloudflare.F(zoneID),
		Body:   newBody,
	})
	if err != nil {
		return fmt.Errorf("dns %s %s: create: %w", recType, fqdn, err)
	}

	p.log.Info("DNS record created: %s %s → %s (ttl=%d, proxied=%v)", recType, fqdn, decl.Content, ttl, decl.Proxied)

	return nil
}

// validateDNSRecordDecl checks the fields every DNS declaration needs.
func validateDNSRecordDecl(decl *config.CFDNSRecord) error {
	switch {
	case decl.Zone == "":
		return errDNSZoneRequired
	case decl.Name == "":
		return errDNSNameRequired
	case decl.Type == "":
		return errDNSTypeRequired
	case decl.Content == "":
		return fmt.Errorf("dns %s/%s: %w", decl.Type, decl.Name, errDNSContentRequired)
	default:
		return nil
	}
}

// dnsEffectiveTTL maps an unset (<= 0) TTL to Cloudflare's "automatic" TTL.
func dnsEffectiveTTL(ttl int) int {
	if ttl <= 0 {
		return dnsAutoTTL
	}

	return ttl
}

// dnsRecordValue is the declared value of a DNS record that decides whether an
// existing record is already current.
type dnsRecordValue struct {
	recType string
	content string
	ttl     int
	proxied bool
	// priority is an MX record's preference.
	priority float64
	// srv holds an SRV record's fields, compared instead of its content
	// string, which Cloudflare formats without the priority.
	srv dnsSRVValue
}

// dnsSRVValue is the data of an SRV record.
type dnsSRVValue struct {
	priority float64
	weight   float64
	port     float64
	target   string
}

// newDNSRecordValue is the value decl declares. Malformed SRV content (which
// building the request body rejects first) leaves srv empty, matching nothing.
func newDNSRecordValue(decl *config.CFDNSRecord, recType string, ttl int) dnsRecordValue {
	want := dnsRecordValue{
		recType: recType, content: decl.Content, ttl: ttl, proxied: decl.Proxied,
		priority: 0, srv: dnsSRVValue{priority: 0, weight: 0, port: 0, target: ""},
	}

	switch recType {
	case dnsRecTypeMX:
		want.priority = dnsDefaultMXPriority
		if decl.Priority != nil {
			want.priority = float64(*decl.Priority)
		}
	case dnsRecTypeSRV:
		srv, err := parseSRVContent(decl.Content, decl.Priority)
		if err == nil {
			want.srv = srv
		}
	default:
	}

	return want
}

// anyDNSRecordMatches reports whether any record already carries the declared
// value. Indexes to avoid copying the large dns.RecordResponse per iteration.
func anyDNSRecordMatches(records []dns.RecordResponse, want *dnsRecordValue) bool {
	for i := range records {
		if dnsRecordMatches(&records[i], want) {
			return true
		}
	}

	return false
}

// dnsRecordToEdit returns the index of the record to edit in place, or -1 to
// create one: the record that is this declaration with a different TTL,
// proxy setting or priority, else the only record of a single-valued type.
func dnsRecordToEdit(records []dns.RecordResponse, want *dnsRecordValue) int {
	for i := range records {
		if dnsSameRecord(&records[i], want) {
			return i
		}
	}

	if isSingleValued(want.recType) && len(records) == 1 {
		return 0
	}

	return -1
}

// isSingleValued reports whether a record type holds at most one value per name,
// making in-place edit of the sole record correct. A/AAAA/TXT/MX/NS/CAA can hold
// several per name; CNAME cannot.
func isSingleValued(recType string) bool {
	return recType == dnsRecTypeCNAME
}

// findDNSRecords returns ALL records matching (name, type) in the zone. A
// (name, type) can legitimately hold several records — round-robin A/AAAA,
// multiple apex TXT (SPF + verification). Returning only the first let
// ensureDNSRecord rewrite a sibling in place.
func (p *CloudflareProvider) findDNSRecords(
	ctx context.Context, zoneID, fqdn, recType string,
) ([]dns.RecordResponse, error) {
	iter := p.cf.DNS.Records.ListAutoPaging(ctx, dns.RecordListParams{
		ZoneID: cloudflare.F(zoneID),
		Name: cloudflare.F(dns.RecordListParamsName{
			Exact: cloudflare.F(fqdn),
		}),
	})

	var out []dns.RecordResponse

	for iter.Next() {
		record := iter.Current()
		if string(record.Type) == recType {
			out = append(out, record)
		}
	}

	err := iter.Err()
	if err != nil {
		return nil, fmt.Errorf("page dns records: %w", err)
	}

	return out, nil
}

// dnsRecordFQDN expands "@" → zone, "*" → "*.zone", and "sub" → "sub.zone".
// Names that already end in the zone (or contain a dot) are left alone.
func dnsRecordFQDN(name, zone string) string {
	switch name {
	case "@":
		return zone
	case "*":
		return "*." + zone
	}
	// Fully qualified only if it already ends with the zone. A bare label
	// ("api") AND a multi-label subdomain ("api.staging") both expand by
	// appending the zone — the old strings.Contains(".") shortcut wrongly
	// treated "api.staging" as already-qualified, so lookups missed and every
	// deploy created a duplicate.
	if name == zone || strings.HasSuffix(name, "."+zone) {
		return name
	}

	return name + "." + zone
}

// dnsRecordMatches reports whether the existing CF record already has the
// declared value, priority included — used to skip no-op updates.
func dnsRecordMatches(record *dns.RecordResponse, want *dnsRecordValue) bool {
	if !dnsSameRecord(record, want) || int(record.TTL) != want.ttl || record.Proxied != want.proxied {
		return false
	}

	switch want.recType {
	case dnsRecTypeMX:
		return record.Priority == want.priority
	case dnsRecTypeSRV:
		data, ok := record.Data.(dns.SRVRecordData)

		return ok && data.Priority == want.srv.priority && data.Weight == want.srv.weight
	default:
		return true
	}
}

// dnsSameRecord reports whether r is the record want declares, whatever its
// TTL, proxy setting and priority: same content, or for SRV the same target
// and port.
func dnsSameRecord(record *dns.RecordResponse, want *dnsRecordValue) bool {
	if want.recType != dnsRecTypeSRV {
		return record.Content == want.content
	}

	data, ok := record.Data.(dns.SRVRecordData)

	return ok && want.srv.target != "" && data.Target == want.srv.target && data.Port == want.srv.port
}

//nolint:ireturn // returns the SDK's sealed record-body unions; the concrete type depends on recType.
func buildDNSRecordBody(
	name, recType, content string, ttl int, proxied bool,
) (dns.RecordNewParamsBodyUnion, dns.RecordEditParamsBodyUnion, error) {
	return buildDNSRecordBodyWithPriority(name, recType, content, ttl, proxied, nil)
}

//nolint:ireturn // returns the SDK's sealed record-body unions; the concrete type depends on recType.
func buildDNSRecordBodyWithPriority(
	name, recType, content string, ttl int, proxied bool, priority *int,
) (dns.RecordNewParamsBodyUnion, dns.RecordEditParamsBodyUnion, error) {
	build, ok := dnsRecordBodyBuilders()[recType]
	if !ok {
		return nil, nil, fmt.Errorf("%w %q (supported: A, AAAA, CNAME, TXT, MX, NS, CAA, SRV)",
			errDNSUnsupportedRecordType, recType)
	}

	spec := dnsRecordSpec{name: name, content: content, ttl: ttl, proxied: proxied, priority: priority}

	body, err := build(&spec)
	if err != nil {
		return nil, nil, err
	}

	return body, body, nil
}

// dnsRecordSpec is the input every record-body builder works from.
type dnsRecordSpec struct {
	name     string
	content  string
	ttl      int
	proxied  bool
	priority *int
}

// dnsRecordBody is a record param usable for both create and edit; every
// SDK *RecordParam type satisfies both unions.
type dnsRecordBody interface {
	dns.RecordNewParamsBodyUnion
	dns.RecordEditParamsBodyUnion
}

// dnsRecordBodyBuilder builds the body for one record type.
type dnsRecordBodyBuilder func(spec *dnsRecordSpec) (dnsRecordBody, error)

// dnsInfallibleBody adapts a builder that cannot fail to dnsRecordBodyBuilder.
func dnsInfallibleBody[T dnsRecordBody](build func(spec *dnsRecordSpec) T) dnsRecordBodyBuilder {
	return func(spec *dnsRecordSpec) (dnsRecordBody, error) {
		return build(spec), nil
	}
}

// dnsFallibleBody adapts a builder that can reject its content to dnsRecordBodyBuilder.
func dnsFallibleBody[T dnsRecordBody](build func(spec *dnsRecordSpec) (T, error)) dnsRecordBodyBuilder {
	return func(spec *dnsRecordSpec) (dnsRecordBody, error) {
		body, err := build(spec)
		if err != nil {
			return nil, err
		}

		return body, nil
	}
}

// dnsRecordBodyBuilders maps each supported record type to its body builder.
func dnsRecordBodyBuilders() map[string]dnsRecordBodyBuilder {
	return map[string]dnsRecordBodyBuilder{
		dnsRecTypeA:     dnsInfallibleBody(buildARecordParam),
		dnsRecTypeAAAA:  dnsInfallibleBody(buildAAAARecordParam),
		dnsRecTypeCNAME: dnsInfallibleBody(buildCNAMERecordParam),
		dnsRecTypeTXT:   dnsInfallibleBody(buildTXTRecordParam),
		dnsRecTypeMX:    dnsInfallibleBody(buildMXRecordParam),
		dnsRecTypeNS:    dnsInfallibleBody(buildNSRecordParam),
		dnsRecTypeCAA:   dnsFallibleBody(buildCAARecordParam),
		dnsRecTypeSRV:   dnsFallibleBody(buildSRVRecordParam),
	}
}

func buildARecordParam(spec *dnsRecordSpec) dns.ARecordParam {
	return dns.ARecordParam{
		Name:    cloudflare.F(spec.name),
		Type:    cloudflare.F(dns.ARecordTypeA),
		Content: cloudflare.F(spec.content),
		TTL:     cloudflare.F(dns.TTL(spec.ttl)),
		Proxied: cloudflare.F(spec.proxied),
	}
}

func buildAAAARecordParam(spec *dnsRecordSpec) dns.AAAARecordParam {
	return dns.AAAARecordParam{
		Name:    cloudflare.F(spec.name),
		Type:    cloudflare.F(dns.AAAARecordTypeAAAA),
		Content: cloudflare.F(spec.content),
		TTL:     cloudflare.F(dns.TTL(spec.ttl)),
		Proxied: cloudflare.F(spec.proxied),
	}
}

func buildCNAMERecordParam(spec *dnsRecordSpec) dns.CNAMERecordParam {
	return dns.CNAMERecordParam{
		Name:    cloudflare.F(spec.name),
		Type:    cloudflare.F(dns.CNAMERecordTypeCNAME),
		Content: cloudflare.F(spec.content),
		TTL:     cloudflare.F(dns.TTL(spec.ttl)),
		Proxied: cloudflare.F(spec.proxied),
	}
}

func buildTXTRecordParam(spec *dnsRecordSpec) dns.TXTRecordParam {
	return dns.TXTRecordParam{
		Name:    cloudflare.F(spec.name),
		Type:    cloudflare.F(dns.TXTRecordTypeTXT),
		Content: cloudflare.F(spec.content),
		TTL:     cloudflare.F(dns.TTL(spec.ttl)),
	}
}

func buildMXRecordParam(spec *dnsRecordSpec) dns.MXRecordParam {
	prio := dnsDefaultMXPriority
	if spec.priority != nil {
		prio = float64(*spec.priority)
	}

	return dns.MXRecordParam{
		Name:     cloudflare.F(spec.name),
		Type:     cloudflare.F(dns.MXRecordTypeMX),
		Content:  cloudflare.F(spec.content),
		TTL:      cloudflare.F(dns.TTL(spec.ttl)),
		Priority: cloudflare.F(prio),
	}
}

func buildNSRecordParam(spec *dnsRecordSpec) dns.NSRecordParam {
	return dns.NSRecordParam{
		Name:    cloudflare.F(spec.name),
		Type:    cloudflare.F(dns.NSRecordTypeNS),
		Content: cloudflare.F(spec.content),
		TTL:     cloudflare.F(dns.TTL(spec.ttl)),
	}
}

// buildCAARecordParam parses content of the form `<flags> <tag> "<value>"`
// (e.g. `0 issue "letsencrypt.org"`).
func buildCAARecordParam(spec *dnsRecordSpec) (dns.CAARecordParam, error) {
	parts := strings.SplitN(strings.TrimSpace(spec.content), " ", dnsCAAContentParts)
	if len(parts) != dnsCAAContentParts {
		return dns.CAARecordParam{}, fmt.Errorf("%w (got %q)", errDNSMalformedCAAContent, spec.content)
	}

	flags, err := strconv.ParseFloat(parts[0], dnsFloatBits)
	if err != nil {
		return dns.CAARecordParam{}, fmt.Errorf("CAA record invalid flags %q: %w", parts[0], err)
	}

	val := strings.Trim(strings.TrimSpace(parts[2]), `"`)

	return dns.CAARecordParam{
		Name: cloudflare.F(spec.name),
		Type: cloudflare.F(dns.CAARecordTypeCAA),
		TTL:  cloudflare.F(dns.TTL(spec.ttl)),
		Data: cloudflare.F(dns.CAARecordDataParam{
			Flags: cloudflare.F(flags),
			Tag:   cloudflare.F(parts[1]),
			Value: cloudflare.F(val),
		}),
	}, nil
}

// buildSRVRecordParam parses `<priority> <weight> <port> <target>`, or
// `<weight> <port> <target>` with the priority taken from the declaration.
func buildSRVRecordParam(spec *dnsRecordSpec) (dns.SRVRecordParam, error) {
	srv, err := parseSRVContent(spec.content, spec.priority)
	if err != nil {
		return dns.SRVRecordParam{}, err
	}

	return dns.SRVRecordParam{
		Name: cloudflare.F(spec.name),
		Type: cloudflare.F(dns.SRVRecordTypeSRV),
		TTL:  cloudflare.F(dns.TTL(spec.ttl)),
		Data: cloudflare.F(dns.SRVRecordDataParam{
			Priority: cloudflare.F(srv.priority),
			Weight:   cloudflare.F(srv.weight),
			Port:     cloudflare.F(srv.port),
			Target:   cloudflare.F(srv.target),
		}),
	}, nil
}

// parseSRVContent splits SRV content into its data fields. With three fields
// the priority comes from the declaration (0 when unset).
func parseSRVContent(content string, priority *int) (dnsSRVValue, error) {
	fields := strings.Fields(content)

	var (
		prio float64
		rest []string
	)

	switch len(fields) {
	case dnsSRVFieldsWithPriority:
		parsed, err := parseSRVNumber("priority", fields[0])
		if err != nil {
			return dnsSRVValue{}, err
		}

		prio, rest = parsed, fields[1:]
	case dnsSRVFieldsWithoutPriority:
		if priority != nil {
			prio = float64(*priority)
		}

		rest = fields
	default:
		return dnsSRVValue{}, fmt.Errorf("%w (got %q)", errDNSMalformedSRVContent, content)
	}

	weight, err := parseSRVNumber("weight", rest[0])
	if err != nil {
		return dnsSRVValue{}, err
	}

	port, err := parseSRVNumber("port", rest[1])
	if err != nil {
		return dnsSRVValue{}, err
	}

	return dnsSRVValue{priority: prio, weight: weight, port: port, target: rest[2]}, nil
}

// parseSRVNumber parses one numeric SRV field, naming it in the error.
func parseSRVNumber(label, raw string) (float64, error) {
	val, err := strconv.ParseFloat(raw, dnsFloatBits)
	if err != nil {
		return 0, fmt.Errorf("SRV invalid %s %q: %w", label, raw, err)
	}

	return val, nil
}
