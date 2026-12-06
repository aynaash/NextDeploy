package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/r2"

	"github.com/aynaash/nextdeploy/shared/config"
)

// r2Jurisdiction normalizes a declared jurisdiction; "" means the default
// (no jurisdiction header).
func r2Jurisdiction(j string) string {
	j = strings.ToLower(strings.TrimSpace(j))
	if j == "default" {
		return ""
	}

	return j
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

	return []option.RequestOption{option.WithHeader("cf-r2-jurisdiction", jurisdiction)}
}

func (p *CloudflareProvider) findR2BucketName(ctx context.Context, name string) (string, error) {
	return p.findR2BucketNameIn(ctx, name, "")
}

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

	return "", err
}

func (p *CloudflareProvider) planR2Resource(ctx context.Context, decl config.CFR2Resource) (PlanItem, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return PlanItem{}, errors.New("r2 resource: name is required")
	}

	existing, err := p.findR2BucketNameIn(ctx, decl.Name, r2Jurisdiction(decl.Jurisdiction))
	if err != nil {
		return PlanItem{}, fmt.Errorf("plan r2 %q: %w", decl.Name, err)
	}

	var extras []string
	if decl.LocationHint != "" {
		extras = append(extras, "location="+decl.LocationHint)
	}

	if decl.Jurisdiction != "" && decl.Jurisdiction != "default" {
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

	detail := strings.Join(extras, ", ")
	if existing == "" {
		return PlanItem{Kind: "r2", Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if len(decl.CORS) > 0 || len(decl.Lifecycle) > 0 || decl.PublicDomain != "" {
		return PlanItem{Kind: "r2", Name: decl.Name, Action: PlanUpdate, Detail: "reconcile " + detail}, nil
	}

	return PlanItem{Kind: "r2", Name: decl.Name, Action: PlanNoOp}, nil
}

// ensureR2Resource provisions a custom R2 bucket with optional location hint,
// storage class, jurisdiction, CORS rules, lifecycle rules, and public custom
// domain attachment.
func (p *CloudflareProvider) ensureR2Resource(ctx context.Context, decl config.CFR2Resource) (string, error) {
	if strings.TrimSpace(decl.Name) == "" {
		return "", errors.New("r2 resource: name is required")
	}

	jurisdiction := r2Jurisdiction(decl.Jurisdiction)

	existing, err := p.findR2BucketNameIn(ctx, decl.Name, jurisdiction)
	if err != nil {
		return "", fmt.Errorf("get r2 bucket %q: %w", decl.Name, err)
	}

	if existing == "" {
		params := r2.BucketNewParams{
			AccountID: cloudflare.F(p.accountID),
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

		if _, err := p.cf.R2.Buckets.New(ctx, params); err != nil {
			if isR2NotEnabled(err) {
				return "", r2NotEnabledError(p.accountID)
			}

			return "", fmt.Errorf("create r2 bucket %q: %w", decl.Name, err)
		}

		p.markCreated("r2", decl.Name)
		p.log.Info("R2 bucket created: %s", decl.Name)
	} else {
		p.log.Info("R2 bucket already exists: %s", decl.Name)
	}

	if len(decl.CORS) > 0 {
		err := p.reconcileR2CORS(ctx, decl.Name, jurisdiction, decl.CORS)
		if err != nil {
			return "", fmt.Errorf("r2 %q cors: %w", decl.Name, err)
		}
	}

	if len(decl.Lifecycle) > 0 {
		err := p.reconcileR2Lifecycle(ctx, decl.Name, jurisdiction, decl.Lifecycle)
		if err != nil {
			return "", fmt.Errorf("r2 %q lifecycle: %w", decl.Name, err)
		}
	}

	if decl.PublicDomain != "" {
		err := p.reconcileR2CustomDomain(ctx, decl)
		if err != nil {
			return "", fmt.Errorf("r2 %q public_domain %q: %w", decl.Name, decl.PublicDomain, err)
		}
	}

	return decl.Name, nil
}

func (p *CloudflareProvider) reconcileR2CORS(ctx context.Context, bucket, jurisdiction string, rules []config.CFR2CORSRule) error {
	type corsAllowed struct {
		Origins []string `json:"origins"`
		Methods []string `json:"methods"`
		Headers []string `json:"headers,omitempty"`
	}

	type corsRule struct {
		ID            string      `json:"id,omitempty"`
		Allowed       corsAllowed `json:"allowed"`
		ExposeHeaders []string    `json:"exposeHeaders,omitempty"`
		MaxAgeSeconds int         `json:"maxAgeSeconds,omitempty"`
	}

	payload := struct {
		Rules []corsRule `json:"rules"`
	}{
		Rules: make([]corsRule, 0, len(rules)),
	}
	for _, r := range rules {
		payload.Rules = append(payload.Rules, corsRule{
			ID: r.ID,
			Allowed: corsAllowed{
				Origins: r.AllowedOrigins,
				Methods: r.AllowedMethods,
				Headers: r.AllowedHeaders,
			},
			ExposeHeaders: r.ExposeHeaders,
			MaxAgeSeconds: r.MaxAgeSeconds,
		})
	}

	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/cors", p.accountID, bucket)
	err := p.cf.Put(ctx, path, payload, nil, r2JurisdictionOpts(jurisdiction)...)
	if err != nil {
		return err
	}

	p.log.Info("R2 bucket %s: applied %d CORS rule(s)", bucket, len(rules))

	return nil
}

func (p *CloudflareProvider) reconcileR2Lifecycle(ctx context.Context, bucket, jurisdiction string, rules []config.CFR2Lifecycle) error {
	type ageCond struct {
		MaxAge int    `json:"maxAge"`
		Type   string `json:"type"`
	}

	type transition struct {
		Condition    ageCond `json:"condition"`
		StorageClass string  `json:"storageClass"`
	}

	type lcRule struct {
		ID                              string       `json:"id"`
		Enabled                         bool         `json:"enabled"`
		Conditions                      any          `json:"conditions"`
		DeleteObjectsTransition         any          `json:"deleteObjectsTransition,omitempty"`
		AbortMultipartUploadsTransition any          `json:"abortMultipartUploadsTransition,omitempty"`
		StorageClassTransitions         []transition `json:"storageClassTransitions,omitempty"`
	}

	payload := struct {
		Rules []lcRule `json:"rules"`
	}{
		Rules: make([]lcRule, 0, len(rules)),
	}
	for _, r := range rules {
		lr := lcRule{
			ID:         r.ID,
			Enabled:    true,
			Conditions: map[string]string{"prefix": r.Prefix},
		}
		if r.ExpireAfterDays > 0 {
			lr.DeleteObjectsTransition = map[string]any{
				"condition": ageCond{MaxAge: r.ExpireAfterDays * 86400, Type: "Age"},
			}
		}

		if r.AbortMultipartDays > 0 {
			lr.AbortMultipartUploadsTransition = map[string]any{
				"condition": ageCond{MaxAge: r.AbortMultipartDays * 86400, Type: "Age"},
			}
		}

		if r.TransitionIAToDays > 0 {
			lr.StorageClassTransitions = []transition{{
				Condition:    ageCond{MaxAge: r.TransitionIAToDays * 86400, Type: "Age"},
				StorageClass: "InfrequentAccess",
			}}
		}

		payload.Rules = append(payload.Rules, lr)
	}

	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/lifecycle", p.accountID, bucket)
	err := p.cf.Put(ctx, path, payload, nil, r2JurisdictionOpts(jurisdiction)...)
	if err != nil {
		return err
	}

	p.log.Info("R2 bucket %s: applied %d lifecycle rule(s)", bucket, len(rules))

	return nil
}

func (p *CloudflareProvider) reconcileR2CustomDomain(ctx context.Context, decl config.CFR2Resource) error {
	zoneName := decl.Zone
	if zoneName == "" {
		zoneName = zoneNameFromHostname(decl.PublicDomain)
	}

	zoneID, err := p.getZoneID(ctx, zoneName)
	if err != nil {
		return fmt.Errorf("resolve zone %q: %w", zoneName, err)
	}

	path := fmt.Sprintf("/accounts/%s/r2/buckets/%s/domains/custom", p.accountID, decl.Name)

	body := map[string]any{
		"domain":  decl.PublicDomain,
		"enabled": true,
		"zoneId":  zoneID,
	}
	if err := p.cf.Post(ctx, path, body, nil, r2JurisdictionOpts(r2Jurisdiction(decl.Jurisdiction))...); err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
			p.log.Info("R2 custom domain already attached: %s → %s", decl.PublicDomain, decl.Name)

			return nil
		}

		return err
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
		return fmt.Errorf("r2 bucket %q is in jurisdiction %q: empty and delete it manually (dashboard or `wrangler r2 bucket delete %s --jurisdiction %s`)",
			bucket, jurisdiction, bucket, jurisdiction)
	}

	if err := p.sweepR2Bucket(ctx, bucket); err != nil {
		return err
	}

	_, err := p.cf.R2.Buckets.Delete(ctx, bucket, r2.BucketDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})

	return err
}
