package cloudflare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"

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

func (m *queueMock) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		m.mu.Lock()
		defer m.mu.Unlock()

		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/queues"):
			writeEnvelopeArray(w, []map[string]string{{"queue_id": testQueueID, "queue_name": testQueueName}})
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/queues/"+testQueueID+"/consumers"):
			if m.listConsumers404 {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"code": 10000, "message": "not found"}}, "messages": []any{}, "result": nil})

				return
			}

			writeEnvelopeArray(w, m.consumers)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/queues/"+testQueueID+"/consumers"):
			if len(m.consumers) > 0 || m.listConsumers404 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": false, "messages": []any{}, "result": nil,
					"errors": []map[string]any{{"code": 11004, "message": "Queue '" + testQueueName + "' (UUID '" + testQueueID + "') already has a consumer."}},
				})

				return
			}

			m.created++

			writeEnvelopeObject(w, map[string]any{"consumer_id": "new-consumer", "script_name": testWorker, "type": "worker"})
		case r.Method == http.MethodPut && strings.Contains(path, "/queues/"+testQueueID+"/consumers/"):
			id := path[strings.LastIndex(path, "/")+1:]
			m.updated = append(m.updated, id)
			writeEnvelopeObject(w, map[string]any{"consumer_id": id, "script_name": testWorker, "type": "worker"})
		default:
			http.Error(w, "unexpected: "+r.Method+" "+path, http.StatusNotFound)
		}
	}
}

func newQueueTestProvider(t *testing.T, m *queueMock) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(m.handler())
	t.Cleanup(srv.Close)
	client := cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)

	return &CloudflareProvider{
		log:       shared.PackageLogger("test", ""),
		cf:        client,
		accountID: "acc123",
		apiToken:  "test-token-for-state-encryption",
	}
}

var testConsumerCfg = config.CFQueueConsumer{Queue: testQueueName, MaxBatchSize: 10, MaxRetries: 3}

func TestEnsureQueueConsumer_CreatesWhenNone(t *testing.T) {
	m := &queueMock{}

	p := newQueueTestProvider(t, m)
	err := p.ensureQueueConsumer(context.Background(), testWorker, testConsumerCfg)
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if m.created != 1 || len(m.updated) != 0 {
		t.Errorf("created=%d updated=%v, want one create", m.created, m.updated)
	}
}

func TestEnsureQueueConsumer_UpdatesExistingByScriptName(t *testing.T) {
	m := &queueMock{consumers: []map[string]any{{"consumer_id": testConsumerID, "script_name": testWorker, "type": "worker"}}}

	p := newQueueTestProvider(t, m)
	err := p.ensureQueueConsumer(context.Background(), testWorker, testConsumerCfg)
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if m.created != 0 || len(m.updated) != 1 || m.updated[0] != testConsumerID {
		t.Errorf("created=%d updated=%v, want update of %s", m.created, m.updated, testConsumerID)
	}
}

// The list response names the worker `script`, not `script_name`. Before the
// fix the lookup missed it, the create hit 11004 and the deploy failed.
func TestEnsureQueueConsumer_UpdatesExistingByScriptField(t *testing.T) {
	m := &queueMock{consumers: []map[string]any{{"consumer_id": testConsumerID, "script": testWorker, "type": "worker"}}}

	p := newQueueTestProvider(t, m)
	err := p.ensureQueueConsumer(context.Background(), testWorker, testConsumerCfg)
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if m.created != 0 || len(m.updated) != 1 || m.updated[0] != testConsumerID {
		t.Errorf("created=%d updated=%v, want update of %s", m.created, m.updated, testConsumerID)
	}
}

// The consumer list fails, so the lookup finds nothing and the create hits
// 11004. The consumer ID recorded on an earlier deploy gets it updated.
func TestEnsureQueueConsumer_RecoversFromStateWhenListFails(t *testing.T) {
	t.Chdir(t.TempDir())

	m := &queueMock{listConsumers404: true}
	p := newQueueTestProvider(t, m)

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(cfstate.Record{Kind: "queue_consumer", Name: testQueueName + ":" + testWorker, ID: testQueueID + "/" + testConsumerID})

	if err := cfstate.Save(p.cfStatePath(), manifest, key); err != nil {
		t.Fatal(err)
	}

	if err := p.ensureQueueConsumer(context.Background(), testWorker, testConsumerCfg); err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if len(m.updated) != 1 || m.updated[0] != testConsumerID {
		t.Errorf("updated=%v, want update of %s from recorded state", m.updated, testConsumerID)
	}
}

// Another worker owns the queue: fail, and say which worker.
func TestEnsureQueueConsumer_OtherWorkerOwnsQueue(t *testing.T) {
	m := &queueMock{consumers: []map[string]any{{"consumer_id": "other", "script_name": "someone-else", "type": "worker"}}}
	p := newQueueTestProvider(t, m)

	err := p.ensureQueueConsumer(context.Background(), testWorker, testConsumerCfg)
	if err == nil {
		t.Fatal("expected an error when another worker consumes the queue")
	}

	if !strings.Contains(err.Error(), `already consumed by worker "someone-else"`) {
		t.Errorf("error should name the other worker, got: %v", err)
	}

	if len(m.updated) != 0 {
		t.Errorf("must not take over another worker's consumer, updated=%v", m.updated)
	}
}
