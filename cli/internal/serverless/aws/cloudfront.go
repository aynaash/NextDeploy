package aws

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsConfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cfTypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"

	cfgTypes "github.com/aynaash/nextdeploy/shared/config"
)

var cfDistributionIDPattern = regexp.MustCompile(`^E[A-Z0-9]{10,14}$`)

func isPlaceholderDistributionID(id string) bool {
	return id == "E1234567890ABC" || !cfDistributionIDPattern.MatchString(id)
}

func (p *AWSProvider) ensureCloudFrontDistributionExists(ctx context.Context, sCfg *cfgTypes.ServerlessConfig, bucketName, functionUrl, imgOptUrl, domain string) (string, error) {
	client := cloudfront.NewFromConfig(p.cfg)
	callerRef := "nextdeploy-" + strings.ToLower(bucketName)

	needsLambdaOrigin := functionUrl != ""
	needsImgOptOrigin := imgOptUrl != ""

	// 1. Ensure Origin Access Control (OAC) for S3.
	oacId, err := p.ensureS3OACExists(ctx, client)
	if err != nil {
		return "", fmt.Errorf("failed to ensure S3 OAC exists: %w", err)
	}

	// 1.5 Ensure Origin Access Control (OAC) for Lambda.
	var lambdaOacId string
	if needsLambdaOrigin || needsImgOptOrigin {
		lambdaOacId, err = p.ensureLambdaOACExists(ctx, client)
		if err != nil {
			return "", fmt.Errorf("failed to ensure Lambda OAC exists: %w", err)
		}
	}

	// Handle custom domain cert.
	var certARN string

	certIssued := false

	if domain != "" {
		certARN, err = p.ensureACMCertificateExists(ctx, domain)
		if err != nil {
			p.log.Warn("Failed to ensure ACM certificate for domain %s: %v", domain, err)
		}

		certIssued = certARN != "" && p.isCertificateIssued(ctx, certARN)
	}

	p.log.Info("Discovering CloudFront policy IDs...")

	cachingOptimizedId, err := p.getManagedCachePolicyID(ctx, client, "Managed-CachingOptimized")
	if err != nil {
		p.log.Warn("Failed to find Managed-CachingOptimized, using default: %v", err)

		cachingOptimizedId = "658327ea-f89d-4fab-a63d-7e88639e58f6"
	}

	cachingDisabledId, err := p.getManagedCachePolicyID(ctx, client, "Managed-CachingDisabled")
	if err != nil {
		p.log.Warn("Failed to find Managed-CachingDisabled, using default: %v", err)

		cachingDisabledId = "4135ea2d-6df8-44a3-9df3-4b5a84be39ad"
	}

	allViewerPolicyId, err := p.getManagedOriginRequestPolicyID(ctx, client, "Managed-AllViewerExceptHostHeader")
	if err != nil {
		return "", fmt.Errorf("failed to discover Managed-AllViewerExceptHostHeader: %w", err)
	}

	securityHeadersPolicyId, err := p.ensureSecurityResponseHeadersPolicy(ctx, client)
	if err != nil {
		p.log.Warn("Failed to ensure Security Response Headers Policy, continuing without it: %v", err)
	}

	// Custom cache policy for /_next/image* — keys on url/w/q query strings
	// to avoid size collisions (see C7 in REVIEW.md).
	imageCachePolicyId, err := p.ensureImageCachePolicy(ctx, client)
	if err != nil {
		p.log.Warn("Failed to ensure Image Cache Policy, falling back to CachingOptimized (sizes may collide): %v", err)

		imageCachePolicyId = cachingOptimizedId
	}

	// Custom SSR cache policy that honors origin Cache-Control headers
	// instead of disabling all SSR caching wholesale (see C18 in REVIEW.md).
	ssrCachePolicyId, err := p.ensureSSRCachePolicy(ctx, client)
	if err != nil {
		p.log.Warn("Failed to ensure SSR Cache Policy, falling back to CachingDisabled (no SSR cache): %v", err)

		ssrCachePolicyId = cachingDisabledId
	}

	p.log.Info("Checking for existing CloudFront distribution...")

	var existingDistID string

	dists, err := p.findManagedDistributions(ctx, client, callerRef, domain)
	if err != nil {
		return "", fmt.Errorf("failed to discover distributions: %w", err)
	}

	if len(dists) > 0 {
		existingDistID = dists[0]
	}

	if existingDistID != "" {
		p.log.Info("Existing CloudFront distribution found: %s. Verifying config...", existingDistID)

		getConfig, err := client.GetDistributionConfig(ctx, &cloudfront.GetDistributionConfigInput{
			Id: aws.String(existingDistID),
		})
		if err != nil {
			return "", fmt.Errorf("failed to get distribution config: %w", err)
		}

		distConfig := getConfig.DistributionConfig
		needsUpdate := p.applyDistributionConfig(ctx, distConfig, callerRef, domain, certARN, oacId, lambdaOacId, cachingOptimizedId, cachingDisabledId, ssrCachePolicyId, imageCachePolicyId, allViewerPolicyId, securityHeadersPolicyId, bucketName, functionUrl, imgOptUrl)

		if needsUpdate {
			p.log.Info("CloudFront configuration update required, applying changes...")

			_, err = client.UpdateDistribution(ctx, &cloudfront.UpdateDistributionInput{
				Id:                 aws.String(existingDistID),
				IfMatch:            getConfig.ETag,
				DistributionConfig: distConfig,
			})
			if err != nil {
				return "", fmt.Errorf("failed to update CloudFront distribution: %w", err)
			}

			p.log.Info("CloudFront distribution configuration updated successfully.")
		} else {
			p.log.Info("CloudFront configuration is already up to date.")
		}

		// Re-emit DNS guidance even on update branch so users who re-run
		// `nextdeploy deploy` while their cert is still pending validation
		// continue to see what records they need to add. See C13 in REVIEW.md.
		cfDomain := p.lookupDistributionDomain(ctx, client, existingDistID)
		p.emitDNSGuide(ctx, domain, certARN, cfDomain, certIssued)

		return existingDistID, nil
	}

	p.log.Info("CloudFront distribution not found, creating one (this may take a few minutes to be fully active)...")

	distConfig := &cfTypes.DistributionConfig{}
	p.applyDistributionConfig(ctx, distConfig, callerRef, domain, certARN, oacId, lambdaOacId, cachingOptimizedId, cachingDisabledId, ssrCachePolicyId, imageCachePolicyId, allViewerPolicyId, securityHeadersPolicyId, bucketName, functionUrl, imgOptUrl)

	createOutput, err := client.CreateDistribution(ctx, &cloudfront.CreateDistributionInput{
		DistributionConfig: distConfig,
	})
	if err != nil {
		if strings.Contains(err.Error(), "CNAMEAlreadyExists") {
			return "", fmt.Errorf("CNAME conflict: The domain %s is already associated with another CloudFront distribution. "+
				"Please ensure this domain is not being used by another project in this or another AWS account. "+
				"Error: %w", domain, err)
		}

		return "", fmt.Errorf("failed to create CloudFront distribution: %w", err)
	}

	cfDomain := *createOutput.Distribution.DomainName
	p.log.Info("CloudFront distribution created: %s (%s)", *createOutput.Distribution.Id, cfDomain)
	p.emitDNSGuide(ctx, domain, certARN, cfDomain, certIssued)

	return *createOutput.Distribution.Id, nil
}

