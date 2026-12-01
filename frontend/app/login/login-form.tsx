"use client";

import { useActionState, useState } from "react";
import { loginAction, signupAction, type AuthState } from "./actions";
import { buttonPrimary, input, label } from "@/lib/lab/ui";

const initial: AuthState = {};

export default function LoginForm({ next }: { next: string }) {
  const [mode, setMode] = useState<"login" | "signup">("login");
  const [loginState, loginFormAction, loginPending] = useActionState(loginAction, initial);
  const [signupState, signupFormAction, signupPending] = useActionState(signupAction, initial);

  const isSignup = mode === "signup";
  const state = isSignup ? signupState : loginState;
  const pending = isSignup ? signupPending : loginPending;

  return (
    <div className="space-y-5">
      <div className="grid grid-cols-2 gap-1 p-1 rounded-lg bg-surface-950 border border-surface-800">
        {(["login", "signup"] as const).map((m) => (
          <button
            key={m}
            type="button"
            onClick={() => setMode(m)}
            className={`py-1.5 rounded-md text-xs font-semibold transition-colors ${
              mode === m ? "bg-surface-800 text-white" : "text-surface-400 hover:text-surface-200"
            }`}
          >
            {m === "login" ? "Sign in" : "Create account"}
          </button>
        ))}
      </div>

      <form action={isSignup ? signupFormAction : loginFormAction} className="space-y-4">
        <input type="hidden" name="next" value={next} />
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
            autoComplete={isSignup ? "new-password" : "current-password"}
            minLength={isSignup ? 8 : undefined}
            required
            className={input}
          />
        </div>
        {isSignup && (
          <div>
            <label className={label} htmlFor="invite">Invite code</label>
            <input id="invite" name="invite" type="password" required className={input} />
          </div>
        )}
        {state.error && <p className="text-xs font-mono text-rose-400">{state.error}</p>}
        <button type="submit" disabled={pending} className={`${buttonPrimary} w-full py-2.5`}>
          {pending ? "Working on the edge…" : isSignup ? "Create account" : "Sign in"}
        </button>
      </form>
    </div>
  );
}
