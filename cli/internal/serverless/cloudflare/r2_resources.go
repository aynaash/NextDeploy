package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/r2"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// r2JurisdictionDefault is the declared jurisdiction that means "none".
	r2JurisdictionDefault = "default"
	// r2JurisdictionHeader scopes raw R2 API calls to a jurisdiction.
	r2JurisdictionHeader = "cf-r2-jurisdiction"
	// r2LifecycleAgeType is the R2 lifecycle condition type for "object age".
	r2LifecycleAgeType = "Age"
	// r2LifecycleConditionKey is the key R2 expects for a transition's condition.
	r2LifecycleConditionKey = "condition"
	// r2StorageClassInfrequentAccess is the R2 storage class for cold objects.
	r2StorageClassInfrequentAccess = "InfrequentAccess"
	// r2SecondsPerDay converts the day counts in nextdeploy.yml to the seconds
	// R2 lifecycle conditions use.
	r2SecondsPerDay = 24 * 60 * 60
)

var (
	errR2ResourceNameRequired = errors.New("r2 resource: name is required")
	// errR2JurisdictionManualDelete is returned for buckets in a jurisdiction:
	// emptying them needs a jurisdiction-specific S3 endpoint we do not use.
	errR2JurisdictionManualDelete = errors.New("empty and delete it manually")
)

// r2Jurisdiction normalizes a declared jurisdiction; "" means the default
// (no jurisdiction header).
func r2Jurisdiction(declared string) string {
	declared = strings.ToLower(strings.TrimSpace(declared))
	if declared == r2JurisdictionDefault {
		return ""
	}

	return declared
}

// r2JurisdictionOpts adds the cf-r2-jurisdiction header to raw R2 API calls.
// Buckets created in a jurisdiction (e.g. "eu") are invisible to every R2
// endpoint that omits it: Get returns 404, so re-applies tried to re-create
// them, and Delete returned 404 so teardown marked them deleted while they
// still existed with their data.
func r2JurisdictionOpts(jurisdiction string) []option.RequestOption {
	if jurisdiction == "" {
		return nil
	}

	return []option.RequestOption{option.WithHeader(r2JurisdictionHeader, jurisdiction)}
}

func (p *CloudflareProvider) findR2BucketName(ctx context.Context, name string) (string, error) {
	return p.findR2BucketNameIn(ctx, name, "")
}

// findR2BucketNameIn returns name when the bucket exists in jurisdiction, ""
// when it does not, and an error for any other API failure.
func (p *CloudflareProvider) findR2BucketNameIn(ctx context.Context, name, jurisdiction string) (string, error) {
	params := r2.BucketGetParams{AccountID: cloudflare.F(p.accountID)}
	if jurisdiction != "" {
		params.Jurisdiction = cloudflare.F(r2.BucketGetParamsCfR2Jurisdiction(jurisdiction))
	}

	_, err := p.cf.R2.Buckets.Get(ctx, name, params)
	if err == nil {
		return name, nil
	}

	if isCFNotFound(err) {
		return "", nil
	}

	return "", fmt.Errorf("look up r2 bucket %q: %w", name, err)
}

