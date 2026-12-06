package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/queues"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// queueAPIFake serves the queue and consumer endpoints with switchable
// failures. queues maps queue name → ID; consumers maps queue ID → consumer
// objects (raw JSON fields).
type queueAPIFake struct {
	mu             sync.Mutex
	queues         map[string]string
	consumers      map[string][]map[string]any
	listStatus     int // non-zero: queue list fails with this status.
	createStatus   int // non-zero: queue create fails with this status.
	consumerCode   int // non-zero: consumer create fails (400) with this CF error code.
	deleteStatus   int // non-zero: consumer delete fails with this status.
	createdQueues  []string
	createdForWho  []string // script names of created consumers.
	deletedTargets []string // "<queueID>/<consumerID>" deleted.
}

func newQueueAPIFake(queueIDs map[string]string, consumers map[string][]map[string]any) *queueAPIFake {
	return &queueAPIFake{
		mu:             sync.Mutex{},
		queues:         queueIDs,
		consumers:      consumers,
		listStatus:     0,
		createStatus:   0,
		consumerCode:   0,
		deleteStatus:   0,
		createdQueues:  nil,
		createdForWho:  nil,
		deletedTargets: nil,
	}
}

func (f *queueAPIFake) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	segments := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	// Paths look like accounts/<acc>/queues[/<queueID>/consumers[/<consumerID>]].
	switch {
	case len(segments) == 3 && req.Method == http.MethodGet:
		f.serveQueueList(writer)
	case len(segments) == 3 && req.Method == http.MethodPost:
		f.serveQueueCreate(writer, req)
	case len(segments) == 5 && req.Method == http.MethodGet:
		writeEnvelopeArray(writer, f.consumers[segments[3]])
	case len(segments) == 5 && req.Method == http.MethodPost:
		f.serveConsumerCreate(writer, req)
	case len(segments) == 6 && req.Method == http.MethodPut:
		writeEnvelopeObject(writer, map[string]any{"consumer_id": segments[5]})
	case len(segments) == 6 && req.Method == http.MethodDelete:
		if f.deleteStatus != 0 {
			writeApplySliceJSON(writer, f.deleteStatus, applySliceErrorEnvelope(f.deleteStatus, "delete failed"))

			return
		}

		f.deletedTargets = append(f.deletedTargets, segments[3]+"/"+segments[5])

		writeEnvelopeObject(writer, map[string]any{})
	default:
		writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(7003, "no route"))
	}
}

func (f *queueAPIFake) serveQueueList(writer http.ResponseWriter) {
	if f.listStatus != 0 {
		writeApplySliceJSON(writer, f.listStatus, applySliceErrorEnvelope(f.listStatus, "list failed"))

		return
	}

	list := make([]map[string]string, 0, len(f.queues))
	for name, queueID := range f.queues {
		list = append(list, map[string]string{"queue_id": queueID, "queue_name": name})
	}

	writeEnvelopeArray(writer, list)
}

func (f *queueAPIFake) serveQueueCreate(writer http.ResponseWriter, req *http.Request) {
	if f.createStatus != 0 {
		writeApplySliceJSON(writer, f.createStatus, applySliceErrorEnvelope(f.createStatus, "create failed"))

		return
	}

	var body struct {
		QueueName string `json:"queue_name"`
	}

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.createdQueues = append(f.createdQueues, body.QueueName)
	writeEnvelopeObject(writer, map[string]any{"queue_id": "new-" + body.QueueName, "queue_name": body.QueueName})
}

func (f *queueAPIFake) serveConsumerCreate(writer http.ResponseWriter, req *http.Request) {
	if f.consumerCode != 0 {
		writeApplySliceJSON(writer, http.StatusBadRequest, applySliceErrorEnvelope(f.consumerCode, "consumer rejected"))

		return
	}

	var body struct {
		ScriptName string `json:"script_name"`
	}

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.createdForWho = append(f.createdForWho, body.ScriptName)
	writeEnvelopeObject(writer, map[string]any{"consumer_id": "c-new", "script_name": body.ScriptName, "type": "worker"})
}

func (f *queueAPIFake) snapshot() (createdQueues, createdFor, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.createdQueues...),
		append([]string(nil), f.createdForWho...),
		append([]string(nil), f.deletedTargets...)
}

