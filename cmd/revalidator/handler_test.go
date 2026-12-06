package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

var (
	errS3Down = errors.New("s3 down")
	errCFDown = errors.New("cloudfront down")
	errRead   = errors.New("read failed")
	errClose  = errors.New("close failed")
)

type fakeS3 struct {
	body  string
	err   error
	body2 io.ReadCloser // when set, returned instead of body.
	calls int
	input *s3.GetObjectInput
}

func (f *fakeS3) GetObject(
	_ context.Context, params *s3.GetObjectInput, _ ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	f.calls++
	f.input = params

	if f.err != nil {
		return nil, f.err
	}

	out := &s3.GetObjectOutput{}
	out.Body = io.NopCloser(strings.NewReader(f.body))

	if f.body2 != nil {
		out.Body = f.body2
	}

	return out, nil
}

type fakeCF struct {
	err   error
	calls int
	input *cloudfront.CreateInvalidationInput
}

func (f *fakeCF) CreateInvalidation(
	_ context.Context, params *cloudfront.CreateInvalidationInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateInvalidationOutput, error) {
	f.calls++
	f.input = params

	if f.err != nil {
		return nil, f.err
	}

	return &cloudfront.CreateInvalidationOutput{}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errRead }

func (errReader) Close() error { return nil }

type closeErrBody struct{ io.Reader }

func (closeErrBody) Close() error { return errClose }

func newTestRevalidator(store *fakeS3, cdn *fakeCF) *revalidator {
	return &revalidator{
		s3:             store,
		cdn:            cdn,
		distributionID: "DIST",
		bucketName:     "bucket",
		mu:             sync.Mutex{},
		tagMap:         emptyTagMap(),
		cachedMap:      false,
	}
}

func sqsEvent(bodies ...string) events.SQSEvent {
	var event events.SQSEvent
	for _, body := range bodies {
		event.Records = append(event.Records, events.SQSMessage{Body: body})
	}

	return event
}

func newFakeS3(body string) *fakeS3 {
	return &fakeS3{body: body, err: nil, body2: nil, calls: 0, input: nil}
}

func newFakeCF() *fakeCF {
	return &fakeCF{err: nil, calls: 0, input: nil}
}

func TestLoadTagMap_CachesAfterSuccess(t *testing.T) {
	store := newFakeS3(`{"tags":{"t":["/x"]}}`)
	rev := newTestRevalidator(store, newFakeCF())

	for range 2 {
		got, err := rev.loadTagMap(context.Background())
		if err != nil {
			t.Fatalf("loadTagMap: %v", err)
		}

		if len(got.Tags["t"]) != 1 {
			t.Errorf("tags = %v", got.Tags)
		}
	}

	if store.calls != 1 {
		t.Errorf("GetObject called %d times, want 1 (cached)", store.calls)
	}

	if aws.ToString(store.input.Bucket) != "bucket" || aws.ToString(store.input.Key) != tagMapKey {
		t.Errorf("GetObject input = %+v", store.input)
	}
}

func TestLoadTagMap_Errors(t *testing.T) {
	tests := []struct {
		name  string
		store *fakeS3
		want  error
	}{
		{name: "get fails", store: &fakeS3{body: "", err: errS3Down, body2: nil, calls: 0, input: nil}, want: errS3Down},
		{name: "read fails", store: &fakeS3{body: "", err: nil, body2: errReader{}, calls: 0, input: nil}, want: errRead},
		{name: "bad json", store: newFakeS3("{nope"), want: nil},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			rev := newTestRevalidator(testCase.store, newFakeCF())

			_, err := rev.loadTagMap(context.Background())
			if err == nil {
				t.Fatal("expected error")
			}

			if testCase.want != nil && !errors.Is(err, testCase.want) {
				t.Errorf("err = %v, want %v", err, testCase.want)
			}

			// Failures are not cached: the next call tries again.
			_, err = rev.loadTagMap(context.Background())
			if err == nil || testCase.store.calls != 2 {
				t.Errorf("second call: err=%v calls=%d, want retry", err, testCase.store.calls)
			}
		})
	}
}

