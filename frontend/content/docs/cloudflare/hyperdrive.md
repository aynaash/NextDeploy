---
title: Cloudflare Hyperdrive & D1 SQL
lede: Connect edge Workers to PostgreSQL or MySQL through Hyperdrive, or use Cloudflare D1 (distributed SQLite) with SQL migrations applied on deploy.
status: ready
sourceRef: cli/internal/serverless/cloudflare/hyperdrive.go, cli/internal/serverless/cloudflare/d1.go
related:
  - title: Cloudflare Workers
    href: /docs/cloudflare/workers
  - title: Resource Bindings
    href: /docs/cloudflare/bindings
---

## The problem with databases at the edge

Your Worker runs close to the user, but your PostgreSQL, MySQL, Neon, or Supabase database sits in one region. Every new connection pays for a TCP handshake and TLS negotiation across that distance, and it adds up fast.

NextDeploy sets up two ways around this:
1. **Cloudflare Hyperdrive**: connection pooling and query caching across Cloudflare's network for the Postgres/MySQL database you already have (including private databases behind Cloudflare Tunnel + Access).
2. **Cloudflare D1**: a serverless, SQLite-compatible distributed database with read replication and forward-only SQL migrations (`migrations_dir`).

---

## 1. Cloudflare Hyperdrive (Postgres / MySQL)

Hyperdrive pools database connections across Cloudflare's network and keeps warm TCP and TLS sessions open to your origin database.

### Configuration in `nextdeploy.yml`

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
      hyperdrive:
        - name: prod-db
          binding: HYPERDRIVE
          origin_env: DATABASE_URL
          caching:
            max_age: 60
            stale_while_revalidate: 15
```

For private databases behind Cloudflare Tunnel + Access, add `access_client_id_env` and `access_client_secret_env`.

### Using it in Server Components

Read the `Hyperdrive` binding from `globalThis.__nextdeployEnv` and pass `env.HYPERDRIVE.connectionString` to `pg` or Drizzle:

```typescript
// app/users/page.tsx
import { Client } from 'pg';

export const dynamic = 'force-dynamic';

export default async function UsersPage() {
  const env = (globalThis as { __nextdeployEnv?: CloudflareEnv }).__nextdeployEnv;
  const client = new Client({
    connectionString: env?.HYPERDRIVE.connectionString ?? process.env.DATABASE_URL,
  });
  await client.connect();
  try {
    const { rows } = await client.query('SELECT id, name FROM users LIMIT 10');
    return (
      <ul>
        {rows.map((user) => (
          <li key={user.id}>{user.name}</li>
        ))}
      </ul>
    );
  } finally {
    await client.end();
  }
}
```

---

## 2. Cloudflare D1 (distributed SQL)

If you want relational storage that lives at the edge, with Drizzle-compatible SQL migrations applied for you:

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
      d1:
        - name: my-app-db
          binding: DB
          migrations_dir: ./drizzle
          read_replication: auto
          protect: true
```

Query D1 through `globalThis.__nextdeployEnv.DB`:

```typescript
// app/api/todos/route.ts
import { NextResponse } from 'next/server';

export async function GET() {
  const env = (globalThis as { __nextdeployEnv?: CloudflareEnv }).__nextdeployEnv;
  if (!env?.DB) {
    return NextResponse.json({ error: 'DB binding not configured' }, { status: 500 });
  }
  const { results } = await env.DB.prepare('SELECT * FROM todos').all();
  return NextResponse.json(results);
}
```
