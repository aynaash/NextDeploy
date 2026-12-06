package cloudflare

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
)

const (
	testQueueName  = "app-jobs"
	testQueueID    = "q-123"
	testWorker     = "app-production"
	testConsumerID = "c-456"
)

// queueMock serves the queue list and the consumer list/create/update
// endpoints. Like the real API, a queue accepts one worker consumer: creating
// a second one fails with error 11004.
type queueMock struct {
	mu sync.Mutex
	// consumers returned by GET .../consumers; each entry is raw JSON fields.
	consumers []map[string]any
	// listConsumers404 makes the consumer list fail with 404.
	listConsumers404 bool
	created          int
	updated          []string // consumer IDs PUT to.
}

func newQueueMock(consumers []map[string]any, listConsumers404 bool) *queueMock {
	return &queueMock{mu: sync.Mutex{}, consumers: consumers, listConsumers404: listConsumers404, created: 0, updated: nil}
}

func (m *queueMock) handler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, req *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()

		consumersPath := "/queues/" + testQueueID + "/consumers"

		path := req.URL.Path
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(path, "/queues"):
			writeFakeCFResult(t, writer, []map[string]string{{"queue_id": testQueueID, "queue_name": testQueueName}})
		case req.Method == http.MethodGet && strings.HasSuffix(path, consumersPath):
			if m.listConsumers404 {
				writeFakeCFError(t, writer, http.StatusNotFound, "not found")

				return
			}

			writeFakeCFResult(t, writer, m.consumers)
		case req.Method == http.MethodPost && strings.HasSuffix(path, consumersPath):
			m.createConsumer(t, writer)
		case req.Method == http.MethodPut && strings.Contains(path, consumersPath+"/"):
			consumerID := path[strings.LastIndex(path, "/")+1:]
			m.updated = append(m.updated, consumerID)
			writeFakeCFResult(t, writer, map[string]any{"consumer_id": consumerID, "script_name": testWorker, "type": "worker"})
		default:
			writeFakeCFError(t, writer, http.StatusNotFound, "unexpected: "+req.Method+" "+path)
		}
	}
}

// createConsumer mimics the real API: a queue that already has a worker
// consumer rejects a second one with error 11004. Callers hold m.mu.
func (m *queueMock) createConsumer(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	if len(m.consumers) > 0 || m.listConsumers404 {
		writeFakeCFErrorWithCode(t, writer, http.StatusBadRequest, 11004,
			"Queue '"+testQueueName+"' (UUID '"+testQueueID+"') already has a consumer.")

		return
	}

	m.created++

	writeFakeCFResult(t, writer, map[string]any{"consumer_id": "new-consumer", "script_name": testWorker, "type": "worker"})
}

func newQueueTestProvider(t *testing.T, mock *queueMock) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(mock.handler(t))
	t.Cleanup(srv.Close)

	prov := newOfflineCFTestProvider()
	prov.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)
	prov.apiToken = "test-token-for-state-encryption"

	return prov
}

func testConsumerConfig() config.CFQueueConsumer {
	return config.CFQueueConsumer{
		Queue: testQueueName, MaxRetries: 3, MaxBatchSize: 10, MaxBatchTimeout: 0,
		MaxConcurrency: 0, RetryDelay: 0, DeadLetterQueue: "",
	}
}

func TestEnsureQueueConsumer_CreatesWhenNone(t *testing.T) {
	mock := newQueueMock(nil, false)
	prov := newQueueTestProvider(t, mock)

	err := prov.ensureQueueConsumer(context.Background(), testWorker, testConsumerConfig())
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if mock.created != 1 || len(mock.updated) != 0 {
		t.Errorf("created=%d updated=%v, want one create", mock.created, mock.updated)
	}
}

func TestEnsureQueueConsumer_UpdatesExistingByScriptName(t *testing.T) {
	mock := newQueueMock([]map[string]any{{"consumer_id": testConsumerID, "script_name": testWorker, "type": "worker"}}, false)
	prov := newQueueTestProvider(t, mock)

	err := prov.ensureQueueConsumer(context.Background(), testWorker, testConsumerConfig())
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if mock.created != 0 || len(mock.updated) != 1 || mock.updated[0] != testConsumerID {
		t.Errorf("created=%d updated=%v, want update of %s", mock.created, mock.updated, testConsumerID)
	}
}

// The list response names the worker `script`, not `script_name`. Before the
// fix the lookup missed it, the create hit 11004 and the deploy failed.
func TestEnsureQueueConsumer_UpdatesExistingByScriptField(t *testing.T) {
	mock := newQueueMock([]map[string]any{{"consumer_id": testConsumerID, "script": testWorker, "type": "worker"}}, false)
	prov := newQueueTestProvider(t, mock)

	err := prov.ensureQueueConsumer(context.Background(), testWorker, testConsumerConfig())
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if mock.created != 0 || len(mock.updated) != 1 || mock.updated[0] != testConsumerID {
		t.Errorf("created=%d updated=%v, want update of %s", mock.created, mock.updated, testConsumerID)
	}
}

// The consumer list fails, so the lookup finds nothing and the create hits
// 11004. The consumer ID recorded on an earlier deploy gets it updated.
func TestEnsureQueueConsumer_RecoversFromStateWhenListFails(t *testing.T) {
	useTempStateDir(t)

	mock := newQueueMock(nil, true)
	prov := newQueueTestProvider(t, mock)

	key, err := prov.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(stateRecordForTest("queue_consumer", testQueueName+":"+testWorker, testQueueID+"/"+testConsumerID)))

	err = cfstate.Save(prov.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	err = prov.ensureQueueConsumer(context.Background(), testWorker, testConsumerConfig())
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if len(mock.updated) != 1 || mock.updated[0] != testConsumerID {
		t.Errorf("updated=%v, want update of %s from recorded state", mock.updated, testConsumerID)
	}
}

// Another worker owns the queue: fail, and say which worker.
func TestEnsureQueueConsumer_OtherWorkerOwnsQueue(t *testing.T) {
	mock := newQueueMock([]map[string]any{{"consumer_id": "other", "script_name": "someone-else", "type": "worker"}}, false)
	prov := newQueueTestProvider(t, mock)

	err := prov.ensureQueueConsumer(context.Background(), testWorker, testConsumerConfig())
	if err == nil {
		t.Fatal("expected an error when another worker consumes the queue")
	}

	if !strings.Contains(err.Error(), `already consumed by worker "someone-else"`) {
		t.Errorf("error should name the other worker, got: %v", err)
	}

	if len(mock.updated) != 0 {
		t.Errorf("must not take over another worker's consumer, updated=%v", mock.updated)
	}
}
