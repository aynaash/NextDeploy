// Better Auth for the test dashboard (/dashboard), on the D1 binding.
//
// Better Auth 1.7 takes a D1 binding as `database` directly: its Kysely
// adapter spots batch/exec/prepare and uses its D1 dialect. The binding only
// exists inside a request (NextDeploy's Worker sets globalThis.__nextdeployEnv),
// so the instance is built on first use and kept per binding.
//
// This is separate from the /app lab's login: that one issues the HMAC cookie
// NextDeploy's edge guard checks on /app/*. Nothing here touches that cookie.

import { betterAuth } from "better-auth";
import { APIError, createAuthMiddleware } from "better-auth/api";
import { binding, secret, LabConfigError } from "@/lib/lab/env";
import { timingSafeEqual } from "@/lib/lab/password";

/** Header the sign-up form sends the invite code in. */
export const INVITE_HEADER = "x-invite-code";

type AuthOptions = Parameters<typeof betterAuth>[0];

/** Google is on only when both of its secrets are set. */
export function googleCredentials(): { clientId: string; clientSecret: string } | null {
  const clientId = secret("GOOGLE_CLIENT_ID");
  const clientSecret = secret("GOOGLE_CLIENT_SECRET");
  return clientId && clientSecret ? { clientId, clientSecret } : null;
}

function authSecret(): string {
  const value = secret("BETTER_AUTH_SECRET");
  if (!value) {
    throw new LabConfigError(
      'BETTER_AUTH_SECRET is not set. Run `nextdeploy secrets set BETTER_AUTH_SECRET "$(openssl rand -hex 32)"`.',
    );
  }
  return value;
}

// Email sign-up needs the lab's invite code, so strangers can't register.
const requireInvite = createAuthMiddleware(async (ctx) => {
  if (ctx.path !== "/sign-up/email") return;

  const expected = secret("LAB_INVITE_CODE");
  if (!expected) {
    throw new APIError("FORBIDDEN", { message: "Sign-up is disabled (LAB_INVITE_CODE is not set)." });
  }
  if (!timingSafeEqual(ctx.headers?.get(INVITE_HEADER) ?? "", expected)) {
    throw new APIError("FORBIDDEN", { message: "Invalid invite code." });
  }
});

function buildAuth(db: unknown) {
  const google = googleCredentials();

  return betterAuth({
    secret: authSecret(),
    // Taken from each request's Host header, never from request.url: on
    // Workers, Next builds request.url from the host and port NextDeploy
    // starts it with (https://localhost:443/...), so an inferred base URL
    // would reject every real Origin and break Google's callback URL.
    // A browser can't set Host, and Cloudflare only routes these hosts here.
    baseURL: { allowedHosts: ["nextdeploy.org", "*.workers.dev", "localhost:*", "127.0.0.1:*"] },
    database: db as AuthOptions["database"],
    emailAndPassword: { enabled: true, minPasswordLength: 8 },
    socialProviders: google ? { google } : {},
    hooks: { before: requireInvite },
    // Counted in D1, so every Worker isolate sees the same numbers.
    rateLimit: {
      enabled: true,
      storage: "database",
      window: 60,
      max: 30,
      customRules: {
        "/sign-in/email": { window: 60, max: 5 },
        "/sign-up/email": { window: 3600, max: 5 },
      },
    },
    // Cloudflare sets cf-connecting-ip and overwrites any client value.
    advanced: { ipAddress: { ipAddressHeaders: ["cf-connecting-ip"] } },
  });
}

export type Auth = ReturnType<typeof buildAuth>;

const instances = new WeakMap<object, Auth>();

export function getAuth(): Auth {
  const db = binding("DB");
  let auth = instances.get(db);
  if (!auth) {
    auth = buildAuth(db);
    instances.set(db, auth);
  }
  return auth;
}
