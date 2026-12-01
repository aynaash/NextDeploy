// Session cookie that matches NextDeploy's edge guard contract
// (shared/nextcompile/runtime_src/guard.mjs):
//   "<base64url(JSON payload)>.<base64url(HMAC-SHA256(payloadB64url, AUTH_SECRET))>"
// The payload must carry a numeric `exp` (unix seconds). The guard verifies it at
// the edge before /app/* renders; the app verifies it again to learn who the user
// is (and so the lab also works under plain `next dev`, where no guard runs).

import { cookies } from "next/headers";
import { redirect } from "next/navigation";
import { secret, LabConfigError } from "./env";
import { timingSafeEqual } from "./password";

export const SESSION_COOKIE = "session";
const SESSION_TTL_SECONDS = 60 * 60 * 24 * 7;

export interface SessionUser {
  sub: string;
  email: string;
  exp: number;
}

function bytesToB64url(bytes: Uint8Array): string {
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function b64urlToString(s: string): string {
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob(b64);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return new TextDecoder().decode(bytes);
}

function authSecret(): string {
  const value = secret("AUTH_SECRET");
  if (!value) {
    throw new LabConfigError(
      'AUTH_SECRET is not set. Run `nextdeploy secrets set AUTH_SECRET "$(openssl rand -hex 32)"`.',
    );
  }
  return value;
}

async function hmac(message: string, key: string): Promise<string> {
  const cryptoKey = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(key),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const sig = await crypto.subtle.sign("HMAC", cryptoKey, new TextEncoder().encode(message));
  return bytesToB64url(new Uint8Array(sig));
}

export async function signSession(user: { id: string; email: string }): Promise<string> {
  const payload: SessionUser = {
    sub: user.id,
    email: user.email,
    exp: Math.floor(Date.now() / 1000) + SESSION_TTL_SECONDS,
  };
  const encoded = bytesToB64url(new TextEncoder().encode(JSON.stringify(payload)));
  return `${encoded}.${await hmac(encoded, authSecret())}`;
}

export async function verifySession(value: string | undefined): Promise<SessionUser | null> {
  if (!value) return null;
  const dot = value.indexOf(".");
  if (dot <= 0) return null;
  const payload = value.slice(0, dot);
  const sig = value.slice(dot + 1);
  if (!timingSafeEqual(sig, await hmac(payload, authSecret()))) return null;
  try {
    const data = JSON.parse(b64urlToString(payload)) as SessionUser;
    if (typeof data.exp !== "number" || data.exp * 1000 < Date.now()) return null;
    if (typeof data.sub !== "string" || typeof data.email !== "string") return null;
    return data;
  } catch {
    return null;
  }
}

export async function getSessionUser(): Promise<SessionUser | null> {
  const store = await cookies();
  return verifySession(store.get(SESSION_COOKIE)?.value);
}

/** For pages and server actions under /app: redirects to /login when signed out. */
export async function requireUser(next = "/app"): Promise<SessionUser> {
  const user = await getSessionUser();
  if (!user) redirect(`/login?next=${encodeURIComponent(next)}`);
  return user;
}

export async function setSessionCookie(user: { id: string; email: string }): Promise<void> {
  const store = await cookies();
  store.set(SESSION_COOKIE, await signSession(user), {
    httpOnly: true,
    secure: process.env.NODE_ENV === "production",
    sameSite: "lax",
    path: "/",
    maxAge: SESSION_TTL_SECONDS,
  });
}

export async function clearSessionCookie(): Promise<void> {
  const store = await cookies();
  store.delete(SESSION_COOKIE);
}

/** Only allow same-site relative redirect targets after login. */
export function safeNext(value: unknown): string {
  const next = typeof value === "string" ? value : "";
  if (!next.startsWith("/") || next.startsWith("//") || next.startsWith("/\\")) return "/app";
  return next;
}
