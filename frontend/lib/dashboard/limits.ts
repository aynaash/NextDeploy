// Per-user quota on AI checks, counted from dashboard_checks in D1 so every
// Worker isolate sees the same numbers. The edge guard's KV limiter on
// /dashboard/* and Better Auth's own limits sit in front of this.

import { binding } from "@/lib/lab/env";

export const CHECKS_PER_MINUTE = 5;
export const CHECKS_PER_DAY = 50;

const MINUTE_MS = 60_000;
const DAY_MS = 24 * 60 * MINUTE_MS;

export interface Usage {
  lastMinute: number;
  lastDay: number;
}

export async function usageFor(userId: string, now = Date.now()): Promise<Usage> {
  const row = await binding("DB")
    .prepare(
      `SELECT
         SUM(CASE WHEN created_at > ?2 THEN 1 ELSE 0 END) AS last_minute,
         COUNT(*) AS last_day
       FROM dashboard_checks WHERE user_id = ?1 AND created_at > ?3`,
    )
    .bind(userId, now - MINUTE_MS, now - DAY_MS)
    .first<{ last_minute: number | null; last_day: number | null }>();
  return { lastMinute: Number(row?.last_minute ?? 0), lastDay: Number(row?.last_day ?? 0) };
}

/** The reason a new check is refused, or null when it may run. */
export function quotaError(usage: Usage): string | null {
  if (usage.lastDay >= CHECKS_PER_DAY) return `Daily limit reached: ${CHECKS_PER_DAY} checks in 24 hours.`;
  if (usage.lastMinute >= CHECKS_PER_MINUTE) return `Slow down: ${CHECKS_PER_MINUTE} checks a minute.`;
  return null;
}
