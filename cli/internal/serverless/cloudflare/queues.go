package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/queues"
)

// queueConsumerStateKind is the resource-state kind for a queue → worker
// consumer link. Its name is "<queue>:<script>", its ID "<queueID>/<consumerID>".
const queueConsumerStateKind = "queue_consumer"

// queueBatchTimeoutMillisPerSecond converts max_batch_timeout (seconds, as
// declared) to the API's max_wait_time_ms.
const queueBatchTimeoutMillisPerSecond = 1000

// cfErrCodeQueueAlreadyHasConsumer is Cloudflare's "Queue '…' already has a
// consumer." error code.
const cfErrCodeQueueAlreadyHasConsumer = 11004

// queueConsumerSettings is the settings block shared by consumer create and
// update requests.
type queueConsumerSettings = queues.ConsumerNewParamsBodyMqWorkerConsumerRequestSettings

var (
	// errQueueConsumerQueueMissing is returned when a consumer names a queue
	// that is not on the account.
	errQueueConsumerQueueMissing = errors.New(
		"queue does not exist (declare it under cloudflare.resources.queues)")
	// errQueueConsumerDLQMissing is returned when a consumer's
	// dead_letter_queue is not on the account.
	errQueueConsumerDLQMissing = errors.New("does not exist (declare it under cloudflare.resources.queues)")
	// errQueueHasOtherConsumer is returned when another worker already
	// consumes the queue.
	errQueueHasOtherConsumer = errors.New("a queue can only have one consumer")
)

// ensureQueue creates a Queue with the given name if one doesn't already
// exist on the account. Returns the CF queue ID.
//
// CF queue names are unique per account. List + match-by-name is the only way
// to detect existence — there is no "get by name" endpoint.
func (p *CloudflareProvider) ensureQueue(ctx context.Context, name string) (string, error) {
	queueID, err := p.findQueueID(ctx, name)
	if err != nil {
		return "", fmt.Errorf("list queues: %w", err)
	}

	if queueID != "" {
		p.log.Info("Queue already exists: %s (id=%s)", name, queueID)

		return queueID, nil
	}

	created, err := p.cf.Queues.New(ctx, queues.QueueNewParams{
		AccountID: cloudflare.F(p.accountID),
		QueueName: cloudflare.F(name),
	})
	if err != nil {
		return "", fmt.Errorf("create queue %q: %w", name, err)
	}

	p.markCreated("queue", name)
	p.log.Info("Queue created: %s (id=%s)", name, created.QueueID)

	return created.QueueID, nil
}

// findQueueID returns the ID of the queue with the given name, or "" if none
// exists. Other errors propagate.
func (p *CloudflareProvider) findQueueID(ctx context.Context, name string) (string, error) {
	iter := p.cf.Queues.ListAutoPaging(ctx, queues.QueueListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	for iter.Next() {
		queue := iter.Current()
		if queue.QueueName == name {
			return queue.QueueID, nil
		}
	}

	err := iter.Err()
	if err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}

		return "", fmt.Errorf("page queues: %w", err)
	}

	return "", nil
}

// ensureQueueConsumer wires a worker as the consumer of a queue, with optional
// DLQ + retry settings. Idempotent: lists existing consumers for the queue,
// updates if one matches scriptName, otherwise creates.
//
// queueName resolves to its ID via findQueueID — caller may pass either the
// consumer's source queue's name or look it up themselves first.
func (p *CloudflareProvider) ensureQueueConsumer(
	ctx context.Context, scriptName string, consumer config.CFQueueConsumer,
) error {
	queueID, err := p.resolveQueueConsumerTargets(ctx, &consumer)
	if err != nil {
		return err
	}

	settings := queueConsumerSettingsFor(&consumer)

	existingID, err := p.findConsumerID(ctx, queueID, scriptName)
	if err != nil {
		return fmt.Errorf("list consumers for %q: %w", consumer.Queue, err)
	}

	if existingID != "" {
		return p.updateQueueConsumer(ctx, queueID, existingID, scriptName, &consumer, &settings)
	}

	return p.createQueueConsumer(ctx, queueID, scriptName, &consumer, &settings)
}

