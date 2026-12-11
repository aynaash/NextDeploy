// Typed access to the Cloudflare bindings used by the full-stack lab (/app/*).
//
// Structural types only, so the app type-checks without @cloudflare/workers-types
// in tsconfig. Bindings come from globalThis.__nextdeployEnv, which NextDeploy's
// Worker runtime (and `nextdeploy dev`) populate before app code runs.

export interface D1Result<T> {
  results: T[];
  success: boolean;
  meta: { changes?: number; duration?: number; [k: string]: unknown };
}

export interface D1PreparedStatement {
  bind(...values: unknown[]): D1PreparedStatement;
  first<T = unknown>(column?: string): Promise<T | null>;
  all<T = unknown>(): Promise<D1Result<T>>;
  run(): Promise<D1Result<unknown>>;
}

export interface D1Database {
  prepare(query: string): D1PreparedStatement;
  batch(statements: D1PreparedStatement[]): Promise<D1Result<unknown>[]>;
}

export interface R2ObjectBody {
  key: string;
  size: number;
  body: ReadableStream;
  httpMetadata?: { contentType?: string };
  customMetadata?: Record<string, string>;
}

export interface R2Bucket {
  put(
    key: string,
    value: ArrayBuffer | ReadableStream | string,
    options?: {
      httpMetadata?: { contentType?: string };
      customMetadata?: Record<string, string>;
    },
  ): Promise<unknown>;
  get(key: string): Promise<R2ObjectBody | null>;
  delete(key: string | string[]): Promise<void>;
}

export interface KVNamespace {
  get(key: string): Promise<string | null>;
  put(key: string, value: string, options?: { expirationTtl?: number }): Promise<void>;
}

export interface Ai {
  run(model: string, input: Record<string, unknown>): Promise<unknown>;
}

export interface Queue<T> {
  send(body: T, options?: { delaySeconds?: number }): Promise<void>;
}

export type LabJobKind = "echo" | "summarize";

export interface LabJobMessage {
  jobId: string;
  userId: string;
  kind: LabJobKind;
}

export interface LabBindings {
  DB?: D1Database;
  UPLOADS?: R2Bucket;
  AI?: Ai;
  JOBS?: Queue<LabJobMessage>;
  LAB_KV?: KVNamespace;
}

export const AI_MODEL = "@cf/meta/llama-3.1-8b-instruct";

export class LabConfigError extends Error {}

function rawEnv(): Record<string, unknown> {
  const env: object = globalThis.__nextdeployEnv ?? {};
  return env as Record<string, unknown>;
}

/** Returns the binding or throws a readable error when it isn't wired up. */
export function binding<K extends keyof LabBindings>(name: K): NonNullable<LabBindings[K]> {
  const value = rawEnv()[name] as LabBindings[K];
  if (!value) {
    throw new LabConfigError(
      `Cloudflare binding "${name}" is not available. Deploy with \`nextdeploy ship\` ` +
        "or run locally with `nextdeploy dev`.",
    );
  }
  return value as NonNullable<LabBindings[K]>;
}

export function hasBinding(name: keyof LabBindings): boolean {
  return Boolean(rawEnv()[name]);
}

/** Secrets are exposed both as Worker env bindings and on process.env. */
export function secret(name: string): string | undefined {
  const fromEnv = rawEnv()[name];
  if (typeof fromEnv === "string" && fromEnv) return fromEnv;
  const fromProcess = typeof process !== "undefined" ? process.env?.[name] : undefined;
  return fromProcess || undefined;
}

export function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

export function newId(): string {
  return crypto.randomUUID();
}