// queueTestConsumer is a CFQueueConsumer with every field spelled out.
func queueTestConsumer(queue, dlq string) config.CFQueueConsumer {
	return config.CFQueueConsumer{
		Queue:           queue,
		MaxRetries:      0,
		MaxBatchSize:    0,
		MaxBatchTimeout: 0,
		MaxConcurrency:  0,
		RetryDelay:      0,
		DeadLetterQueue: dlq,
	}
}

func TestEnsureQueue(t *testing.T) {
	t.Run("existing queue is reused", func(t *testing.T) {
		fake := newQueueAPIFake(map[string]string{"jobs": "q-1"}, nil)
		provider := newApplySliceServerProvider(t, fake)

		queueID, err := provider.ensureQueue(context.Background(), "jobs")
		if err != nil || queueID != "q-1" {
			t.Fatalf("got %q, %v; want q-1", queueID, err)
		}

		if created, _, _ := fake.snapshot(); len(created) != 0 {
			t.Fatalf("an existing queue must not be recreated: %v", created)
		}
	})

	t.Run("missing queue is created and marked", func(t *testing.T) {
		fake := newQueueAPIFake(map[string]string{}, nil)
		provider := newApplySliceServerProvider(t, fake)
		provider.provisioned = newResourceMap()

		queueID, err := provider.ensureQueue(context.Background(), "jobs")
		if err != nil || queueID != "new-jobs" {
			t.Fatalf("got %q, %v; want new-jobs", queueID, err)
		}

		if !provider.provisioned.created["queue:jobs"] {
			t.Fatal("a created queue must be marked as created this run")
		}
	})

	t.Run("list failure", func(t *testing.T) {
		fake := newQueueAPIFake(nil, nil)
		fake.listStatus = http.StatusForbidden
		provider := newApplySliceServerProvider(t, fake)

		_, err := provider.ensureQueue(context.Background(), "jobs")
		if err == nil || !strings.Contains(err.Error(), "list queues: page queues") {
			t.Fatalf("expected a wrapped list error, got %v", err)
		}
	})

	t.Run("create failure", func(t *testing.T) {
		fake := newQueueAPIFake(map[string]string{}, nil)
		fake.createStatus = http.StatusBadRequest
		provider := newApplySliceServerProvider(t, fake)

		_, err := provider.ensureQueue(context.Background(), "jobs")
		if err == nil || !strings.Contains(err.Error(), `create queue "jobs"`) {
			t.Fatalf("expected a create error, got %v", err)
		}
	})
}

func TestFindQueueID_NotFoundListIsAbsent(t *testing.T) {
	fake := newQueueAPIFake(nil, nil)
	fake.listStatus = http.StatusNotFound
	provider := newApplySliceServerProvider(t, fake)

	queueID, err := provider.findQueueID(context.Background(), "jobs")
	if err != nil || queueID != "" {
		t.Fatalf("a 404 list means no queue: got %q, %v", queueID, err)
	}
}

func TestResolveQueueConsumerTargets(t *testing.T) {
	queueIDs := map[string]string{"jobs": "q-1", "jobs-dlq": "q-2"}
	cases := []struct {
		name     string
		consumer config.CFQueueConsumer
		wantID   string
		wantErr  error
		wantText string
	}{
		{"queue only", queueTestConsumer("jobs", ""), "q-1", nil, ""},
		{"queue with dlq", queueTestConsumer("jobs", "jobs-dlq"), "q-1", nil, ""},
		{
			"missing queue", queueTestConsumer("absent", ""), "", errQueueConsumerQueueMissing,
			`consumer for queue "absent": queue does not exist (declare it under cloudflare.resources.queues)`,
		},
		{
			"missing dlq", queueTestConsumer("jobs", "absent-dlq"), "", errQueueConsumerDLQMissing,
			`consumer for queue "jobs": dead_letter_queue "absent-dlq" does not exist ` +
				`(declare it under cloudflare.resources.queues)`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			provider := newApplySliceServerProvider(t, newQueueAPIFake(queueIDs, nil))

			queueID, err := provider.resolveQueueConsumerTargets(context.Background(), &testCase.consumer)
			if testCase.wantErr != nil {
				if !errors.Is(err, testCase.wantErr) || err.Error() != testCase.wantText {
					t.Fatalf("got %v, want %q", err, testCase.wantText)
				}

				return
			}

			if err != nil || queueID != testCase.wantID {
				t.Fatalf("got %q, %v; want %q", queueID, err, testCase.wantID)
			}
		})
	}
}

