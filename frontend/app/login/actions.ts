"use server";

import { redirect } from "next/navigation";
import { binding, errorMessage, newId, secret, LabConfigError } from "@/lib/lab/env";
import { hashPassword, timingSafeEqual, verifyPassword } from "@/lib/lab/password";
import { clearSessionCookie, safeNext, setSessionCookie } from "@/lib/lab/session";

export interface AuthState {
  error?: string;
}

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;

function readCredentials(formData: FormData) {
  return {
    email: String(formData.get("email") ?? "").trim().toLowerCase(),
    password: String(formData.get("password") ?? ""),
    next: safeNext(formData.get("next")),
  };
}

export async function loginAction(_prev: AuthState, formData: FormData): Promise<AuthState> {
  const { email, password, next } = readCredentials(formData);
  if (!email || !password) return { error: "Email and password are required." };

  try {
    const user = await binding("DB")
      .prepare("SELECT id, email, password_hash FROM lab_users WHERE email = ?")
      .bind(email)
      .first<{ id: string; email: string; password_hash: string }>();
    // Hash even when the user doesn't exist so response time doesn't reveal it.
    const ok = user
      ? await verifyPassword(password, user.password_hash)
      : (await hashPassword(password), false);
    if (!user || !ok) return { error: "Invalid email or password." };
    await setSessionCookie(user);
  } catch (err) {
    return { error: err instanceof LabConfigError ? err.message : `Sign-in failed: ${errorMessage(err)}` };
  }
  redirect(next);
}

export async function signupAction(_prev: AuthState, formData: FormData): Promise<AuthState> {
  const { email, password, next } = readCredentials(formData);
  const invite = String(formData.get("invite") ?? "");
  const expected = secret("LAB_INVITE_CODE");

  if (!expected) return { error: "Sign-up is disabled (LAB_INVITE_CODE is not set)." };
  if (!timingSafeEqual(invite, expected)) return { error: "Invalid invite code." };
  if (!EMAIL_RE.test(email)) return { error: "Enter a valid email address." };
  if (password.length < 8) return { error: "Password must be at least 8 characters." };

  try {
    const user = { id: newId(), email };
    await binding("DB")
      .prepare("INSERT INTO lab_users (id, email, password_hash, created_at) VALUES (?, ?, ?, ?)")
      .bind(user.id, user.email, await hashPassword(password), Date.now())
      .run();
    await setSessionCookie(user);
  } catch (err) {
    const msg = errorMessage(err);
    if (/UNIQUE/i.test(msg)) return { error: "An account with that email already exists." };
    return { error: err instanceof LabConfigError ? msg : `Sign-up failed: ${msg}` };
  }
  redirect(next);
}

export async function logoutAction(): Promise<void> {
  await clearSessionCookie();
  redirect("/login");
}