// lookupDistributionDomain fetches the *.cloudfront.net domain for an
// existing distribution. Returns "" on any failure (caller treats it as
// "we couldn't enrich the DNS guide with the CF host").
func (p *AWSProvider) lookupDistributionDomain(ctx context.Context, client *cloudfront.Client, distID string) string {
	out, err := client.GetDistribution(ctx, &cloudfront.GetDistributionInput{
		Id: aws.String(distID),
	})
	if err != nil || out.Distribution == nil || out.Distribution.DomainName == nil {
		return ""
	}

	return *out.Distribution.DomainName
}

// emitDNSGuide writes/refreshes dns.md and prints the action-required banner.
// Safe to call from both the create and update branches; no-ops if there is
// no domain or no cert (i.e. the user is on the default cloudfront.net host).
func (p *AWSProvider) emitDNSGuide(ctx context.Context, domain, certARN, cfDomain string, certIssued bool) {
	if domain == "" || certARN == "" {
		return
	}

	acmCfg, err := awsConfig.LoadDefaultConfig(ctx, awsConfig.WithRegion("us-east-1"))
	if err != nil {
		p.log.Warn("Could not load us-east-1 config for DNS guide: %v", err)

		return
	}

	acmClient := acm.NewFromConfig(acmCfg)

	if certIssued {
		p.writeDNSFileCloudFrontOnly(domain, cfDomain)

		return
	}

	p.printDNSValidationRecordsWithCF(ctx, acmClient, certARN, domain, cfDomain)
}