// resolveQueueConsumerTargets returns the ID of the consumer's source queue
// after checking that it, and its dead-letter queue if any, exist.
func (p *CloudflareProvider) resolveQueueConsumerTargets(
	ctx context.Context, consumer *config.CFQueueConsumer,
) (string, error) {
	queueID, err := p.findQueueID(ctx, consumer.Queue)
	if err != nil {
		return "", fmt.Errorf("resolve queue %q: %w", consumer.Queue, err)
	}

	if queueID == "" {
		return "", fmt.Errorf("consumer for queue %q: %w", consumer.Queue, errQueueConsumerQueueMissing)
	}

	if consumer.DeadLetterQueue == "" {
		return queueID, nil
	}

	dlqID, err := p.findQueueID(ctx, consumer.DeadLetterQueue)
	if err != nil {
		return "", fmt.Errorf("verify dead_letter_queue %q: %w", consumer.DeadLetterQueue, err)
	}

	if dlqID == "" {
		return "", fmt.Errorf("consumer for queue %q: dead_letter_queue %q %w",
			consumer.Queue, consumer.DeadLetterQueue, errQueueConsumerDLQMissing)
	}

	return queueID, nil
}

// queueConsumerSettingsFor maps the declared consumer tuning onto the API
// settings, leaving unset (zero) values to Cloudflare's defaults.
func queueConsumerSettingsFor(consumer *config.CFQueueConsumer) queueConsumerSettings {
	var settings queueConsumerSettings

	if consumer.MaxRetries > 0 {
		settings.MaxRetries = cloudflare.F(float64(consumer.MaxRetries))
	}

	if consumer.MaxBatchSize > 0 {
		settings.BatchSize = cloudflare.F(float64(consumer.MaxBatchSize))
	}

	if consumer.MaxBatchTimeout > 0 {
		settings.MaxWaitTimeMs = cloudflare.F(float64(consumer.MaxBatchTimeout * queueBatchTimeoutMillisPerSecond))
	}

	if consumer.MaxConcurrency > 0 {
		settings.MaxConcurrency = cloudflare.F(float64(consumer.MaxConcurrency))
	}

	if consumer.RetryDelay > 0 {
		settings.RetryDelay = cloudflare.F(float64(consumer.RetryDelay))
	}

	return settings
}

// createQueueConsumer creates the consumer. If Cloudflare reports the queue
// already has one, it falls back to updating ours (found another way) or
// explains which worker owns the queue.
func (p *CloudflareProvider) createQueueConsumer(
	ctx context.Context,
	queueID, scriptName string,
	consumer *config.CFQueueConsumer,
	settings *queueConsumerSettings,
) error {
	body := queues.ConsumerNewParamsBodyMqWorkerConsumerRequest{
		ScriptName: cloudflare.F(scriptName),
		Type:       cloudflare.F(queues.ConsumerNewParamsBodyMqWorkerConsumerRequestTypeWorker),
		Settings:   cloudflare.F(*settings),
	}
	if consumer.DeadLetterQueue != "" {
		body.DeadLetterQueue = cloudflare.F(consumer.DeadLetterQueue)
	}

	created, err := p.cf.Queues.Consumers.New(ctx, queueID, queues.ConsumerNewParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      body,
	})
	if err != nil {
		return p.recoverQueueConsumerConflict(ctx, queueID, scriptName, consumer, settings, err)
	}

	p.recordQueueConsumer(consumer.Queue, scriptName, queueID+"/"+created.ConsumerID)
	p.log.Info("Queue consumer created: %s ← %s (dlq=%s)", consumer.Queue, scriptName, consumer.DeadLetterQueue)

	return nil
}

// recoverQueueConsumerConflict handles a failed consumer create. A queue takes
// one worker consumer. The lookup before the create can miss ours (list failed
// or named the field differently), so on "already has a consumer" it finds it
// another way and updates it rather than failing a deploy that already went out.
func (p *CloudflareProvider) recoverQueueConsumerConflict(
	ctx context.Context,
	queueID, scriptName string,
	consumer *config.CFQueueConsumer,
	settings *queueConsumerSettings,
	createErr error,
) error {
	if !isQueueAlreadyHasConsumer(createErr) {
		return fmt.Errorf("create consumer for %q: %w", consumer.Queue, createErr)
	}

	consumerID, owner := p.resolveExistingConsumer(ctx, queueID, scriptName, consumer.Queue)
	if consumerID != "" {
		return p.updateQueueConsumer(ctx, queueID, consumerID, scriptName, consumer, settings)
	}

	if owner != "" && owner != scriptName {
		return fmt.Errorf("queue %q is already consumed by worker %q, and %w. "+
			"Remove that consumer in the Cloudflare dashboard (Queues → %s → Consumers) "+
			"or point this worker at a different queue",
			consumer.Queue, owner, errQueueHasOtherConsumer, consumer.Queue)
	}

	return fmt.Errorf("create consumer for %q: %w", consumer.Queue, createErr)
}