// planR2Resource returns the plan row for one declared R2 bucket.
func (p *CloudflareProvider) planR2Resource(ctx context.Context, decl *config.CFR2Resource) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errR2ResourceNameRequired
	}

	existing, err := p.findR2BucketNameIn(ctx, decl.Name, r2Jurisdiction(decl.Jurisdiction))
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan r2 %q: %w", decl.Name, err)
	}

	detail := r2PlanDetail(decl)
	if existing == "" {
		return PlanItem{Kind: cfResourceKindR2, Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if r2NeedsReconcile(decl) {
		return PlanItem{Kind: cfResourceKindR2, Name: decl.Name, Action: PlanUpdate, Detail: "reconcile " + detail}, nil
	}

	return PlanItem{Kind: cfResourceKindR2, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
}

// r2PlanDetail summarizes the optional settings of decl for plan output, e.g.
// "location=weur, cors=2".
func r2PlanDetail(decl *config.CFR2Resource) string {
	var extras []string
	if decl.LocationHint != "" {
		extras = append(extras, "location="+decl.LocationHint)
	}

	if decl.Jurisdiction != "" && decl.Jurisdiction != r2JurisdictionDefault {
		extras = append(extras, "jurisdiction="+decl.Jurisdiction)
	}

	if len(decl.CORS) > 0 {
		extras = append(extras, fmt.Sprintf("cors=%d", len(decl.CORS)))
	}

	if len(decl.Lifecycle) > 0 {
		extras = append(extras, fmt.Sprintf("lifecycle=%d", len(decl.Lifecycle)))
	}

	if decl.PublicDomain != "" {
		extras = append(extras, "domain="+decl.PublicDomain)
	}

	return strings.Join(extras, ", ")
}

// r2NeedsReconcile reports whether an existing bucket has settings that apply
// re-applies on every run (CORS, lifecycle, custom domain).
func r2NeedsReconcile(decl *config.CFR2Resource) bool {
	return len(decl.CORS) > 0 || len(decl.Lifecycle) > 0 || decl.PublicDomain != ""
}

// ensureR2Resource provisions a custom R2 bucket with optional location hint,
// storage class, jurisdiction, CORS rules, lifecycle rules, and public custom
// domain attachment.
func (p *CloudflareProvider) ensureR2Resource(ctx context.Context, decl *config.CFR2Resource) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errR2ResourceNameRequired
	}

	jurisdiction := r2Jurisdiction(decl.Jurisdiction)

	existing, err := p.findR2BucketNameIn(ctx, decl.Name, jurisdiction)
	if err != nil {
		return "", fmt.Errorf("get r2 bucket %q: %w", decl.Name, err)
	}

	if existing == "" {
		err = p.createR2Bucket(ctx, decl, jurisdiction)
		if err != nil {
			return "", err
		}
	} else {
		p.log.Info("R2 bucket already exists: %s", decl.Name)
	}

	err = p.reconcileR2Settings(ctx, decl, jurisdiction)
	if err != nil {
		return "", err
	}

	return decl.Name, nil
}

// createR2Bucket creates the bucket and records that this run created it.
func (p *CloudflareProvider) createR2Bucket(ctx context.Context, decl *config.CFR2Resource, jurisdiction string) error {
	_, err := p.cf.R2.Buckets.New(ctx, r2BucketNewParams(p.accountID, decl, jurisdiction))
	if err != nil {
		if isR2NotEnabled(err) {
			return r2NotEnabledError(p.accountID)
		}

		return fmt.Errorf("create r2 bucket %q: %w", decl.Name, err)
	}

	p.markCreated(cfResourceKindR2, decl.Name)
	p.log.Info("R2 bucket created: %s", decl.Name)

	return nil
}

// r2BucketNewParams builds the create request, leaving unset options to
// Cloudflare's defaults.
func r2BucketNewParams(accountID string, decl *config.CFR2Resource, jurisdiction string) r2.BucketNewParams {
	params := r2.BucketNewParams{
		AccountID: cloudflare.F(accountID),
		Name:      cloudflare.F(decl.Name),
	}
	if decl.LocationHint != "" {
		params.LocationHint = cloudflare.F(r2.BucketNewParamsLocationHint(decl.LocationHint))
	}

	if decl.StorageClass != "" {
		params.StorageClass = cloudflare.F(r2.BucketNewParamsStorageClass(decl.StorageClass))
	}

	if jurisdiction != "" {
		params.Jurisdiction = cloudflare.F(r2.BucketNewParamsCfR2Jurisdiction(jurisdiction))
	}

	return params
}

// reconcileR2Settings applies the declared CORS rules, lifecycle rules and
// public custom domain, skipping whatever is not declared.
func (p *CloudflareProvider) reconcileR2Settings(
	ctx context.Context, decl *config.CFR2Resource, jurisdiction string,
) error {
	if len(decl.CORS) > 0 {
		err := p.reconcileR2CORS(ctx, decl.Name, jurisdiction, decl.CORS)
		if err != nil {
			return fmt.Errorf("r2 %q cors: %w", decl.Name, err)
		}
	}

	if len(decl.Lifecycle) > 0 {
		err := p.reconcileR2Lifecycle(ctx, decl.Name, jurisdiction, decl.Lifecycle)
		if err != nil {
			return fmt.Errorf("r2 %q lifecycle: %w", decl.Name, err)
		}
	}

	if decl.PublicDomain != "" {
		err := p.reconcileR2CustomDomain(ctx, decl)
		if err != nil {
			return fmt.Errorf("r2 %q public_domain %q: %w", decl.Name, decl.PublicDomain, err)
		}
	}

	return nil
}