func (p *AWSProvider) applyDistributionConfig(ctx context.Context, dc *cfTypes.DistributionConfig, callerRef, domain, certARN, s3OacId, lambdaOacId, cachingOptimizedId, cachingDisabledId, ssrCachePolicyId, imageCachePolicyId, allViewerPolicyId, securityHeadersPolicyId, bucketName, functionUrl, imgOptUrl string) bool {
	_ = cachingDisabledId // discovered by caller for legacy paths; SSR uses ssrCachePolicyId.
	changed := false

	if dc.CallerReference == nil || *dc.CallerReference == "" {
		dc.CallerReference = aws.String(callerRef)
		changed = true
	}

	if dc.Comment == nil || *dc.Comment != callerRef {
		dc.Comment = aws.String(callerRef)
		changed = true
	}

	if dc.Enabled == nil || !*dc.Enabled {
		dc.Enabled = aws.Bool(true)
		changed = true
	}

	// 1. Handle Domain Aliases.
	if domain != "" {
		if certARN != "" && p.isCertificateIssued(ctx, certARN) {
			// Ensure Aliases.
			found := false

			if dc.Aliases != nil {
				if slices.Contains(dc.Aliases.Items, domain) {
					found = true
				}
			}

			if !found {
				if dc.Aliases == nil {
					dc.Aliases = &cfTypes.Aliases{Items: []string{}, Quantity: aws.Int32(0)}
				}

				dc.Aliases.Items = append(dc.Aliases.Items, domain)
				dc.Aliases.Quantity = aws.Int32(int32Len(len(dc.Aliases.Items)))
				changed = true
			}

			// Ensure Viewer Certificate.
			if dc.ViewerCertificate == nil || dc.ViewerCertificate.ACMCertificateArn == nil || *dc.ViewerCertificate.ACMCertificateArn != certARN {
				dc.ViewerCertificate = &cfTypes.ViewerCertificate{
					ACMCertificateArn:            aws.String(certARN),
					SSLSupportMethod:             cfTypes.SSLSupportMethodSniOnly,
					MinimumProtocolVersion:       cfTypes.MinimumProtocolVersionTLSv122021,
					CloudFrontDefaultCertificate: aws.Bool(false),
				}
				changed = true
			}
		} else {
			// If certificate is not issued yet, we keep the default certificate and NO aliases.
			if dc.ViewerCertificate == nil {
				dc.ViewerCertificate = &cfTypes.ViewerCertificate{
					CloudFrontDefaultCertificate: aws.Bool(true),
				}
				changed = true
			}
			// Important: Don't add aliases yet if the cert isn't ready.
		}
	} else if dc.ViewerCertificate == nil {
		dc.ViewerCertificate = &cfTypes.ViewerCertificate{
			CloudFrontDefaultCertificate: aws.Bool(true),
		}
		changed = true
	}

	// 3. Handle Origins.
	s3OriginId := "S3Assets"
	lambdaOriginId := "LambdaCompute"
	imgOptOriginId := "LambdaImgOpt"
	s3Domain := fmt.Sprintf("%s.s3.%s.amazonaws.com", bucketName, p.cfg.Region)

	var lambdaHost string
	if functionUrl != "" {
		lambdaHost = strings.TrimPrefix(functionUrl, "https://")
		lambdaHost = strings.TrimSuffix(lambdaHost, "/")
	}

	var imgOptHost string
	if imgOptUrl != "" {
		imgOptHost = strings.TrimPrefix(imgOptUrl, "https://")
		imgOptHost = strings.TrimSuffix(imgOptHost, "/")
	}

	expectedOrigins := []cfTypes.Origin{
		{
			Id:                    aws.String(s3OriginId),
			DomainName:            aws.String(s3Domain),
			OriginPath:            aws.String(""),
			OriginAccessControlId: aws.String(s3OacId),
			CustomHeaders:         &cfTypes.CustomHeaders{Quantity: aws.Int32(0)},
			S3OriginConfig: &cfTypes.S3OriginConfig{
				OriginAccessIdentity: aws.String(""),
			},
		},
	}
	if lambdaHost != "" {
		expectedOrigins = append(expectedOrigins, cfTypes.Origin{
			Id:                    aws.String(lambdaOriginId),
			DomainName:            aws.String(lambdaHost),
			OriginPath:            aws.String(""),
			OriginAccessControlId: aws.String(lambdaOacId),
			CustomHeaders:         &cfTypes.CustomHeaders{Quantity: aws.Int32(0)},
			CustomOriginConfig: &cfTypes.CustomOriginConfig{
				HTTPPort:               aws.Int32(80),
				HTTPSPort:              aws.Int32(443),
				OriginProtocolPolicy:   cfTypes.OriginProtocolPolicyHttpsOnly,
				OriginSslProtocols:     &cfTypes.OriginSslProtocols{Quantity: aws.Int32(1), Items: []cfTypes.SslProtocol{cfTypes.SslProtocolTLSv12}},
				OriginReadTimeout:      aws.Int32(p.originReadTimeout()),
				OriginKeepaliveTimeout: aws.Int32(5),
			},
		})
	}

	if imgOptHost != "" {
		expectedOrigins = append(expectedOrigins, cfTypes.Origin{
			Id:                    aws.String(imgOptOriginId),
			DomainName:            aws.String(imgOptHost),
			OriginPath:            aws.String(""),
			OriginAccessControlId: aws.String(lambdaOacId),
			CustomHeaders:         &cfTypes.CustomHeaders{Quantity: aws.Int32(0)},
			CustomOriginConfig: &cfTypes.CustomOriginConfig{
				HTTPPort:               aws.Int32(80),
				HTTPSPort:              aws.Int32(443),
				OriginProtocolPolicy:   cfTypes.OriginProtocolPolicyHttpsOnly,
				OriginSslProtocols:     &cfTypes.OriginSslProtocols{Quantity: aws.Int32(1), Items: []cfTypes.SslProtocol{cfTypes.SslProtocolTLSv12}},
				OriginReadTimeout:      aws.Int32(p.originReadTimeout()),
				OriginKeepaliveTimeout: aws.Int32(5),
			},
		})
	}

	if dc.Origins == nil || int(aws.ToInt32(dc.Origins.Quantity)) != len(expectedOrigins) {
		dc.Origins = &cfTypes.Origins{
			Quantity: aws.Int32(int32Len(len(expectedOrigins))),
			Items:    expectedOrigins,
		}
		changed = true
	} else {
		// Verify each origin host/OAC.
		for i := range dc.Origins.Items {
			origin := &dc.Origins.Items[i]
			for _, expected := range expectedOrigins {
				if *origin.Id == *expected.Id {
					if *origin.DomainName != *expected.DomainName {
						origin.DomainName = expected.DomainName
						changed = true
					}

					if aws.ToString(origin.OriginAccessControlId) != aws.ToString(expected.OriginAccessControlId) {
						origin.OriginAccessControlId = expected.OriginAccessControlId
						changed = true
					}
					// Ensure CustomOriginConfig for Lambda if missing.
					if (*origin.Id == lambdaOriginId || *origin.Id == imgOptOriginId) && origin.CustomOriginConfig == nil {
						origin.CustomOriginConfig = expected.CustomOriginConfig
						changed = true
					}
				}
			}
		}
	}

	// 4. Handle Default Cache Behavior
	//
	// For Lambda-backed SSR we use the custom SSR cache policy which honors
	// origin Cache-Control headers (so the app can opt cacheable responses
	// into edge caching) instead of CachingDisabled which forces every
	// request to hit Lambda. See C18 in REVIEW.md.
	targetOrigin := s3OriginId
	if lambdaHost != "" {
		targetOrigin = lambdaOriginId
	}

	cachePolicy := cachingOptimizedId
	if lambdaHost != "" {
		cachePolicy = ssrCachePolicyId
	}

	var orpId *string
	if lambdaHost != "" {
		orpId = aws.String(allViewerPolicyId)
	}

	allowedMethods := &cfTypes.AllowedMethods{
		Quantity: aws.Int32(2),
		Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
		CachedMethods: &cfTypes.CachedMethods{
			Quantity: aws.Int32(2),
			Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
		},
	}
	if lambdaHost != "" {
		allowedMethods = &cfTypes.AllowedMethods{
			Quantity: aws.Int32(7),
			Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead, cfTypes.MethodOptions, cfTypes.MethodPut, cfTypes.MethodPatch, cfTypes.MethodPost, cfTypes.MethodDelete},
			CachedMethods: &cfTypes.CachedMethods{
				Quantity: aws.Int32(2),
				Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
			},
		}
	}

	if dc.DefaultCacheBehavior == nil {
		dc.DefaultCacheBehavior = &cfTypes.DefaultCacheBehavior{
			TargetOriginId:             aws.String(targetOrigin),
			ViewerProtocolPolicy:       cfTypes.ViewerProtocolPolicyRedirectToHttps,
			CachePolicyId:              aws.String(cachePolicy),
			OriginRequestPolicyId:      orpId,
			AllowedMethods:             allowedMethods,
			FieldLevelEncryptionId:     aws.String(""),
			LambdaFunctionAssociations: &cfTypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
			FunctionAssociations:       &cfTypes.FunctionAssociations{Quantity: aws.Int32(0)},
			ResponseHeadersPolicyId:    aws.String(securityHeadersPolicyId),
		}
		changed = true
	} else {
		dcb := dc.DefaultCacheBehavior
		if *dcb.TargetOriginId != targetOrigin {
			dcb.TargetOriginId = aws.String(targetOrigin)
			changed = true
		}

		if *dcb.CachePolicyId != cachePolicy {
			dcb.CachePolicyId = aws.String(cachePolicy)
			changed = true
		}

		if aws.ToString(dcb.ResponseHeadersPolicyId) != securityHeadersPolicyId {
			dcb.ResponseHeadersPolicyId = aws.String(securityHeadersPolicyId)
			changed = true
		}

		if aws.ToString(dcb.OriginRequestPolicyId) != aws.ToString(orpId) {
			dcb.OriginRequestPolicyId = orpId
			changed = true
		}

		if dcb.AllowedMethods == nil || *dcb.AllowedMethods.Quantity != *allowedMethods.Quantity {
			dcb.AllowedMethods = allowedMethods
			changed = true
		}
	}

	// 5. Handle Cache Behaviors (for static assets when Lambda is active).
	if lambdaHost != "" {
		imageTargetOrigin := s3OriginId
		if imgOptHost != "" {
			imageTargetOrigin = imgOptOriginId
		}

		expectedBehaviors := []cfTypes.CacheBehavior{
			{
				PathPattern:          aws.String("/_next/image*"),
				TargetOriginId:       aws.String(imageTargetOrigin),
				ViewerProtocolPolicy: cfTypes.ViewerProtocolPolicyRedirectToHttps,
				// Custom policy keys on url/w/q so different sizes don't collide
				// (see C7 in REVIEW.md).
				CachePolicyId:         aws.String(imageCachePolicyId),
				OriginRequestPolicyId: orpId,
				SmoothStreaming:       aws.Bool(false),
				Compress:              aws.Bool(true),
				AllowedMethods: &cfTypes.AllowedMethods{
					Quantity: aws.Int32(2),
					Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					CachedMethods: &cfTypes.CachedMethods{
						Quantity: aws.Int32(2),
						Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					},
				},
				FieldLevelEncryptionId:     aws.String(""),
				LambdaFunctionAssociations: &cfTypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
				FunctionAssociations:       &cfTypes.FunctionAssociations{Quantity: aws.Int32(0)},
				ResponseHeadersPolicyId:    aws.String(securityHeadersPolicyId),
			},
			{
				PathPattern:          aws.String("/_next/*"),
				TargetOriginId:       aws.String(s3OriginId),
				ViewerProtocolPolicy: cfTypes.ViewerProtocolPolicyRedirectToHttps,
				CachePolicyId:        aws.String(cachingOptimizedId),
				SmoothStreaming:      aws.Bool(false),
				Compress:             aws.Bool(true),
				AllowedMethods: &cfTypes.AllowedMethods{
					Quantity: aws.Int32(2),
					Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					CachedMethods: &cfTypes.CachedMethods{
						Quantity: aws.Int32(2),
						Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					},
				},
				FieldLevelEncryptionId:     aws.String(""),
				LambdaFunctionAssociations: &cfTypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
				FunctionAssociations:       &cfTypes.FunctionAssociations{Quantity: aws.Int32(0)},
				ResponseHeadersPolicyId:    aws.String(securityHeadersPolicyId),
			},
			{
				PathPattern:          aws.String("/assets/*"),
				TargetOriginId:       aws.String(s3OriginId),
				ViewerProtocolPolicy: cfTypes.ViewerProtocolPolicyRedirectToHttps,
				CachePolicyId:        aws.String(cachingOptimizedId),
				SmoothStreaming:      aws.Bool(false),
				Compress:             aws.Bool(true),
				AllowedMethods: &cfTypes.AllowedMethods{
					Quantity: aws.Int32(2),
					Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					CachedMethods: &cfTypes.CachedMethods{
						Quantity: aws.Int32(2),
						Items:    []cfTypes.Method{cfTypes.MethodGet, cfTypes.MethodHead},
					},
				},
				FieldLevelEncryptionId:     aws.String(""),
				LambdaFunctionAssociations: &cfTypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
				FunctionAssociations:       &cfTypes.FunctionAssociations{Quantity: aws.Int32(0)},
				ResponseHeadersPolicyId:    aws.String(securityHeadersPolicyId),
			},
		}

		if imgOptHost == "" {
			// If no imgOpt URL, we don't intercept /_next/image*.
			expectedBehaviors = expectedBehaviors[1:]
		}

		updateBehaviors := false
		if dc.CacheBehaviors == nil || int(aws.ToInt32(dc.CacheBehaviors.Quantity)) != len(expectedBehaviors) {
			updateBehaviors = true
		} else {
			for i, eb := range expectedBehaviors {
				ab := dc.CacheBehaviors.Items[i]
				if aws.ToString(ab.PathPattern) != aws.ToString(eb.PathPattern) ||
					aws.ToString(ab.TargetOriginId) != aws.ToString(eb.TargetOriginId) ||
					aws.ToString(ab.CachePolicyId) != aws.ToString(eb.CachePolicyId) ||
					aws.ToString(ab.ResponseHeadersPolicyId) != aws.ToString(eb.ResponseHeadersPolicyId) {
					updateBehaviors = true

					break
				}
			}
		}

		if updateBehaviors {
			dc.CacheBehaviors = &cfTypes.CacheBehaviors{
				Quantity: aws.Int32(int32Len(len(expectedBehaviors))),
				Items:    expectedBehaviors,
			}
			changed = true
		}
	} else {
		if dc.CacheBehaviors != nil && aws.ToInt32(dc.CacheBehaviors.Quantity) > 0 {
			dc.CacheBehaviors = &cfTypes.CacheBehaviors{Quantity: aws.Int32(0), Items: []cfTypes.CacheBehavior{}}
			changed = true
		}
	}

	return changed
}

