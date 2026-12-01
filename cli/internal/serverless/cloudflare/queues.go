package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/queues"
)

// ensureQueue creates a Queue with the given name if one doesn't already
// exist on the account. Returns the CF queue ID.
//
// CF queue names are unique per account. List + match-by-name is the only way
// to detect existence — there is no "get by name" endpoint.
func (p *CloudflareProvider) ensureQueue(ctx context.Context, name string) (string, error) {
	id, err := p.findQueueID(ctx, name)
	if err != nil {
		return "", fmt.Errorf("list queues: %w", err)
	}
	if id != "" {
		p.log.Info("Queue already exists: %s (id=%s)", name, id)
		return id, nil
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
		q := iter.Current()
		if q.QueueName == name {
			return q.QueueID, nil
		}
	}
	if err := iter.Err(); err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	return "", nil
}

// ensureQueueConsumer wires a worker as the consumer of a queue, with optional
// DLQ + retry settings. Idempotent: lists existing consumers for the queue,
// updates if one matches scriptName, otherwise creates.
//
// queueName resolves to its ID via findQueueID — caller may pass either the
// consumer's source queue's name or look it up themselves first.
func (p *CloudflareProvider) ensureQueueConsumer(ctx context.Context, scriptName string, c config.CFQueueConsumer) error {
	queueID, err := p.findQueueID(ctx, c.Queue)
	if err != nil {
		return fmt.Errorf("resolve queue %q: %w", c.Queue, err)
	}
	if queueID == "" {
		return fmt.Errorf("consumer for queue %q: queue does not exist (declare it under cloudflare.resources.queues)", c.Queue)
	}

	if c.DeadLetterQueue != "" {
		dlqID, err := p.findQueueID(ctx, c.DeadLetterQueue)
		if err != nil {
			return fmt.Errorf("verify dead_letter_queue %q: %w", c.DeadLetterQueue, err)
		}
		if dlqID == "" {
			return fmt.Errorf("consumer for queue %q: dead_letter_queue %q does not exist (declare it under cloudflare.resources.queues)", c.Queue, c.DeadLetterQueue)
		}
	}

	settings := queues.ConsumerNewParamsBodyMqWorkerConsumerRequestSettings{}
	if c.MaxRetries > 0 {
		settings.MaxRetries = cloudflare.F(float64(c.MaxRetries))
	}
	if c.MaxBatchSize > 0 {
		settings.BatchSize = cloudflare.F(float64(c.MaxBatchSize))
	}
	if c.MaxBatchTimeout > 0 {
		settings.MaxWaitTimeMs = cloudflare.F(float64(c.MaxBatchTimeout * 1000))
	}
	if c.MaxConcurrency > 0 {
		settings.MaxConcurrency = cloudflare.F(float64(c.MaxConcurrency))
	}
	if c.RetryDelay > 0 {
		settings.RetryDelay = cloudflare.F(float64(c.RetryDelay))
	}

	body := queues.ConsumerNewParamsBodyMqWorkerConsumerRequest{
		ScriptName: cloudflare.F(scriptName),
		Type:       cloudflare.F(queues.ConsumerNewParamsBodyMqWorkerConsumerRequestTypeWorker),
		Settings:   cloudflare.F(settings),
	}
	if c.DeadLetterQueue != "" {
		body.DeadLetterQueue = cloudflare.F(c.DeadLetterQueue)
	}

	existingID, err := p.findConsumerID(ctx, queueID, scriptName)
	if err != nil {
		return fmt.Errorf("list consumers for %q: %w", c.Queue, err)
	}
	if existingID != "" {
		return p.updateQueueConsumer(ctx, queueID, existingID, scriptName, c, settings)
	}

	created, err := p.cf.Queues.Consumers.New(ctx, queueID, queues.ConsumerNewParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      body,
	})
	if err != nil {
		if !isQueueAlreadyHasConsumer(err) {
			return fmt.Errorf("create consumer for %q: %w", c.Queue, err)
		}
		// A queue takes one worker consumer. The lookup above can miss ours
		// (list failed or named the field differently), so find it another way
		// and update it rather than failing a deploy that already went out.
		id, owner := p.resolveExistingConsumer(ctx, queueID, scriptName, c.Queue)
		if id == "" {
			if owner != "" && owner != scriptName {
				return fmt.Errorf("queue %q is already consumed by worker %q, and a queue can only have one consumer. "+
					"Remove that consumer in the Cloudflare dashboard (Queues → %s → Consumers) or point this worker at a different queue",
					c.Queue, owner, c.Queue)
			}
			return fmt.Errorf("create consumer for %q: %w", c.Queue, err)
		}
		return p.updateQueueConsumer(ctx, queueID, id, scriptName, c, settings)
	}
	if p.provisioned == nil {
		p.provisioned = newResourceMap()
	}
	p.provisioned.set("queue_consumer", c.Queue+":"+scriptName, queueID+"/"+created.ConsumerID)
	p.log.Info("Queue consumer created: %s ← %s (dlq=%s)", c.Queue, scriptName, c.DeadLetterQueue)
	return nil
}