func TestResolveQueueConsumerTargets_ListFailures(t *testing.T) {
	fake := newQueueAPIFake(nil, nil)
	fake.listStatus = http.StatusInternalServerError
	provider := newApplySliceServerProvider(t, fake)

	consumer := queueTestConsumer("jobs", "")

	_, err := provider.resolveQueueConsumerTargets(context.Background(), &consumer)
	if err == nil || !strings.Contains(err.Error(), `resolve queue "jobs"`) {
		t.Fatalf("expected a resolve error, got %v", err)
	}
}

func TestQueueConsumerSettingsFor(t *testing.T) {
	cases := []struct {
		name     string
		consumer config.CFQueueConsumer
		want     string
	}{
		{"all defaults", queueTestConsumer("jobs", ""), `{}`},
		{
			name: "every knob",
			consumer: config.CFQueueConsumer{
				Queue: "jobs", MaxRetries: 3, MaxBatchSize: 10, MaxBatchTimeout: 5,
				MaxConcurrency: 2, RetryDelay: 30, DeadLetterQueue: "",
			},
			want: `{"batch_size":10,"max_concurrency":2,"max_retries":3,"max_wait_time_ms":5000,"retry_delay":30}`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			settings := queueConsumerSettingsFor(&testCase.consumer)

			raw, err := json.Marshal(settings)
			if err != nil {
				t.Fatalf("marshal settings: %v", err)
			}

			var got, want map[string]any

			err = json.Unmarshal(raw, &got)
			if err != nil {
				t.Fatalf("unmarshal got: %v", err)
			}

			err = json.Unmarshal([]byte(testCase.want), &want)
			if err != nil {
				t.Fatalf("unmarshal want: %v", err)
			}

			if len(got) != len(want) {
				t.Fatalf("settings = %s, want %s", raw, testCase.want)
			}

			for key, value := range want {
				if got[key] != value {
					t.Fatalf("settings[%s] = %v, want %v (got %s)", key, got[key], value, raw)
				}
			}
		})
	}
}

func TestEnsureQueueConsumer_CreateConflicts(t *testing.T) {
	queueIDs := map[string]string{"jobs": "q-1"}

	t.Run("another worker owns the queue", func(t *testing.T) {
		fake := newQueueAPIFake(queueIDs, map[string][]map[string]any{
			"q-1": {{"consumer_id": "c-9", "script": "other-worker", "type": "worker"}},
		})
		fake.consumerCode = cfErrCodeQueueAlreadyHasConsumer
		provider := newApplySliceServerProvider(t, fake)

		err := provider.ensureQueueConsumer(context.Background(), "app", queueTestConsumer("jobs", ""))
		if !errors.Is(err, errQueueHasOtherConsumer) {
			t.Fatalf("expected errQueueHasOtherConsumer, got %v", err)
		}

		want := `queue "jobs" is already consumed by worker "other-worker", and a queue can only have one consumer. ` +
			"Remove that consumer in the Cloudflare dashboard (Queues → jobs → Consumers) " +
			"or point this worker at a different queue"
		if err.Error() != want {
			t.Fatalf("message changed:\n got %q\nwant %q", err.Error(), want)
		}
	})

	t.Run("conflict with no known owner keeps the create error", func(t *testing.T) {
		t.Setenv(cfStateKeyEnv, "")
		t.Chdir(t.TempDir())

		fake := newQueueAPIFake(queueIDs, nil)
		fake.consumerCode = cfErrCodeQueueAlreadyHasConsumer
		provider := newApplySliceServerProvider(t, fake)
		provider.apiToken = "test-token"

		err := provider.ensureQueueConsumer(context.Background(), "app", queueTestConsumer("jobs", ""))
		if err == nil || !strings.Contains(err.Error(), `create consumer for "jobs"`) {
			t.Fatalf("expected the create error, got %v", err)
		}
	})

	t.Run("other create failures are not retried", func(t *testing.T) {
		fake := newQueueAPIFake(queueIDs, nil)
		fake.consumerCode = 10000
		provider := newApplySliceServerProvider(t, fake)

		err := provider.ensureQueueConsumer(context.Background(), "app", queueTestConsumer("jobs", ""))
		if err == nil || !strings.Contains(err.Error(), `create consumer for "jobs"`) || errors.Is(err, errQueueHasOtherConsumer) {
			t.Fatalf("expected a plain create error, got %v", err)
		}
	})
}

