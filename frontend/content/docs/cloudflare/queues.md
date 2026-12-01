---
title: Cloudflare Queues & Background Jobs
lede: Background jobs on Cloudflare Workers with Queues, per-message ack and retry, and dead-letter queues.
status: ready
sourceRef: cli/internal/serverless/cloudflare/queues.go, shared/nextcompile/entry.go
related:
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Resource Bindings
    href: /docs/cloudflare/bindings
---

## Overview

Some work doesn't belong in the request a user is waiting on: sending transactional emails, generating invoices, processing analytics events, running AI embeddings. You push it onto a queue and handle it later.

Cloudflare Queues delivers messages between Workers at least once, and you don't have to run Redis or Kafka to get it.

---

## Configuration in `nextdeploy.yml`

Declare your queues under `resources.queues` (including any dead-letter queue) and set up producers and consumers under `bindings.queues`:

```yaml
version: "1.0"
target_type: serverless

app:
  name: my-app
  domain: app.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
    resources:
      queues:
        - name: transactional-emails
        - name: email-dlq
    bindings:
      queues:
        producers:
          - name: EMAIL_QUEUE
            queue: transactional-emails
        consumers:
          - queue: transactional-emails
            max_retries: 5
            max_batch_size: 10
            max_batch_timeout: 5
            max_concurrency: 4
            retry_delay: 30
            dead_letter_queue: email-dlq
```

---

## Sending messages from Server Actions

Read the `Queue` binding from `globalThis.__nextdeployEnv` in Server Actions or Route Handlers:

```typescript
// app/actions/signup.ts
'use server';

export async function registerUser(formData: FormData) {
  const email = formData.get('email') as string;
  const env = (globalThis as { __nextdeployEnv?: CloudflareEnv }).__nextdeployEnv;

  await env?.EMAIL_QUEUE.send({
    type: 'WELCOME_EMAIL',
    recipient: email,
    timestamp: Date.now(),
  });

  return { success: true };
}
```

---

## Processing messages in `/api/queue/[queueName]`

The generated Worker's `queue(batch, env, ctx)` handler sends each batch internally to `/api/queue/<queueName>`. Outside `fetch()` requests to `/api/queue/*` and `/api/cron` get `403 Forbidden`, so nobody can trigger them from the internet.

```typescript
// app/api/queue/[name]/route.ts
import { NextRequest, NextResponse } from 'next/server';

export async function POST(req: NextRequest) {
  const { messages } = await req.json();
  const ack: string[] = [];
  const retry: string[] = [];

  for (const msg of messages) {
    try {
      await sendEmail(msg.body.recipient);
      ack.push(msg.id);
    } catch {
      retry.push(msg.id);
    }
  }

  return NextResponse.json({ ack, retry });
}
```

- Return `{ ack: [...], retry: [...] }` to acknowledge or retry individual messages.
- Return any `2xx` response without `{ ack, retry }` and the whole batch is acknowledged (`batch.ackAll()`).
- Return any non-`2xx` response and NextDeploy calls `batch.retryAll()` and throws, so Cloudflare's `max_retries`, `retry_delay`, and `dead_letter_queue` settings apply.
