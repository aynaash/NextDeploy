// Command revalidator is the Lambda that turns revalidation messages from SQS
// into CloudFront invalidations, expanding cache tags into paths via the
// isr-tag-map.json stored in the cache bucket. Next.js itself never writes to
// the queue: the app's bridge (internal/packaging/runtime/bridge.js) enqueues
// one message per authenticated POST to /_nextdeploy/revalidate.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// tagMapKey is the cache-bucket object nextcore.BuildTagMap writes.
const tagMapKey = "isr-tag-map.json"

// RevalidateMessage is the SQS message body bridge.js handleRevalidate sends
// for a POST to /_nextdeploy/revalidate: {tag?, path?}, at least one set.
type RevalidateMessage struct {
	Tag  string `json:"tag"`  // e.g. "post-123".
	Path string `json:"path"` // e.g. "/blog/my-post".
}

// TagPathMap matches what's built by nextcore.BuildTagMap.
type TagPathMap struct {
	Tags      map[string][]string `json:"tags"`
	Intervals map[string]int      `json:"intervals"`
}

// objectGetter is the slice of the S3 client the revalidator uses.
type objectGetter interface {
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// invalidationCreator is the slice of the CloudFront client the revalidator
// uses.
type invalidationCreator interface {
	CreateInvalidation(
		ctx context.Context, params *cloudfront.CreateInvalidationInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateInvalidationOutput, error)
}

// revalidator holds the Lambda's clients, settings and the tag map cached
// across warm invocations.
type revalidator struct {
	s3             objectGetter
	cdn            invalidationCreator
	distributionID string
	bucketName     string

	mu        sync.Mutex
	tagMap    TagPathMap
	cachedMap bool
}

func newRevalidator(awsCfg *aws.Config) *revalidator {
	return &revalidator{
		s3:             s3.NewFromConfig(*awsCfg),
		cdn:            cloudfront.NewFromConfig(*awsCfg),
		distributionID: os.Getenv("DISTRIBUTION_ID"),
		bucketName:     os.Getenv("CACHE_BUCKET"),
		mu:             sync.Mutex{},
		tagMap:         TagPathMap{Tags: nil, Intervals: nil},
		cachedMap:      false,
	}
}

// loadTagMap fetches the tag map once and serves it from memory afterwards.
// Failures are not cached, so the next invocation retries.
func (r *revalidator) loadTagMap(ctx context.Context) (TagPathMap, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cachedMap {
		return r.tagMap, nil
	}

	fmt.Printf("Loading %s from bucket %s\n", tagMapKey, r.bucketName)

	resp, err := r.s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(r.bucketName),
		Key:    aws.String(tagMapKey),
	})
	if err != nil {
		fmt.Printf("Tag map not found or accessible: %v\n", err)

		return TagPathMap{Tags: nil, Intervals: nil}, fmt.Errorf("get %s: %w", tagMapKey, err)
	}

	defer closeBody(resp.Body)

	parsed, err := decodeTagMap(resp.Body)
	if err != nil {
		return TagPathMap{Tags: nil, Intervals: nil}, err
	}

	r.tagMap = parsed
	r.cachedMap = true

	return parsed, nil
}

// decodeTagMap reads and parses a tag map document.
func decodeTagMap(reader io.Reader) (TagPathMap, error) {
	var parsed TagPathMap

	data, err := io.ReadAll(reader)
	if err != nil {
		return parsed, fmt.Errorf("read %s: %w", tagMapKey, err)
	}

	err = json.Unmarshal(data, &parsed)
	if err != nil {
		return TagPathMap{Tags: nil, Intervals: nil}, fmt.Errorf("parse %s: %w", tagMapKey, err)
	}

	return parsed, nil
}

// closeBody closes a fully-read response body; a failure is only logged.
func closeBody(body io.Closer) {
	err := body.Close()
	if err != nil {
		fmt.Printf("Failed to close tag map body: %v\n", err)
	}
}

// collectPaths returns the unique set of paths to invalidate for a batch of
// SQS record bodies, expanding tags via the provided map. Pure: no AWS, no
// globals — the seam that makes the handler's branching testable.
func collectPaths(bodies []string, tagMap TagPathMap) []string {
	pathsToInvalidate := map[string]struct{}{}

	for _, body := range bodies {
		var msg RevalidateMessage

		err := json.Unmarshal([]byte(body), &msg)
		if err != nil {
			fmt.Printf("Failed to unmarshal SQS record body: %s\n", body)

			continue
		}

		for _, path := range messagePaths(msg, tagMap) {
			// CloudFront refuses the whole invalidation for one path that
			// doesn't start with "/", and SQS would then redeliver the batch
			// until the dead-letter limit: drop the bad path, keep the rest.
			if !strings.HasPrefix(path, "/") {
				fmt.Printf("Skipping invalid path %q: CloudFront paths start with /\n", path)

				continue
			}

			pathsToInvalidate[path] = struct{}{}
		}
	}

	paths := make([]string, 0, len(pathsToInvalidate))
	for path := range pathsToInvalidate {
		paths = append(paths, path)
	}

	return paths
}

// messagePaths returns the explicit path of msg (if any) plus every path its
// tag maps to.
func messagePaths(msg RevalidateMessage, tagMap TagPathMap) []string {
	var paths []string

	if msg.Path != "" {
		paths = append(paths, msg.Path)
	}

	if msg.Tag != "" {
		// Indexing a nil map is safe and yields nothing.
		paths = append(paths, tagMap.Tags[msg.Tag]...)
	}

	return paths
}

func (r *revalidator) handle(ctx context.Context, sqsEvent events.SQSEvent) error {
	// 1. Load tag map from S3. On error we still fall back to msg.Path.
	tagMap, err := r.loadTagMap(ctx)
	if err != nil {
		fmt.Printf("Continuing without tag map: %v\n", err)
	}

	// 2. Collect unique paths across all SQS messages.
	bodies := make([]string, 0, len(sqsEvent.Records))
	for i := range sqsEvent.Records {
		bodies = append(bodies, sqsEvent.Records[i].Body)
	}

	paths := collectPaths(bodies, tagMap)

	if len(paths) == 0 {
		return nil
	}

	fmt.Printf("Invalidating %d paths: %v\n", len(paths), paths)

	// 3. Invalidate only affected paths.
	return r.invalidatePaths(ctx, paths)
}

func (r *revalidator) invalidatePaths(ctx context.Context, paths []string) error {
	// Bound the conversion so a pathological path count can't overflow int32
	// (gosec G115). Invalidation batches are tiny in practice.
	quantity := int32(min(len(paths), math.MaxInt32))
	req := &cloudfront.CreateInvalidationInput{
		DistributionId: aws.String(r.distributionID),
		InvalidationBatch: &types.InvalidationBatch{
			CallerReference: aws.String(uuid.New().String()),
			Paths: &types.Paths{
				Quantity: aws.Int32(quantity),
				Items:    paths,
			},
		},
	}

	_, err := r.cdn.CreateInvalidation(ctx, req)
	if err != nil {
		fmt.Printf("Failed to create invalidation: %v\n", err)

		return fmt.Errorf("create CloudFront invalidation: %w", err)
	}

	return nil
}

func main() {
	awsCfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		fmt.Printf("Error loading AWS config: %v\n", err)
	}

	lambda.Start(newRevalidator(&awsCfg).handle)
}