func TestEnsureQueueConsumer_CreateRecordsConsumerWithDLQ(t *testing.T) {
	fake := newQueueAPIFake(map[string]string{"jobs": "q-1", "jobs-dlq": "q-2"}, nil)
	provider := newApplySliceServerProvider(t, fake)

	err := provider.ensureQueueConsumer(context.Background(), "app", queueTestConsumer("jobs", "jobs-dlq"))
	if err != nil {
		t.Fatalf("ensureQueueConsumer: %v", err)
	}

	if _, createdFor, _ := fake.snapshot(); len(createdFor) != 1 || createdFor[0] != "app" {
		t.Fatalf("expected one consumer for app, got %v", createdFor)
	}

	compositeID, ok := provider.provisioned.get(queueConsumerStateKind, "jobs:app")
	if !ok || compositeID != "q-1/c-new" {
		t.Fatalf("consumer not recorded: %q ok=%v", compositeID, ok)
	}
}

// errQueuesTestPlainFailure is a non-API error: it never carries a CF code.
var errQueuesTestPlainFailure = errors.New("boom")

func TestIsQueueAlreadyHasConsumer_PlainErrorIsFalse(t *testing.T) {
	if isQueueAlreadyHasConsumer(errQueuesTestPlainFailure) {
		t.Fatal("a non-API error is never a consumer conflict")
	}
}

func TestConsumerScript(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"script_name field", `{"consumer_id":"c","script_name":"app"}`, "app"},
		{"legacy script field", `{"consumer_id":"c","script":"legacy-app"}`, "legacy-app"},
		{"no worker", `{"consumer_id":"c"}`, ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var consumer queues.Consumer

			err := json.Unmarshal([]byte(testCase.raw), &consumer)
			if err != nil {
				t.Fatalf("unmarshal consumer: %v", err)
			}

			if got := consumerScript(&consumer); got != testCase.want {
				t.Fatalf("consumerScript = %q, want %q", got, testCase.want)
			}
		})
	}

	var empty queues.Consumer
	if got := consumerScript(&empty); got != "" {
		t.Fatalf("a consumer without raw JSON has no script, got %q", got)
	}
}

func TestDeleteQueueConsumerRecord(t *testing.T) {
	fake := newQueueAPIFake(nil, nil)
	provider := newApplySliceServerProvider(t, fake)

	for _, malformed := range []string{"", "no-separator", "/c-1", "q-1/"} {
		err := provider.deleteQueueConsumerRecord(context.Background(), malformed)
		if err != nil {
			t.Fatalf("malformed ID %q must be ignored, got %v", malformed, err)
		}
	}

	err := provider.deleteQueueConsumerRecord(context.Background(), "q-1/c-1")
	if err != nil {
		t.Fatalf("deleteQueueConsumerRecord: %v", err)
	}

	if _, _, deleted := fake.snapshot(); len(deleted) != 1 || deleted[0] != "q-1/c-1" {
		t.Fatalf("expected exactly q-1/c-1 deleted, got %v", deleted)
	}

	fake.deleteStatus = http.StatusNotFound

	err = provider.deleteQueueConsumerRecord(context.Background(), "q-1/c-2")
	if err == nil || !isCFNotFound(err) || !strings.Contains(err.Error(), "delete queue consumer q-1/c-2") {
		t.Fatalf("a 404 must stay detectable through the wrap, got %v", err)
	}
}

func TestDeclaredQueueConsumerKeys(t *testing.T) {
	if got := declaredQueueConsumerKeys("app", nil); len(got) != 0 {
		t.Fatalf("nil config declares nothing, got %v", got)
	}

	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.Queues = new(config.CFQueueBindings)
	cfBlock.Bindings.Queues.Consumers = []config.CFQueueConsumer{
		queueTestConsumer("jobs", ""), queueTestConsumer("mail", "mail-dlq"),
	}

	got := declaredQueueConsumerKeys("app", cfBlock)
	if len(got) != 2 || !got["jobs:app"] || !got["mail:app"] {
		t.Fatalf("got %v, want jobs:app and mail:app", got)
	}
}

