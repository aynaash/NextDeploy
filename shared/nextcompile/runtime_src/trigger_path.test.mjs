// @ts-check
import { test } from "node:test";
import assert from "node:assert/strict";
import { isInternalTriggerPath } from "./trigger_path.mjs";

void test("isInternalTriggerPath: every spelling that reaches a cron or queue route", () => {
  for (const path of ["/api/cron", "/api/cron/", "/docs/api/cron", "/api/%63ron", "//api//cron", "/API/CRON", "/api/queue", "/api/queue/jobs"]) {
    assert.equal(isInternalTriggerPath(path), true, path);
  }
  for (const path of ["/", "/api/cronjob", "/api/crons/list", "/blog/cron", "/api/queueing-docs"]) {
    assert.equal(isInternalTriggerPath(path), false, path);
  }
});

void test("isInternalTriggerPath: a path that cannot be decoded counts as protected", () => {
  assert.equal(isInternalTriggerPath("/api/%zz"), true);
});
