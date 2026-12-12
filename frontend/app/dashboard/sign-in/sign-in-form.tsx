"use client";

import { useState, type FormEvent } from "react";
import { useRouter } from "next/navigation";
import { authClient } from "@/lib/dashboard/auth-client";
import { buttonGhost, buttonPrimary, input, label } from "@/lib/lab/ui";

type Mode = "sign-in" | "sign-up";

// Must match INVITE_HEADER in lib/dashboard/auth.ts (a server-only module).
const INVITE_HEADER = "x-invite-code";

export default function SignInForm({ googleEnabled }: { googleEnabled: boolean }) {
  const router = useRouter();
  const [mode, setMode] = useState<Mode>("sign-in");
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState(false);

  async function onSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = new FormData(event.currentTarget);
    const email = String(form.get("email") ?? "").trim();
    const password = String(form.get("password") ?? "");
    setPending(true);
    setError(null);

    const { error: failed } =
      mode === "sign-in"
        ? await authClient.signIn.email({ email, password })
        : await authClient.signUp.email({
            email,
            password,
            name: String(form.get("name") ?? "").trim() || email.split("@")[0],
            fetchOptions: { headers: { [INVITE_HEADER]: String(form.get("invite") ?? "") } },
          });

    if (failed) {
      setPending(false);
      setError(failed.status === 429 ? "Too many attempts. Wait a minute and try again." : failed.message || "Sign-in failed.");
      return;
    }
    router.replace("/dashboard");
    router.refresh();
  }

  async function google() {
    setError(null);
    const { error: failed } = await authClient.signIn.social({ provider: "google", callbackURL: "/dashboard" });
    if (failed) setError(failed.message || "Google sign-in failed.");
  }

  const isSignUp = mode === "sign-up";

  return (
    <div className="space-y-5">
      <div className="grid grid-cols-2 gap-1 p-1 rounded-lg bg-surface-950 border border-surface-800">
        {(["sign-in", "sign-up"] as const).map((m) => (
          <button
            key={m}
            type="button"
            onClick={() => {
              setMode(m);
              setError(null);
            }}
            className={`py-2 rounded-md text-xs font-semibold transition-colors ${
              mode === m ? "bg-surface-800 text-white" : "text-surface-400 hover:text-surface-200"
            }`}
          >
            {m === "sign-in" ? "Sign in" : "Create account"}
          </button>
        ))}
      </div>

      {googleEnabled && (
        <>
          <button type="button" onClick={google} className={`${buttonGhost} w-full py-2.5 text-sm`}>
            Continue with Google
          </button>
          <div className="flex items-center gap-3 text-[11px] font-mono uppercase tracking-wider text-surface-500">
            <span className="h-px flex-1 bg-surface-800" />
            or email
            <span className="h-px flex-1 bg-surface-800" />
          </div>
        </>
      )}

      <form onSubmit={onSubmit} className="space-y-4">
        {isSignUp && (
          <div>
            <label className={label} htmlFor="name">Name</label>
            <input id="name" name="name" autoComplete="name" className={input} />
          </div>
        )}
        <div>
          <label className={label} htmlFor="email">Email</label>
          <input id="email" name="email" type="email" autoComplete="email" required className={input} />
        </div>
        <div>
          <label className={label} htmlFor="password">Password</label>
          <input
            id="password"
            name="password"
            type="password"
            autoComplete={isSignUp ? "new-password" : "current-password"}
            minLength={isSignUp ? 8 : undefined}
            required
            className={input}
          />
        </div>
        {isSignUp && (
          <div>
            <label className={label} htmlFor="invite">Invite code</label>
            <input id="invite" name="invite" type="password" required className={input} />
          </div>
        )}
        {error && (
          <p role="alert" className="text-xs font-mono text-rose-400">
            {error}
          </p>
        )}
        <button type="submit" disabled={pending} className={`${buttonPrimary} w-full py-2.5 text-sm`}>
          {pending ? "Working…" : isSignUp ? "Create account" : "Sign in"}
        </button>
      </form>
    </div>
  );
}