// updateQueueConsumer applies the declared settings to an existing consumer
// and records it in the resource state.
func (p *CloudflareProvider) updateQueueConsumer(ctx context.Context, queueID, consumerID, scriptName string, c config.CFQueueConsumer, settings queues.ConsumerNewParamsBodyMqWorkerConsumerRequestSettings) error {
	updateBody := queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequest{
		ScriptName: cloudflare.F(scriptName),
		Type:       cloudflare.F(queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequestTypeWorker),
		Settings: cloudflare.F(queues.ConsumerUpdateParamsBodyMqWorkerConsumerRequestSettings{
			MaxRetries:     settings.MaxRetries,
			BatchSize:      settings.BatchSize,
			MaxWaitTimeMs:  settings.MaxWaitTimeMs,
			MaxConcurrency: settings.MaxConcurrency,
			RetryDelay:     settings.RetryDelay,
		}),
	}
	if c.DeadLetterQueue != "" {
		updateBody.DeadLetterQueue = cloudflare.F(c.DeadLetterQueue)
	}
	if _, err := p.cf.Queues.Consumers.Update(ctx, queueID, consumerID, queues.ConsumerUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      updateBody,
	}); err != nil {
		return fmt.Errorf("update consumer for %q: %w", c.Queue, err)
	}
	if p.provisioned == nil {
		p.provisioned = newResourceMap()
	}
	p.provisioned.set("queue_consumer", c.Queue+":"+scriptName, queueID+"/"+consumerID)
	p.log.Info("Queue consumer updated: %s ← %s (dlq=%s)", c.Queue, scriptName, c.DeadLetterQueue)
	return nil
}