// queueConsumerStateRecord is a live queue_consumer record.
func queueConsumerStateRecord(name, compositeID string) cfstate.Record {
	return cfstate.Record{
		Kind:         queueConsumerStateKind,
		Name:         name,
		ID:           compositeID,
		UpdatedAt:    "2026-12-01T00:00:00Z",
		DeletedAt:    "",
		ConfigHash:   "",
		Protected:    false,
		Adopted:      false,
		Jurisdiction: "",
	}
}

func TestReconcileRemovedQueueConsumers_TombstonesOnlyStaleOnes(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	fake := newQueueAPIFake(nil, nil)
	provider := newApplySliceServerProvider(t, fake)
	provider.apiToken = "test-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(queueConsumerStateRecord("jobs:app", "q-1/c-1")))     // still declared.
	manifest.SetRecord(new(queueConsumerStateRecord("old:app", "q-2/c-2")))      // removed → delete.
	manifest.SetRecord(new(queueConsumerStateRecord("jobs:other", "q-1/c-3")))   // another worker.
	manifest.SetRecord(new(queueConsumerStateRecord("broken:app", "malformed"))) // malformed ID → tombstone only.

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.Queues = new(config.CFQueueBindings)
	cfBlock.Bindings.Queues.Consumers = []config.CFQueueConsumer{queueTestConsumer("jobs", "")}

	provider.reconcileRemovedQueueConsumers(context.Background(), "app", cfBlock)

	if _, _, deleted := fake.snapshot(); len(deleted) != 1 || deleted[0] != "q-2/c-2" {
		t.Fatalf("expected only the stale consumer deleted, got %v", deleted)
	}

	after, err := cfstate.Load(provider.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	for name, wantLive := range map[string]bool{"jobs:app": true, "old:app": false, "jobs:other": true, "broken:app": false} {
		_, live := after.Get(queueConsumerStateKind, name)
		if live != wantLive {
			t.Fatalf("%s live = %v, want %v", name, live, wantLive)
		}
	}
}

func TestReconcileRemovedQueueConsumers_FailedDeleteKeepsRecord(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	fake := newQueueAPIFake(nil, nil)
	fake.deleteStatus = http.StatusInternalServerError
	provider := newApplySliceServerProvider(t, fake)
	provider.apiToken = "test-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(queueConsumerStateRecord("old:app", "q-2/c-2")))

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	provider.reconcileRemovedQueueConsumers(context.Background(), "app", nil)

	after, err := cfstate.Load(provider.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	if _, live := after.Get(queueConsumerStateKind, "old:app"); !live {
		t.Fatal("a consumer that could not be deleted must stay in state")
	}
}

func TestReconcileRemovedQueueConsumers_NoTokenIsNoop(t *testing.T) {
	fake := newQueueAPIFake(nil, nil)
	provider := newApplySliceServerProvider(t, fake) // apiToken is empty.

	provider.reconcileRemovedQueueConsumers(context.Background(), "app", nil)

	if _, _, deleted := fake.snapshot(); len(deleted) != 0 {
		t.Fatalf("nothing may be deleted without a token, got %v", deleted)
	}
}

func TestRecordedQueueConsumerID(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	provider := newApplySliceProvider(nil, "test-token")

	if got := provider.recordedQueueConsumerID("q-1", "app", "jobs"); got != "" {
		t.Fatalf("no state file means no recorded consumer, got %q", got)
	}

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(queueConsumerStateRecord("jobs:app", "q-1/c-1")))
	manifest.SetRecord(new(queueConsumerStateRecord("mail:app", "q-9/")))

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, queueID, queueName, want string
	}{
		{"matching queue", "q-1", "jobs", "c-1"},
		{"recorded for another queue ID", "q-2", "jobs", ""},
		{"not recorded", "q-1", "absent", ""},
		{"empty consumer half", "q-9", "mail", ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := provider.recordedQueueConsumerID(testCase.queueID, "app", testCase.queueName)
			if got != testCase.want {
				t.Fatalf("got %q, want %q", got, testCase.want)
			}
		})
	}
}