// updateQueueConsumer applies the declared settings to an existing consumer
// and records it in the resource state.
func (p *CloudflareProvider) updateQueueConsumer(
	ctx context.Context,
	queueID, consumerID, scriptName string,
	consumer *config.CFQueueConsumer,
	settings *queueConsumerSettings,
) error {
	updateBody := queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequest{
		ScriptName: cloudflare.F(scriptName),
		Type:       cloudflare.F(queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequestTypeWorker),
		Settings:   cloudflare.F(queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequestSettings(*settings)),
	}
	if consumer.DeadLetterQueue != "" {
		updateBody.DeadLetterQueue = cloudflare.F(consumer.DeadLetterQueue)
	}

	_, err := p.cf.Queues.Consumers.Update(ctx, queueID, consumerID, queues.ConsumerUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      updateBody,
	})
	if err != nil {
		return fmt.Errorf("update consumer for %q: %w", consumer.Queue, err)
	}

	p.recordQueueConsumer(consumer.Queue, scriptName, queueID+"/"+consumerID)
	p.log.Info("Queue consumer updated: %s ← %s (dlq=%s)", consumer.Queue, scriptName, consumer.DeadLetterQueue)

	return nil
}

// recordQueueConsumer stores the consumer link in the provisioned resources.
func (p *CloudflareProvider) recordQueueConsumer(queueName, scriptName, compositeID string) {
	if p.provisioned == nil {
		p.provisioned = newResourceMap()
	}

	p.provisioned.set(queueConsumerStateKind, queueName+":"+scriptName, compositeID)
}

// resolveExistingConsumer finds the consumer already attached to a queue after
// a create was rejected with "already has a consumer". It returns the consumer
// ID when it belongs to scriptName, and the owning worker's name when known.
//
// It tries the live list first, then the consumer ID NextDeploy recorded in
// its own state manifest on an earlier deploy.
func (p *CloudflareProvider) resolveExistingConsumer(
	ctx context.Context, queueID, scriptName, queueName string,
) (consumerID, owner string) {
	consumerID, owner = p.liveQueueConsumer(ctx, queueID, scriptName)
	if consumerID != "" || owner != "" {
		return consumerID, owner
	}

	recConsumer := p.recordedQueueConsumerID(queueID, scriptName, queueName)
	if recConsumer == "" {
		return "", ""
	}

	p.log.Info("Queue %s already has a consumer; reusing the one recorded for %s (id=%s)",
		queueName, scriptName, recConsumer)

	return recConsumer, scriptName
}

// liveQueueConsumer scans the queue's consumers. It returns scriptName's
// consumer ID if listed, otherwise the last other worker seen as owner. List
// errors are ignored: the caller falls back to recorded state.
func (p *CloudflareProvider) liveQueueConsumer(
	ctx context.Context, queueID, scriptName string,
) (consumerID, owner string) {
	iter := p.cf.Queues.Consumers.ListAutoPaging(ctx, queueID, queues.ConsumerListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	for iter.Next() {
		current := iter.Current()

		name := consumerScript(&current)
		if name == scriptName {
			return current.ConsumerID, name
		}

		if name != "" {
			owner = name
		}
	}

	return "", owner
}

// recordedQueueConsumerID returns the consumer ID recorded for
// queueName:scriptName in the state manifest, if it belongs to queueID.
func (p *CloudflareProvider) recordedQueueConsumerID(queueID, scriptName, queueName string) string {
	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return ""
	}

	manifest, err := p.loadResourceManifest(p.cfStatePath(), key)
	if err != nil || manifest == nil {
		return ""
	}

	rec, found := manifest.Get(queueConsumerStateKind, queueName+":"+scriptName)
	if !found {
		return ""
	}

	recQueue, recConsumer, hasSep := strings.Cut(rec.ID, "/")
	if !hasSep || recQueue != queueID || recConsumer == "" {
		return ""
	}

	return recConsumer
}

// consumerScript returns the worker a consumer is attached to. The SDK maps
// `script_name`, but list responses can carry the name as `script`, so fall
// back to the raw JSON.
func consumerScript(consumer *queues.Consumer) string {
	if consumer.ScriptName != "" {
		return consumer.ScriptName
	}

	var raw struct {
		Script     string `json:"script"`
		ScriptName string `json:"script_name"`
	}

	err := json.Unmarshal([]byte(consumer.JSON.RawJSON()), &raw)
	if err == nil {
		if raw.ScriptName != "" {
			return raw.ScriptName
		}

		return raw.Script
	}

	return ""
}