// resolveExistingConsumer finds the consumer already attached to a queue after
// a create was rejected with "already has a consumer". It returns the consumer
// ID when it belongs to scriptName, and the owning worker's name when known.
//
// It tries the live list first, then the consumer ID NextDeploy recorded in
// its own state manifest on an earlier deploy.
func (p *CloudflareProvider) resolveExistingConsumer(ctx context.Context, queueID, scriptName, queueName string) (id, owner string) {
	iter := p.cf.Queues.Consumers.ListAutoPaging(ctx, queueID, queues.ConsumerListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	for iter.Next() {
		c := iter.Current()
		name := consumerScript(c)
		if name == scriptName {
			return c.ConsumerID, name
		}
		if name != "" {
			owner = name
		}
	}
	if owner != "" {
		return "", owner
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return "", ""
	}
	manifest, err := p.loadResourceManifest(p.cfStatePath(), key)
	if err != nil || manifest == nil {
		return "", ""
	}
	rec, ok := manifest.Get("queue_consumer", queueName+":"+scriptName)
	if !ok {
		return "", ""
	}
	recQueue, recConsumer, ok := strings.Cut(rec.ID, "/")
	if !ok || recQueue != queueID || recConsumer == "" {
		return "", ""
	}
	p.log.Info("Queue %s already has a consumer; reusing the one recorded for %s (id=%s)", queueName, scriptName, recConsumer)
	return recConsumer, scriptName
}

// consumerScript returns the worker a consumer is attached to. The SDK maps
// `script_name`, but list responses can carry the name as `script`, so fall
// back to the raw JSON.
func consumerScript(c queues.Consumer) string {
	if c.ScriptName != "" {
		return c.ScriptName
	}
	var raw struct {
		Script     string `json:"script"`
		ScriptName string `json:"script_name"`
	}
	if err := json.Unmarshal([]byte(c.JSON.RawJSON()), &raw); err == nil {
		if raw.ScriptName != "" {
			return raw.ScriptName
		}
		return raw.Script
	}
	return ""
}

// isQueueAlreadyHasConsumer reports Cloudflare error 11004: "Queue '…' already
// has a consumer."
func isQueueAlreadyHasConsumer(err error) bool {
	var apiErr *cloudflare.Error
	if !errors.As(err, &apiErr) {
		return false
	}
	for _, e := range apiErr.Errors {
		if e.Code == 11004 {
			return true
		}
	}
	return false
}

func (p *CloudflareProvider) deleteQueueConsumerRecord(ctx context.Context, compositeID string) error {
	queueID, consumerID, ok := strings.Cut(compositeID, "/")
	if !ok || queueID == "" || consumerID == "" {
		return nil
	}
	_, err := p.cf.Queues.Consumers.Delete(ctx, queueID, consumerID, queues.ConsumerDeleteParams{
		AccountID: cloudflare.F(p.accountID),
	})
	return err
}

// reconcileRemovedQueueConsumers removes queue consumers previously attached
// to scriptName by NextDeploy (tracked in cfstate) that are no longer declared
// in cfBlock.Bindings.Queues.Consumers.
func (p *CloudflareProvider) reconcileRemovedQueueConsumers(ctx context.Context, scriptName string, cfBlock *config.CloudflareConfig) {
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

	declared := map[string]bool{}
	if cfBlock != nil && cfBlock.Bindings != nil && cfBlock.Bindings.Queues != nil {
		for _, c := range cfBlock.Bindings.Queues.Consumers {
			declared[c.Queue+":"+scriptName] = true
		}
	}

	suffix := ":" + scriptName
	changed := false
	now := stateRecordTimestamp()
	for _, rec := range manifest.List() {
		if rec.Kind != "queue_consumer" || !strings.HasSuffix(rec.Name, suffix) {
			continue
		}
		if declared[rec.Name] {
			continue
		}
		if err := p.deleteQueueConsumerRecord(ctx, rec.ID); err != nil && !isCFNotFound(err) {
			p.log.Warn("Failed to remove stale queue consumer %s (non-fatal): %v", rec.Name, err)
			continue
		}
		manifest.Tombstone("queue_consumer", rec.Name, now)
		changed = true
		p.log.Info("Removed stale queue consumer: %s", rec.Name)
	}
	if changed {
		if err := cfstate.Save(statePath, manifest, key); err != nil {
			p.log.Warn("Failed to save queue consumer tombstone state: %v", err)
		}
	}
}

// findConsumerID returns the consumer ID that targets scriptName for queueID,
// or "" if none.
func (p *CloudflareProvider) findConsumerID(ctx context.Context, queueID, scriptName string) (string, error) {
	iter := p.cf.Queues.Consumers.ListAutoPaging(ctx, queueID, queues.ConsumerListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	for iter.Next() {
		c := iter.Current()
		if consumerScript(c) == scriptName {
			return c.ConsumerID, nil
		}
	}
	if err := iter.Err(); err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	return "", nil
}