// r2CORSAllowed is the "allowed" block of an R2 CORS rule (wire format).
type r2CORSAllowed struct {
	Origins []string `json:"origins"`
	Methods []string `json:"methods"`
	Headers []string `json:"headers,omitempty"`
}

// r2CORSRule is one rule in the R2 CORS API body (wire format).
type r2CORSRule struct {
	ID            string        `json:"id,omitempty"`
	Allowed       r2CORSAllowed `json:"allowed"`
	ExposeHeaders []string      `json:"exposeHeaders,omitempty"`
	MaxAgeSeconds int           `json:"maxAgeSeconds,omitempty"`
}

// r2CORSPayload is the PUT .../cors request body.
type r2CORSPayload struct {
	Rules []r2CORSRule `json:"rules"`
}

// buildR2CORSPayload converts the declared rules to the R2 API shape.
func buildR2CORSPayload(rules []config.CFR2CORSRule) r2CORSPayload {
	payload := r2CORSPayload{Rules: make([]r2CORSRule, 0, len(rules))}

	for i := range rules {
		rule := &rules[i]
		payload.Rules = append(payload.Rules, r2CORSRule{
			ID: rule.ID,
			Allowed: r2CORSAllowed{
				Origins: rule.AllowedOrigins,
				Methods: rule.AllowedMethods,
				Headers: rule.AllowedHeaders,
			},
			ExposeHeaders: rule.ExposeHeaders,
			MaxAgeSeconds: rule.MaxAgeSeconds,
		})
	}

	return payload
}

func (p *CloudflareProvider) reconcileR2CORS(
	ctx context.Context, bucket, jurisdiction string, rules []config.CFR2CORSRule,
) error {
	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/cors", p.accountID, bucket)

	err := p.cf.Put(ctx, path, buildR2CORSPayload(rules), nil, r2JurisdictionOpts(jurisdiction)...)
	if err != nil {
		return fmt.Errorf("put cors rules: %w", err)
	}

	p.log.Info("R2 bucket %s: applied %d CORS rule(s)", bucket, len(rules))

	return nil
}

// r2LifecycleAgeCondition is an object-age condition (wire format).
type r2LifecycleAgeCondition struct {
	MaxAge int    `json:"maxAge"`
	Type   string `json:"type"`
}

// r2LifecycleTransition moves objects to another storage class (wire format).
type r2LifecycleTransition struct {
	Condition    r2LifecycleAgeCondition `json:"condition"`
	StorageClass string                  `json:"storageClass"`
}

// r2LifecycleRule is one rule in the R2 lifecycle API body (wire format).
type r2LifecycleRule struct {
	ID                              string                  `json:"id"`
	Enabled                         bool                    `json:"enabled"`
	Conditions                      any                     `json:"conditions"`
	DeleteObjectsTransition         any                     `json:"deleteObjectsTransition,omitempty"`
	AbortMultipartUploadsTransition any                     `json:"abortMultipartUploadsTransition,omitempty"`
	StorageClassTransitions         []r2LifecycleTransition `json:"storageClassTransitions,omitempty"`
}

// r2LifecyclePayload is the PUT .../lifecycle request body.
type r2LifecyclePayload struct {
	Rules []r2LifecycleRule `json:"rules"`
}

// r2AgeCondition builds an "older than days" condition.
func r2AgeCondition(days int) r2LifecycleAgeCondition {
	return r2LifecycleAgeCondition{MaxAge: days * r2SecondsPerDay, Type: r2LifecycleAgeType}
}

// buildR2LifecycleRule converts one declared rule; zero day counts leave the
// matching transition out.
func buildR2LifecycleRule(rule config.CFR2Lifecycle) r2LifecycleRule {
	out := r2LifecycleRule{
		ID:                              rule.ID,
		Enabled:                         true,
		Conditions:                      map[string]string{"prefix": rule.Prefix},
		DeleteObjectsTransition:         nil,
		AbortMultipartUploadsTransition: nil,
		StorageClassTransitions:         nil,
	}
	if rule.ExpireAfterDays > 0 {
		out.DeleteObjectsTransition = map[string]any{r2LifecycleConditionKey: r2AgeCondition(rule.ExpireAfterDays)}
	}

	if rule.AbortMultipartDays > 0 {
		out.AbortMultipartUploadsTransition = map[string]any{
			r2LifecycleConditionKey: r2AgeCondition(rule.AbortMultipartDays),
		}
	}

	if rule.TransitionIAToDays > 0 {
		out.StorageClassTransitions = []r2LifecycleTransition{{
			Condition:    r2AgeCondition(rule.TransitionIAToDays),
			StorageClass: r2StorageClassInfrequentAccess,
		}}
	}

	return out
}