// isQueueAlreadyHasConsumer reports Cloudflare error 11004: "Queue '…' already
// has a consumer.".
func isQueueAlreadyHasConsumer(err error) bool {
	var apiErr *cloudflare.Error
	if !errors.As(err, &apiErr) {
		return false
	}

	for i := range apiErr.Errors {
		if apiErr.Errors[i].Code == cfErrCodeQueueAlreadyHasConsumer {
			return true
		}
	}

	return false
}

// deleteQueueConsumerRecord deletes the consumer named by a recorded
// "<queueID>/<consumerID>" ID. A malformed ID is ignored.
func (p *CloudflareProvider) deleteQueueConsumerRecord(ctx context.Context, compositeID string) error {
	queueID, consumerID, ok := strings.Cut(compositeID, "/")
	if !ok || queueID == "" || consumerID == "" {
		return nil
	}

	_, err := p.cf.Queues.Consumers.Delete(ctx, queueID, consumerID, queues.ConsumerDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return fmt.Errorf("delete queue consumer %s: %w", compositeID, err)
	}

	return nil
}

// reconcileRemovedQueueConsumers removes queue consumers previously attached
// to scriptName by NextDeploy (tracked in cfstate) that are no longer declared
// in cfBlock.Bindings.Queues.Consumers.
func (p *CloudflareProvider) reconcileRemovedQueueConsumers(
	ctx context.Context, scriptName string, cfBlock *config.CloudflareConfig,
) {
	if p.apiToken == "" || p.cf == nil {
		return
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return
	}

	statePath := p.cfStatePath()

	manifest, err := p.loadResourceManifest(statePath, key)
	if err != nil {
		return
	}

	declared := declaredQueueConsumerKeys(scriptName, cfBlock)
	if !p.pruneStaleQueueConsumers(ctx, manifest, scriptName, declared) {
		return
	}

	err = cfstate.Save(statePath, manifest, key)
	if err != nil {
		p.log.Warn("Failed to save queue consumer tombstone state: %v", err)
	}
}

// declaredQueueConsumerKeys returns the "<queue>:<script>" state names of the
// consumers cfBlock declares for scriptName.
func declaredQueueConsumerKeys(scriptName string, cfBlock *config.CloudflareConfig) map[string]bool {
	declared := map[string]bool{}

	if cfBlock == nil || cfBlock.Bindings == nil || cfBlock.Bindings.Queues == nil {
		return declared
	}

	for i := range cfBlock.Bindings.Queues.Consumers {
		declared[cfBlock.Bindings.Queues.Consumers[i].Queue+":"+scriptName] = true
	}

	return declared
}

// pruneStaleQueueConsumers deletes and tombstones every recorded consumer of
// scriptName that is not declared. It reports whether the manifest changed.
func (p *CloudflareProvider) pruneStaleQueueConsumers(
	ctx context.Context, manifest *cfstate.Manifest, scriptName string, declared map[string]bool,
) bool {
	suffix := ":" + scriptName
	changed := false
	now := stateRecordTimestamp()
	records := manifest.List()

	for i := range records {
		rec := &records[i]
		if rec.Kind != queueConsumerStateKind || !strings.HasSuffix(rec.Name, suffix) || declared[rec.Name] {
			continue
		}

		err := p.deleteQueueConsumerRecord(ctx, rec.ID)
		if err != nil && !isCFNotFound(err) {
			p.log.Warn("Failed to remove stale queue consumer %s (non-fatal): %v", rec.Name, err)

			continue
		}

		manifest.Tombstone(queueConsumerStateKind, rec.Name, now)

		changed = true

		p.log.Info("Removed stale queue consumer: %s", rec.Name)
	}

	return changed
}

// findConsumerID returns the consumer ID that targets scriptName for queueID,
// or "" if none.
func (p *CloudflareProvider) findConsumerID(ctx context.Context, queueID, scriptName string) (string, error) {
	iter := p.cf.Queues.Consumers.ListAutoPaging(ctx, queueID, queues.ConsumerListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	for iter.Next() {
		current := iter.Current()
		if consumerScript(&current) == scriptName {
			return current.ConsumerID, nil
		}
	}

	err := iter.Err()
	if err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}

		return "", fmt.Errorf("page consumers of queue %s: %w", queueID, err)
	}

	return "", nil
}