// waitForCloudFrontDeployed polls until a distribution reaches the Deployed
// state. This is required before a DeleteDistribution call can succeed.
func (p *AWSProvider) waitForCloudFrontDeployed(ctx context.Context, client *cloudfront.Client, distributionId string) error {
	maxRetries := 60 // CloudFront disable can take several minutes.
	for range maxRetries {
		out, err := client.GetDistribution(ctx, &cloudfront.GetDistributionInput{
			Id: aws.String(distributionId),
		})
		if err != nil {
			return err
		}

		if out.Distribution != nil && out.Distribution.Status != nil && *out.Distribution.Status == "Deployed" {
			return nil
		}

		p.log.Info("CloudFront distribution %s status: %s — waiting...", distributionId, aws.ToString(out.Distribution.Status))
		time.Sleep(10 * time.Second)
	}

	return fmt.Errorf("timed out waiting for CloudFront distribution %s to reach Deployed state", distributionId)
}

func (p *AWSProvider) InvalidateCache(ctx context.Context, appCfg *cfgTypes.NextDeployConfig) error {
	// 1. Prioritize configured CloudFront ID.
	distId := appCfg.Serverless.CloudFrontId
	if isPlaceholderDistributionID(distId) {
		distId = ""
	}

	if distId == "" {
		// 2. Fallback to discovering the managed distribution.
		bucketName := p.getS3BucketName(appCfg)
		callerRef := "nextdeploy-" + strings.ToLower(bucketName)

		client := cloudfront.NewFromConfig(p.cfg)

		var marker *string
		for {
			listOutput, _ := client.ListDistributions(ctx, &cloudfront.ListDistributionsInput{
				Marker: marker,
			})
			if listOutput != nil && listOutput.DistributionList != nil {
				for _, dist := range listOutput.DistributionList.Items {
					if dist.Comment != nil && *dist.Comment == callerRef {
						distId = *dist.Id

						break
					}
				}
			}

			if distId != "" || listOutput == nil || listOutput.DistributionList == nil || listOutput.DistributionList.NextMarker == nil || *listOutput.DistributionList.NextMarker == "" {
				break
			}

			marker = listOutput.DistributionList.NextMarker
		}
	}

	if distId == "" {
		p.log.Info("No CloudFront distribution found to invalidate.")

		return nil
	}

	return p.invalidateCloudFront(ctx, distId)
}