func TestLoadTagMap_CloseErrorIsNotFatal(t *testing.T) {
	store := newFakeS3("")
	store.body2 = closeErrBody{Reader: strings.NewReader(`{"tags":{}}`)}

	_, err := newTestRevalidator(store, newFakeCF()).loadTagMap(context.Background())
	if err != nil {
		t.Errorf("close error should only be logged, got %v", err)
	}
}

func TestHandle_InvalidatesExpandedPaths(t *testing.T) {
	cdn := newFakeCF()
	rev := newTestRevalidator(newFakeS3(`{"tags":{"t":["/x","/y"]}}`), cdn)

	err := rev.handle(context.Background(), sqsEvent(`{"tag":"t"}`, `{"path":"/a"}`))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}

	if cdn.calls != 1 {
		t.Fatalf("CreateInvalidation calls = %d, want 1", cdn.calls)
	}

	batch := cdn.input.InvalidationBatch
	if aws.ToString(cdn.input.DistributionId) != "DIST" || aws.ToInt32(batch.Paths.Quantity) != 3 {
		t.Errorf("invalidation input = %+v / %+v", cdn.input, batch.Paths)
	}

	if aws.ToString(batch.CallerReference) == "" {
		t.Error("caller reference must be set")
	}
}

func TestHandle_NothingToInvalidate(t *testing.T) {
	cdn := newFakeCF()

	err := newTestRevalidator(newFakeS3(`{}`), cdn).handle(context.Background(), sqsEvent(`{bad`))
	if err != nil || cdn.calls != 0 {
		t.Errorf("handle = %v with %d invalidations, want nil and 0", err, cdn.calls)
	}
}

func TestHandle_FallsBackToPathsWithoutTagMap(t *testing.T) {
	cdn := newFakeCF()
	store := &fakeS3{body: "", err: errS3Down, body2: nil, calls: 0, input: nil}

	err := newTestRevalidator(store, cdn).handle(context.Background(), sqsEvent(`{"tag":"t","path":"/a"}`))
	if err != nil {
		t.Fatalf("handle: %v", err)
	}

	if cdn.calls != 1 || aws.ToInt32(cdn.input.InvalidationBatch.Paths.Quantity) != 1 {
		t.Errorf("expected one invalidation of /a, got %d calls", cdn.calls)
	}
}

func TestHandle_InvalidationErrorPropagates(t *testing.T) {
	cdn := newFakeCF()
	cdn.err = errCFDown

	err := newTestRevalidator(newFakeS3(`{}`), cdn).handle(context.Background(), sqsEvent(`{"path":"/a"}`))
	if !errors.Is(err, errCFDown) {
		t.Errorf("err = %v, want errCFDown", err)
	}
}

func TestMessagePaths(t *testing.T) {
	tags := tagMapOf(map[string][]string{"t": {"/x"}})

	tests := []struct {
		name string
		msg  RevalidateMessage
		want int
	}{
		{name: "empty", msg: RevalidateMessage{Tag: "", Path: ""}, want: 0},
		{name: "path", msg: RevalidateMessage{Tag: "", Path: "/a"}, want: 1},
		{name: "tag", msg: RevalidateMessage{Tag: "t", Path: ""}, want: 1},
		{name: "both", msg: RevalidateMessage{Tag: "t", Path: "/a"}, want: 2},
		{name: "unknown tag", msg: RevalidateMessage{Tag: "nope", Path: ""}, want: 0},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := messagePaths(testCase.msg, tags); len(got) != testCase.want {
				t.Errorf("messagePaths() = %v, want %d paths", got, testCase.want)
			}
		})
	}
}

func TestDecodeTagMap(t *testing.T) {
	got, err := decodeTagMap(strings.NewReader(`{"tags":{"a":["/a"]},"intervals":{"a":30}}`))
	if err != nil || got.Intervals["a"] != 30 {
		t.Errorf("decodeTagMap = %+v, %v", got, err)
	}
}

func TestNewRevalidator_ReadsEnv(t *testing.T) {
	t.Setenv("DISTRIBUTION_ID", "E123")
	t.Setenv("CACHE_BUCKET", "cache-bucket")

	rev := newRevalidator(&aws.Config{Region: "us-east-1"})
	if rev.distributionID != "E123" || rev.bucketName != "cache-bucket" || rev.s3 == nil || rev.cdn == nil {
		t.Errorf("newRevalidator = %+v", rev)
	}
}
