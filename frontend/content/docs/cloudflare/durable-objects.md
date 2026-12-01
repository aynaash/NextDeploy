---
title: Cloudflare Durable Objects & Workflows
lede: Strongly consistent state, coordinated WebSockets, SQLite-backed actors, and durable multi-step Workflows, exported from your Next.js Worker.
status: ready
sourceRef: cli/internal/serverless/cloudflare/adapter/extensions.go, cli/internal/serverless/cloudflare/workflows.go
related:
  - title: Workers Runtime
    href: /docs/cloudflare/workers
  - title: Hyperdrive & D1
    href: /docs/cloudflare/hyperdrive
---

## Overview

Durable Objects give you strongly consistent state with low latency: in-memory state plus embedded SQLite storage, coordinated globally. They fit multiplayer collaboration, chat rooms, stateful AI agent sessions, and WebSockets. Cloudflare Workflows run multi-step background jobs that survive failures, with automatic retries and sleep/wait primitives.

You list your Durable Object and Workflow modules under `serverless.cloudflare.extensions`, and NextDeploy compiles and re-exports their classes inside `worker.mjs`. Before upload it checks that every declared `class_name` is actually exported, and it applies SQLite class migrations for you.

---

## Configuration and class migrations

Declare `extensions`, `bindings.durable_objects` (and/or `bindings.workflows`), and `migrations` in order in `nextdeploy.yml`:

```yaml
version: "1.0"
target_type: serverless

app:
  name: my-realtime-app
  domain: chat.example.com
  environment: production

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-05-01"
    compatibility_flags:
      - nodejs_compat
    extensions:
      - ./worker/chat-room.ts
    bindings:
      durable_objects:
        - name: CHAT_ROOM
          class_name: ChatRoom
    migrations:
      - tag: v1
        new_sqlite_classes: ["ChatRoom"]
```

---

## Implementing a Durable Object

Export your class from the module listed in `extensions`:

```typescript
// worker/chat-room.ts
export class ChatRoom {
  state: DurableObjectState;
  sql: SqlStorage;

  constructor(state: DurableObjectState) {
    this.state = state;
    this.sql = state.storage.sql;
    this.sql.exec(`
      CREATE TABLE IF NOT EXISTS messages (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        user TEXT,
        text TEXT,
        created_at DATETIME DEFAULT CURRENT_TIMESTAMP
      )
    `);
  }

  async fetch(request: Request) {
    if (request.headers.get('Upgrade') === 'websocket') {
      const pair = new WebSocketPair();
      this.state.acceptWebSocket(pair[1]);
      return new Response(null, { status: 101, webSocket: pair[0] });
    }

    if (request.method === 'POST') {
      const { user, text } = await request.json();
      this.sql.exec('INSERT INTO messages (user, text) VALUES (?, ?)', user, text);
      return Response.json({ success: true });
    }

    const cursor = this.sql.exec('SELECT * FROM messages ORDER BY id DESC LIMIT 50');
    return Response.json(cursor.toArray());
  }
}
```

---

## Calling a Durable Object from Next.js

Get the namespace from `globalThis.__nextdeployEnv` and route the request to a named instance:

```typescript
// app/api/chat/route.ts
import { NextRequest, NextResponse } from 'next/server';

export async function GET(req: NextRequest) {
  const env = (globalThis as { __nextdeployEnv?: CloudflareEnv }).__nextdeployEnv;
  const namespace = env?.CHAT_ROOM;
  if (!namespace) {
    return NextResponse.json({ error: 'CHAT_ROOM binding not configured' }, { status: 500 });
  }

  const id = namespace.idFromName('room-general');
  const stub = namespace.get(id);
  const res = await stub.fetch(req.url);
  return NextResponse.json(await res.json());
}
```