func (p *AWSProvider) invalidateCloudFront(ctx context.Context, distributionId string) error {
	p.log.Info("Invalidating CloudFront Distribution (%s)...", distributionId)

	client := cloudfront.NewFromConfig(p.cfg)
	callerRef := fmt.Sprintf("nextdeploy-%d", time.Now().UnixNano())

	out, err := client.CreateInvalidation(ctx, &cloudfront.CreateInvalidationInput{
		DistributionId: aws.String(distributionId),
		InvalidationBatch: &cfTypes.InvalidationBatch{
			CallerReference: aws.String(callerRef),
			Paths: &cfTypes.Paths{
				Quantity: aws.Int32(1),
				Items: []string{
					"/*",
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create invalidation: %w", err)
	}

	p.log.Info("CloudFront invalidation triggered successfully.")

	if out != nil && out.Invalidation != nil {
		p.verboseLog("  Invalidation ID: %s (distribution: %s)", aws.ToString(out.Invalidation.Id), distributionId)
	}

	return nil
}

// getManagedCachePolicyID finds a managed CloudFront cache policy by name.
func (p *AWSProvider) getManagedCachePolicyID(ctx context.Context, client *cloudfront.Client, name string) (string, error) {
	var marker *string
	for {
		list, err := client.ListCachePolicies(ctx, &cloudfront.ListCachePoliciesInput{
			Marker: marker,
		})
		if err != nil {
			return "", err
		}

		if list.CachePolicyList != nil {
			for _, item := range list.CachePolicyList.Items {
				if item.CachePolicy != nil && item.CachePolicy.CachePolicyConfig != nil && *item.CachePolicy.CachePolicyConfig.Name == name {
					return *item.CachePolicy.Id, nil
				}
			}

			if list.CachePolicyList.NextMarker == nil || *list.CachePolicyList.NextMarker == "" {
				break
			}

			marker = list.CachePolicyList.NextMarker
		} else {
			break
		}
	}

	return "", fmt.Errorf("managed cache policy %s not found", name)
}

// getManagedOriginRequestPolicyID finds a managed CloudFront origin request
// policy by name.
func (p *AWSProvider) getManagedOriginRequestPolicyID(ctx context.Context, client *cloudfront.Client, name string) (string, error) {
	var marker *string
	for {
		list, err := client.ListOriginRequestPolicies(ctx, &cloudfront.ListOriginRequestPoliciesInput{
			Marker: marker,
		})
		if err != nil {
			return "", err
		}

		if list.OriginRequestPolicyList != nil {
			for _, item := range list.OriginRequestPolicyList.Items {
				if item.OriginRequestPolicy != nil && item.OriginRequestPolicy.OriginRequestPolicyConfig != nil && *item.OriginRequestPolicy.OriginRequestPolicyConfig.Name == name {
					return *item.OriginRequestPolicy.Id, nil
				}
			}

			if list.OriginRequestPolicyList.NextMarker == nil || *list.OriginRequestPolicyList.NextMarker == "" {
				break
			}

			marker = list.OriginRequestPolicyList.NextMarker
		} else {
			break
		}
	}

	return "", fmt.Errorf("managed origin request policy %s not found", name)
}

func (p *AWSProvider) ensureLambdaOACExists(ctx context.Context, client *cloudfront.Client) (string, error) {
	name := "nextdeploy-lambda-oac"

	listOutput, err := client.ListOriginAccessControls(ctx, &cloudfront.ListOriginAccessControlsInput{})
	if err != nil {
		return "", err
	}

	if listOutput.OriginAccessControlList != nil {
		for _, oac := range listOutput.OriginAccessControlList.Items {
			if oac.Name != nil && *oac.Name == name {
				return *oac.Id, nil
			}
		}
	}

	createOutput, err := client.CreateOriginAccessControl(ctx, &cloudfront.CreateOriginAccessControlInput{
		OriginAccessControlConfig: &cfTypes.OriginAccessControlConfig{
			Name:                          aws.String(name),
			OriginAccessControlOriginType: cfTypes.OriginAccessControlOriginTypesLambda,
			SigningBehavior:               cfTypes.OriginAccessControlSigningBehaviorsAlways,
			SigningProtocol:               cfTypes.OriginAccessControlSigningProtocolsSigv4,
		},
	})
	if err != nil {
		return "", err
	}

	return *createOutput.OriginAccessControl.Id, nil
}

func (p *AWSProvider) ensureS3OACExists(ctx context.Context, client *cloudfront.Client) (string, error) {
	name := "nextdeploy-s3-oac"

	listOutput, err := client.ListOriginAccessControls(ctx, &cloudfront.ListOriginAccessControlsInput{})
	if err != nil {
		return "", err
	}

	if listOutput.OriginAccessControlList != nil {
		for _, oac := range listOutput.OriginAccessControlList.Items {
			if oac.Name != nil && *oac.Name == name {
				return *oac.Id, nil
			}
		}
	}

	createOutput, err := client.CreateOriginAccessControl(ctx, &cloudfront.CreateOriginAccessControlInput{
		OriginAccessControlConfig: &cfTypes.OriginAccessControlConfig{
			Name:                          aws.String(name),
			OriginAccessControlOriginType: cfTypes.OriginAccessControlOriginTypesS3,
			SigningBehavior:               cfTypes.OriginAccessControlSigningBehaviorsAlways,
			SigningProtocol:               cfTypes.OriginAccessControlSigningProtocolsSigv4,
		},
	})
	if err != nil {
		return "", err
	}

	return *createOutput.OriginAccessControl.Id, nil
}

// ensureSSRCachePolicy returns the ID of a custom cache policy used as the
// default behavior when a Lambda origin is active. Unlike the AWS-managed
// `Managed-CachingDisabled` policy, this one honors the origin's
// `Cache-Control` headers — so an SSR response with `Cache-Control: public,
// max-age=60` is actually cached at the edge for 60 seconds, while
// uncacheable responses (`no-store`, `private`) still bypass the cache.
//
// Cache key includes all query strings and a small set of headers needed for
// SSR variation (Accept-Language, Cookie). See C18 in REVIEW.md.
func (p *AWSProvider) ensureSSRCachePolicy(ctx context.Context, client *cloudfront.Client) (string, error) {
	const policyName = "NextDeploy-SSR-RespectOriginCC-v1"

	var marker *string
	for {
		list, err := client.ListCachePolicies(ctx, &cloudfront.ListCachePoliciesInput{Marker: marker})
		if err != nil {
			return "", fmt.Errorf("list cache policies: %w", err)
		}

		if list.CachePolicyList != nil {
			for _, item := range list.CachePolicyList.Items {
				if item.CachePolicy != nil && item.CachePolicy.CachePolicyConfig != nil &&
					aws.ToString(item.CachePolicy.CachePolicyConfig.Name) == policyName {
					return aws.ToString(item.CachePolicy.Id), nil
				}
			}

			if list.CachePolicyList.NextMarker == nil || *list.CachePolicyList.NextMarker == "" {
				break
			}

			marker = list.CachePolicyList.NextMarker
		} else {
			break
		}
	}

	p.log.Info("Creating CloudFront cache policy: %s", policyName)

	out, err := client.CreateCachePolicy(ctx, &cloudfront.CreateCachePolicyInput{
		CachePolicyConfig: &cfTypes.CachePolicyConfig{
			Name:       aws.String(policyName),
			Comment:    aws.String("NextDeploy: respects origin Cache-Control for SSR responses"),
			MinTTL:     aws.Int64(0),
			DefaultTTL: aws.Int64(0),        // origin headers decide.
			MaxTTL:     aws.Int64(31536000), // 1 year ceiling.
			ParametersInCacheKeyAndForwardedToOrigin: &cfTypes.ParametersInCacheKeyAndForwardedToOrigin{
				EnableAcceptEncodingGzip:   aws.Bool(true),
				EnableAcceptEncodingBrotli: aws.Bool(true),
				HeadersConfig: &cfTypes.CachePolicyHeadersConfig{
					HeaderBehavior: cfTypes.CachePolicyHeaderBehaviorWhitelist,
					Headers: &cfTypes.Headers{
						Quantity: aws.Int32(2),
						Items:    []string{"Accept-Language", "Authorization"},
					},
				},
				CookiesConfig: &cfTypes.CachePolicyCookiesConfig{
					CookieBehavior: cfTypes.CachePolicyCookieBehaviorAll,
				},
				QueryStringsConfig: &cfTypes.CachePolicyQueryStringsConfig{
					QueryStringBehavior: cfTypes.CachePolicyQueryStringBehaviorAll,
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create cache policy %s: %w", policyName, err)
	}

	return aws.ToString(out.CachePolicy.Id), nil
}

// ensureImageCachePolicy returns the ID of a custom cache policy that keys
// cached responses on the query strings Next.js uses for the image loader
// (`url`, `w`, `q`). Without this, all sizes of the same source image collide
// on a single cached response (see C7 in REVIEW.md).
func (p *AWSProvider) ensureImageCachePolicy(ctx context.Context, client *cloudfront.Client) (string, error) {
	const policyName = "NextDeploy-NextImage-Cache-v1"

	// 1. Look for existing.
	var marker *string
	for {
		list, err := client.ListCachePolicies(ctx, &cloudfront.ListCachePoliciesInput{Marker: marker})
		if err != nil {
			return "", fmt.Errorf("list cache policies: %w", err)
		}

		if list.CachePolicyList != nil {
			for _, item := range list.CachePolicyList.Items {
				if item.CachePolicy != nil && item.CachePolicy.CachePolicyConfig != nil &&
					aws.ToString(item.CachePolicy.CachePolicyConfig.Name) == policyName {
					return aws.ToString(item.CachePolicy.Id), nil
				}
			}

			if list.CachePolicyList.NextMarker == nil || *list.CachePolicyList.NextMarker == "" {
				break
			}

			marker = list.CachePolicyList.NextMarker
		} else {
			break
		}
	}

	// 2. Create.
	p.log.Info("Creating CloudFront cache policy: %s", policyName)

	out, err := client.CreateCachePolicy(ctx, &cloudfront.CreateCachePolicyInput{
		CachePolicyConfig: &cfTypes.CachePolicyConfig{
			Name:       aws.String(policyName),
			Comment:    aws.String("NextDeploy: cache key includes Next.js image loader query strings (url, w, q)"),
			MinTTL:     aws.Int64(0),
			DefaultTTL: aws.Int64(86400),    // 1 day.
			MaxTTL:     aws.Int64(31536000), // 1 year.
			ParametersInCacheKeyAndForwardedToOrigin: &cfTypes.ParametersInCacheKeyAndForwardedToOrigin{
				EnableAcceptEncodingGzip:   aws.Bool(true),
				EnableAcceptEncodingBrotli: aws.Bool(true),
				HeadersConfig: &cfTypes.CachePolicyHeadersConfig{
					HeaderBehavior: cfTypes.CachePolicyHeaderBehaviorNone,
				},
				CookiesConfig: &cfTypes.CachePolicyCookiesConfig{
					CookieBehavior: cfTypes.CachePolicyCookieBehaviorNone,
				},
				QueryStringsConfig: &cfTypes.CachePolicyQueryStringsConfig{
					QueryStringBehavior: cfTypes.CachePolicyQueryStringBehaviorWhitelist,
					QueryStrings: &cfTypes.QueryStringNames{
						Quantity: aws.Int32(3),
						Items:    []string{"url", "w", "q"},
					},
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("create cache policy %s: %w", policyName, err)
	}

	return aws.ToString(out.CachePolicy.Id), nil
}

func (p *AWSProvider) ensureSecurityResponseHeadersPolicy(ctx context.Context, client *cloudfront.Client) (string, error) {
	policyName := "NextDeploy-Strict-Security-Headers-v2"
	p.log.Info("Ensuring CloudFront Response Headers Policy exists: %s", policyName)

	// 1. Check if it exists.
	res, err := client.ListResponseHeadersPolicies(ctx, &cloudfront.ListResponseHeadersPoliciesInput{})
	if err == nil && res.ResponseHeadersPolicyList != nil {
		for _, item := range res.ResponseHeadersPolicyList.Items {
			if item.ResponseHeadersPolicy != nil && item.ResponseHeadersPolicy.ResponseHeadersPolicyConfig != nil && *item.ResponseHeadersPolicy.ResponseHeadersPolicyConfig.Name == policyName {
				return *item.ResponseHeadersPolicy.Id, nil
			}
		}
	}

	// 2. Create it.
	p.log.Info("Creating new strict Response Headers Policy...")

	createRes, err := client.CreateResponseHeadersPolicy(ctx, &cloudfront.CreateResponseHeadersPolicyInput{
		ResponseHeadersPolicyConfig: &cfTypes.ResponseHeadersPolicyConfig{
			Name:    aws.String(policyName),
			Comment: aws.String("NextDeploy strict security headers policy"),
			SecurityHeadersConfig: &cfTypes.ResponseHeadersPolicySecurityHeadersConfig{
				ContentSecurityPolicy: &cfTypes.ResponseHeadersPolicyContentSecurityPolicy{
					ContentSecurityPolicy: aws.String("default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; font-src 'self'; connect-src 'self' https:;"),
					Override:              aws.Bool(true),
				},
				ContentTypeOptions: &cfTypes.ResponseHeadersPolicyContentTypeOptions{
					Override: aws.Bool(true),
				},
				FrameOptions: &cfTypes.ResponseHeadersPolicyFrameOptions{
					FrameOption: cfTypes.FrameOptionsListDeny,
					Override:    aws.Bool(true),
				},
				ReferrerPolicy: &cfTypes.ResponseHeadersPolicyReferrerPolicy{
					ReferrerPolicy: "strict-origin-when-cross-origin",
					Override:       aws.Bool(true),
				},
				StrictTransportSecurity: &cfTypes.ResponseHeadersPolicyStrictTransportSecurity{
					AccessControlMaxAgeSec: aws.Int32(31536000),
					IncludeSubdomains:      aws.Bool(true),
					Preload:                aws.Bool(true),
					Override:               aws.Bool(true),
				},
				XSSProtection: &cfTypes.ResponseHeadersPolicyXSSProtection{
					Protection: aws.Bool(true),
					ModeBlock:  aws.Bool(true),
					Override:   aws.Bool(true),
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create response headers policy: %w", err)
	}

	return *createRes.ResponseHeadersPolicy.Id, nil
}

// int32Len safely narrows a slice length to the int32 the AWS SDK Quantity
// fields expect. Domain/origin/behavior counts can't realistically exceed
// int32, but the explicit bound makes the conversion overflow-safe (gosec G115).
func int32Len(n int) int32 {
	if n < 0 || n > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(n)
}