// buildR2LifecyclePayload converts the declared rules to the R2 API shape.
func buildR2LifecyclePayload(rules []config.CFR2Lifecycle) r2LifecyclePayload {
	payload := r2LifecyclePayload{Rules: make([]r2LifecycleRule, 0, len(rules))}
	for _, rule := range rules {
		payload.Rules = append(payload.Rules, buildR2LifecycleRule(rule))
	}

	return payload
}

func (p *CloudflareProvider) reconcileR2Lifecycle(
	ctx context.Context, bucket, jurisdiction string, rules []config.CFR2Lifecycle,
) error {
	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/lifecycle", p.accountID, bucket)

	err := p.cf.Put(ctx, path, buildR2LifecyclePayload(rules), nil, r2JurisdictionOpts(jurisdiction)...)
	if err != nil {
		return fmt.Errorf("put lifecycle rules: %w", err)
	}

	p.log.Info("R2 bucket %s: applied %d lifecycle rule(s)", bucket, len(rules))

	return nil
}

// r2CustomDomainZoneID is the zone of an R2 public domain: decl.Zone when
// set, else the account zone that serves the hostname (see zoneForHost).
func (p *CloudflareProvider) r2CustomDomainZoneID(ctx context.Context, decl *config.CFR2Resource) (string, error) {
	if decl.Zone != "" {
		zoneID, err := p.getZoneID(ctx, decl.Zone)
		if err != nil {
			return "", fmt.Errorf("resolve zone %q: %w", decl.Zone, err)
		}

		return zoneID, nil
	}

	zone, err := p.zoneForHost(ctx, decl.PublicDomain)
	if err != nil {
		return "", err
	}

	return zone.ID, nil
}

// reconcileR2CustomDomain attaches decl.PublicDomain to the bucket. A 409
// means it is already attached, which is the desired state.
func (p *CloudflareProvider) reconcileR2CustomDomain(ctx context.Context, decl *config.CFR2Resource) error {
	zoneID, err := p.r2CustomDomainZoneID(ctx, decl)
	if err != nil {
		return err
	}

	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/domains/custom", p.accountID, decl.Name)

	body := map[string]any{
		"domain":  decl.PublicDomain,
		"enabled": true,
		"zoneId":  zoneID,
	}

	err = p.cf.Post(ctx, path, body, nil, r2JurisdictionOpts(r2Jurisdiction(decl.Jurisdiction))...)
	if err != nil {
		if isCFConflict(err) {
			p.log.Info("R2 custom domain already attached: %s → %s", decl.PublicDomain, decl.Name)

			return nil
		}

		return fmt.Errorf("attach custom domain: %w", err)
	}

	p.log.Info("R2 custom domain attached: %s → %s", decl.PublicDomain, decl.Name)

	return nil
}

func (p *CloudflareProvider) deleteR2Resource(ctx context.Context, bucket, jurisdiction string) error {
	// Emptying a bucket goes through the S3 API, which serves jurisdiction
	// buckets from a different endpoint than the one NextDeploy's S3 client
	// uses. Refuse rather than mis-report: teardown keeps the record and
	// surfaces this as a problem to resolve by hand.
	if jurisdiction != "" {
		return fmt.Errorf("r2 bucket %q is in jurisdiction %q: %w "+
			"(dashboard or `wrangler r2 bucket delete %s --jurisdiction %s`)",
			bucket, jurisdiction, errR2JurisdictionManualDelete, bucket, jurisdiction)
	}

	err := p.sweepR2Bucket(ctx, bucket)
	if err != nil {
		return fmt.Errorf("empty r2 bucket %q: %w", bucket, err)
	}

	_, err = p.cf.R2.Buckets.Delete(ctx, bucket, r2.BucketDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return fmt.Errorf("delete r2 bucket %q: %w", bucket, err)
	}

	return nil
}
