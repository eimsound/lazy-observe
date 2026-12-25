import assert from "node:assert/strict";
import { test } from "vitest";

import type { AiSettings } from "../lib/api/ai.ts";
import {
  INITIAL_AI_SETTINGS_FORM,
  applySavedAiSettings,
  buildAiSettingsUpdatePayload,
  patchAiDraft, patchProviderSetting, isRetentionShortened, parseNullableInt,
  requestClearAiApiKey,
  setAiApiKeyDraft,
  syncServerAiSettings,
} from "./ai-settings-state.ts";

const SERVER_SETTINGS: AiSettings = {
  issue_analysis_retry_count: 1, issue_analysis_context_budget_bytes: 24576,
  issue_analysis_history_retention_days: null, issue_analysis_max_output_tokens: null,
  issue_analysis_connect_timeout_seconds: 3, issue_analysis_total_timeout_seconds: 300,
  issue_analysis_inherited_history_retention_seconds: 1209600,
  provider_settings: {},
  provider_field_specs: { openai: [], deepseek: [
    { key: "thinking.type", kind: "enum", options: ["enabled", "disabled"], default: "enabled", description: "" },
    { key: "reasoning_effort", kind: "enum", options: ["low", "high", "max"], default: "high", description: "" },
  ] },
  enabled: true,
  provider: "openai",
  base_url: "https://api.openai.com",
  model: "gpt-4o-mini",
  max_tokens: 1024,
  has_api_key: true,
  source: "database",
  updated_by: "admin",
};

test("typing a new API key after clicking clear resets clear_api_key", () => {
  let state = syncServerAiSettings(INITIAL_AI_SETTINGS_FORM, SERVER_SETTINGS);
  state = requestClearAiApiKey(state);
  assert.equal(state.clearKey, true);
  assert.equal(state.apiKeyDraft, "");

  state = setAiApiKeyDraft(state, "sk-new-secret-key");
  assert.equal(state.clearKey, false);

  const payload = buildAiSettingsUpdatePayload(state);
  assert.equal(payload.api_key, "sk-new-secret-key");
  assert.equal(payload.clear_api_key, false);
});

test("server refetch does not clobber dirty unsaved draft edits", () => {
  let state = syncServerAiSettings(INITIAL_AI_SETTINGS_FORM, SERVER_SETTINGS);
  state = patchAiDraft(state, { model: "gpt-4.1" });
  assert.equal(state.dirty, true);

  const afterRefetch = syncServerAiSettings(state, {
    ...SERVER_SETTINGS,
    model: "gpt-4o-mini",
  });
  assert.equal(afterRefetch.draft?.model, "gpt-4.1");
  assert.equal(afterRefetch.dirty, true);

  const afterSave = applySavedAiSettings({
    ...SERVER_SETTINGS,
    model: "gpt-4.1",
  });
  assert.equal(afterSave.dirty, false);
  assert.equal(afterSave.clearKey, false);
  assert.equal(afterSave.apiKeyDraft, "");
});

test("clicking clear API key clears any previously typed key draft", () => {
  let state = syncServerAiSettings(INITIAL_AI_SETTINGS_FORM, SERVER_SETTINGS);
  state = setAiApiKeyDraft(state, "sk-temp");
  state = requestClearAiApiKey(state);

  const payload = buildAiSettingsUpdatePayload(state);
  assert.equal(payload.api_key, undefined);
  assert.equal(payload.clear_api_key, true);
});

test("buildAiSettingsUpdatePayload propagates expected_revision when server supplied revision", () => {
  const state = syncServerAiSettings(INITIAL_AI_SETTINGS_FORM, {
    ...SERVER_SETTINGS,
    revision: 7,
  });
  const payload = buildAiSettingsUpdatePayload(state);
  assert.equal(payload.expected_revision, 7);
});

test("retention compares effective seconds across explicit and inherited policies", () => {
  const saved = { ...SERVER_SETTINGS, issue_analysis_history_retention_days: 30 };
  assert.equal(isRetentionShortened(saved, null), true);
  assert.equal(isRetentionShortened(SERVER_SETTINGS, 7), true);
  assert.equal(isRetentionShortened(SERVER_SETTINGS, 14), false);
  assert.equal(isRetentionShortened(SERVER_SETTINGS, 30), false);
  assert.equal(isRetentionShortened({ ...SERVER_SETTINGS, issue_analysis_inherited_history_retention_seconds: 1209601 }, 14), true);
});

test("provider changes reset fields and disabling thinking keeps the selected effort", () => {
  let state = patchAiDraft(applySavedAiSettings(SERVER_SETTINGS), { provider: "deepseek" });
  assert.deepEqual(state.draft?.provider_settings, { "thinking.type": "enabled", reasoning_effort: "high" });
  state = patchProviderSetting(state, "reasoning_effort", "max");
  state = patchProviderSetting(state, "thinking.type", "disabled");
  assert.deepEqual(buildAiSettingsUpdatePayload(state).provider_settings,
    { "thinking.type": "disabled", reasoning_effort: "max" });
  assert.deepEqual(patchAiDraft(state, { provider: "openai" }).draft?.provider_settings, {});
});

test("empty optional fields send null and the update excludes server metadata", () => {
  assert.equal(parseNullableInt(""), null);
  assert.equal(parseNullableInt("1234"), 1234);
  assert.throws(() => parseNullableInt("1.5"));
  const payload = buildAiSettingsUpdatePayload(applySavedAiSettings(SERVER_SETTINGS));
  assert.equal(payload.issue_analysis_history_retention_days, null);
  assert.equal(payload.issue_analysis_max_output_tokens, null);
  assert.equal(payload.issue_analysis_context_budget_bytes, 24576);
  assert.equal(payload.issue_analysis_retry_count, 1);
  assert.equal(payload.issue_analysis_connect_timeout_seconds, 3);
  assert.equal(payload.issue_analysis_total_timeout_seconds, 300);
  for (const key of ["provider_field_specs", "issue_analysis_inherited_history_retention_seconds",
    "revision", "source", "updated_by", "has_api_key"]) assert.ok(!(key in payload));
});
