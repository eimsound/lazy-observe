import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  AlertCircle,
  CheckCircle2,
  KeyRound,
  Loader2,
  Lock,
  PlugZap,
  Save,
  Sparkles,
} from "lucide-react";
import {
  getAiSettings,
  getAiStatus,
  providerDefaultBaseUrl,
  testAi,
  updateAiSettings,
  AI_PROVIDERS,
} from "@/lib/api/ai";
import { ApiError } from "@/lib/api/client";
import { AgentTokensCard, RegisteredAgentsCard } from "@/components/settings/ai-agent-cards";
import { IssueAiFields } from "@/components/settings/issue-ai-fields";
import { ProjectAiCard } from "@/components/settings/project-ai-card";
import { useEffectiveRole } from "@/lib/auth/use-effective-role";
import { hasCapability } from "@/lib/auth/permissions";
import {
  INITIAL_AI_SETTINGS_FORM,
  applySavedAiSettings,
  buildAiSettingsUpdatePayload,
  patchAiDraft,
  patchProviderSetting,
  requestClearAiApiKey,
  setAiApiKeyDraft,
  syncServerAiSettings,
  type AiSettingsFormState,
} from "./ai-settings-state";
import { PageContainer } from "@/components/layout/page";
import { EmptyState } from "@/components/common/empty-state";
import { HelpTip } from "@/components/common/help-tip";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import {
  Card,
  CardContent,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { Label } from "@/components/ui/label";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { queryViewState } from "./query-view-state";

/**
 * AI settings (/settings/ai, admin). Administrators can enable AI, pick a
 * provider (OpenAI / DeepSeek / Anthropic / Ollama, all OpenAI-compatible
 * where applicable), optionally override the base URL, set the model, and
 * store the BYO API key. The key is sealed server-side, never returned to the
 * browser (only `has_api_key` is reported), and the provider client hot-swaps
 * without a restart. A "test connection" button verifies the live endpoint.
 */
export function AiSettingsPage() {
  const { t } = useTranslation();
  const role = useEffectiveRole();
  const canManage = hasCapability(role, "ai:manage");
  const queryClient = useQueryClient();

  const statusQuery = useQuery({
    queryKey: ["ai-status"],
    queryFn: ({ signal }) => getAiStatus(signal),
    enabled: canManage,
    retry: false,
  });
  const settingsQuery = useQuery({
    queryKey: ["ai-settings"],
    queryFn: ({ signal }) => getAiSettings(signal),
    enabled: canManage,
    refetchOnWindowFocus: false,
    retry: false,
  });

  const [form, setForm] = useState<AiSettingsFormState>(INITIAL_AI_SETTINGS_FORM);
  const test = useMutation({ mutationFn: testAi });
  const testResult = test.data;

  // Derive the effective form state from server data unless the user has unsaved edits.
  const effectiveForm = settingsQuery.data
    ? syncServerAiSettings(form, settingsQuery.data)
    : form;
  const { draft, apiKeyDraft, clearKey } = effectiveForm;

  function updateForm(updater: (current: AiSettingsFormState) => AiSettingsFormState) {
    setForm((prev) => {
      const base = settingsQuery.data ? syncServerAiSettings(prev, settingsQuery.data) : prev;
      return updater(base);
    });
  }

  const save = useMutation({
    mutationFn: () => {
      if (!effectiveForm.draft) throw new ApiError("no settings", 400);
      return updateAiSettings(buildAiSettingsUpdatePayload(effectiveForm));
    },
    onSuccess: (saved) => {
      setForm(applySavedAiSettings(saved));
      test.reset();
      queryClient.setQueryData(["ai-settings"], saved);
      void queryClient.invalidateQueries({ queryKey: ["ai-status"] });
    },
  });

  if (!canManage) {
    return (
      <PageContainer className="max-w-5xl">
        <Card>
          <CardContent className="py-16">
            <EmptyState
              icon={<Lock className="size-6" />}
              title={t("aiSettings.forbiddenTitle")}
              desc={t("aiSettings.forbiddenDesc")}
            />
          </CardContent>
        </Card>
      </PageContainer>
    );
  }

  const status = statusQuery.data;
  const enabled = status?.enabled ?? settingsQuery.data?.enabled ?? false;
  const statusState = queryViewState({
    hasData: statusQuery.data !== undefined,
    isLoading: statusQuery.isLoading,
    isError: statusQuery.isError,
    isEmpty: false,
  });
  const settingsState = queryViewState({
    hasData: draft !== null,
    isLoading: settingsQuery.isLoading,
    isError: settingsQuery.isError,
    isEmpty: false,
  });

  function setProvider(provider: string) {
    if (!draft) return;
    // When the base URL is empty or still the previous provider's default,
    // switch it to the newly selected provider's default.
    const previousDefault = providerDefaultBaseUrl(draft.provider);
    const base_url =
      draft.base_url === "" || draft.base_url === previousDefault
        ? providerDefaultBaseUrl(provider)
        : draft.base_url;
    updateForm((prev) => {
      const patched = patchAiDraft(prev, { provider, base_url });
      if (provider === "ollama" && prev.draft?.has_api_key && prev.apiKeyDraft.trim() === "") {
        return { ...patched, clearKey: true };
      }
      return patched;
    });
  }

  return (
    <PageContainer className="max-w-5xl space-y-6">

      {/* Status */}
      <Card>
        <CardHeader className="flex-row flex-wrap items-center justify-between gap-2 border-b p-4">
          <CardTitle className="flex items-center gap-2 text-sm">
            <Sparkles className="size-3.5" />
            {t("aiSettings.statusSection")}
          </CardTitle>
          <div className="flex items-center gap-2">
            <Button size="sm" variant="outline" className="[&_svg]:size-3.5" onClick={() => test.mutate()}
              disabled={!enabled || test.isPending || save.isPending}>
              {test.isPending ? <Loader2 className="animate-spin" /> : <PlugZap />}
              {test.isPending ? t("aiSettings.testing") : t("aiSettings.testConnection")}
            </Button>
            <HelpTip content={t("aiSettings.gatewayHint")} />
          </div>
        </CardHeader>
        <CardContent className="space-y-3 p-4">
          {statusState === "stale" && (
            <QueryStaleNotice
              isRetrying={statusQuery.isFetching}
              onRetry={() => void statusQuery.refetch()}
            />
          )}
          {statusState === "pending" ? (
            <div className="space-y-2">
              <Skeleton className="h-5 w-40" />
              <Skeleton className="h-5 w-56" />
            </div>
          ) : statusState === "error" ? (
            <QueryErrorState error={statusQuery.error} onRetry={() => void statusQuery.refetch()} />
          ) : (
            <dl className="grid grid-cols-1 gap-3 sm:grid-cols-3">
              <Field label={t("aiSettings.statusLabel")}>
                <span
                  className={
                    "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-xs font-medium " +
                    (enabled
                      ? "border-vital-good/30 bg-vital-good/10 text-vital-good"
                      : "border-border bg-muted/50 text-muted-foreground")
                  }
                >
                  <span
                    className={
                      "inline-block size-1.5 rounded-full " +
                      (enabled ? "bg-vital-good" : "bg-muted-foreground")
                    }
                    aria-hidden
                  />
                  {enabled ? t("aiSettings.enabled") : t("aiSettings.disabled")}
                </span>
              </Field>
              <Field label={t("aiSettings.provider")}>
                <span className="text-sm text-foreground">
                  {status?.provider || t("aiSettings.notConfigured")}
                </span>
              </Field>
              <Field label={t("aiSettings.model")}>
                <span className="break-all font-mono text-xs text-foreground">
                  {status?.model || t("aiSettings.notConfigured")}
                </span>
              </Field>
            </dl>
          )}

          {test.isError && (
            <div className="flex flex-wrap items-center gap-2 text-xs text-destructive" role="alert">
              <AlertCircle className="size-3.5" />{t("aiSettings.testError")}
              {test.error instanceof ApiError && test.error.executed_from && (
                <span>{t("aiSettings.origin")} · {test.error.executed_from}</span>
              )}
              {test.error instanceof ApiError && test.error.kind && (
                <span>{t("aiSettings.kind")} · {test.error.kind}</span>
              )}
            </div>
          )}
          {testResult && (
            <div role="status" className="flex flex-wrap items-center gap-x-4 gap-y-2 break-all text-xs">
              <span className="inline-flex items-center gap-1.5 font-medium text-vital-good">
                <CheckCircle2 className="size-3.5" />{t("aiSettings.testSuccess")}
              </span>
              <span>{t("aiSettings.origin")} · {testResult.executed_from}</span>
              <span className="tabular-nums">{t("aiSettings.testLatency", { ms: testResult.latency_ms })}</span>
              <span>{t("aiSettings.model")} · {testResult.model}</span>
              <span>{t("aiSettings.testEcho", { echo: testResult.echo })}</span>
              {testResult.finish_reason && <span>{t("aiSettings.finishReason")} · {testResult.finish_reason}</span>}
              {testResult.provider_request_id && <span>{t("aiSettings.requestId")} · {testResult.provider_request_id}</span>}
            </div>
          )}
        </CardContent>
      </Card>

      {/* Configuration (admin) */}
      <Card>
        <CardHeader className="border-b p-4">
          <CardTitle className="flex items-center gap-2 text-sm">
            <KeyRound className="size-3.5" />
            {t("aiSettings.configSection")}
          </CardTitle>
        </CardHeader>
        <CardContent className="space-y-3 p-4">
          {settingsState === "stale" && (
            <QueryStaleNotice
              isRetrying={settingsQuery.isFetching}
              onRetry={() => void settingsQuery.refetch()}
            />
          )}
          {settingsState === "pending" ? (
            <div className="space-y-2">
              <Skeleton className="h-8 w-full" />
              <Skeleton className="h-8 w-full" />
              <Skeleton className="h-8 w-full" />
            </div>
          ) : settingsState === "error" ? (
            <QueryErrorState
              error={settingsQuery.error}
              forbiddenTitle={t("aiSettings.forbiddenTitle")}
              forbiddenDesc={t("aiSettings.forbiddenDesc")}
              onRetry={() => void settingsQuery.refetch()}
            />
          ) : draft && settingsQuery.data ? (
            <form onSubmit={(event) => { event.preventDefault(); save.mutate(); }}>
              <fieldset disabled={save.isPending} className="space-y-3">
                <div className="flex items-center justify-between gap-4">
                  <div className="flex items-center gap-1.5">
                    <Label className="text-xs" htmlFor="ai-enabled">{t("aiSettings.enableLabel")}</Label>
                    <HelpTip content={t("aiSettings.privacyNote")} />
                  </div>
                  <Switch
                    id="ai-enabled"
                    checked={draft.enabled}
                    onCheckedChange={(on) => updateForm((prev) => patchAiDraft(prev, { enabled: on }))}
                  />
                </div>

                {settingsQuery.data.enabled && !draft.enabled && (
                  <p role="alert" className="rounded-md bg-destructive/10 p-3 text-xs font-medium text-destructive">
                    {t("aiSettings.disableWarning")}
                  </p>
                )}
                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <div className="space-y-1">
                    <Label className="text-xs" htmlFor="ai-provider">{t("aiSettings.provider")}</Label>
                    <Select value={draft.provider} disabled={save.isPending} onValueChange={setProvider}>
                      <SelectTrigger className="h-8 text-xs [&>svg]:size-3.5" id="ai-provider">
                        <SelectValue placeholder={t("aiSettings.providerPlaceholder")} />
                      </SelectTrigger>
                      <SelectContent>
                        {AI_PROVIDERS.map((p) => (
                          <SelectItem key={p.id} value={p.id}>
                            {p.label}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1">
                    <Label className="text-xs" htmlFor="ai-model">{t("aiSettings.model")}</Label>
                    <Input className="h-8 text-xs"
                      id="ai-model" name="model" autoComplete="off" spellCheck={false} required={draft.enabled}
                      value={draft.model}
                      placeholder={draft.provider === "deepseek" ? "deepseek-chat" : "gpt-4o-mini"}
                      onChange={(e) => updateForm((prev) => patchAiDraft(prev, { model: e.target.value }))}
                    />
                  </div>
                </div>

                <div className="space-y-1">
                  <div className="flex items-center gap-1.5">
                    <Label className="text-xs" htmlFor="ai-base-url">{t("aiSettings.baseUrl")}</Label>
                    <HelpTip content={t("aiSettings.baseUrlHint")} />
                  </div>
                  <Input className="h-8 text-xs"
                    id="ai-base-url" name="base_url" type="url" autoComplete="off" spellCheck={false}
                    value={draft.base_url}
                    placeholder={providerDefaultBaseUrl(draft.provider) || "https://…"}
                    onChange={(e) => updateForm((prev) => patchAiDraft(prev, { base_url: e.target.value }))}
                  />
                </div>

                <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                  <div className="space-y-1">
                    <Label className="text-xs" htmlFor="ai-key">{t("aiSettings.apiKey")}</Label>
                    <Input className="h-8 text-xs"
                      id="ai-key" name="api_key" data-lo-block
                      type="password"
                      autoComplete="new-password"
                      value={apiKeyDraft}
                      placeholder={
                        draft.has_api_key
                          ? t("aiSettings.keyStoredPlaceholder")
                          : t("aiSettings.keyEmptyPlaceholder")
                      }
                      onChange={(e) => updateForm((prev) => setAiApiKeyDraft(prev, e.target.value))}
                    />
                  </div>
                  <div className="space-y-1">
                    <Label className="text-xs" htmlFor="ai-max-tokens">{t("aiSettings.maxTokens")}</Label>
                    <Input className="h-8 text-xs"
                      id="ai-max-tokens" name="max_tokens" autoComplete="off"
                      type="number"
                      min={1} required
                      value={draft.max_tokens || ""}
                      onChange={(e) =>
                        updateForm((prev) =>
                          patchAiDraft(prev, { max_tokens: Number(e.target.value) || 0 }),
                        )
                      }
                    />
                  </div>
                </div>

                <IssueAiFields
                  saved={settingsQuery.data}
                  draft={draft}
                  patch={(patch) => updateForm((prev) => patchAiDraft(prev, patch))}
                  setProviderSetting={(key, value) => updateForm((prev) => patchProviderSetting(prev, key, value))}
                />
                <div className="flex flex-wrap items-center gap-2 border-t pt-3">
                  <Button
                    type="submit" size="sm"
                    disabled={save.isPending || test.isPending}
                    className="[&_svg]:size-3.5"
                  >
                    {save.isPending ? (
                      <Loader2 className="size-3.5 animate-spin" />
                    ) : (
                      <Save className="size-3.5" />
                    )}
                    {t("aiSettings.save")}
                  </Button>
                  {draft.has_api_key && !clearKey && (
                    <Button
                      type="button" size="sm" variant="outline"
                      disabled={save.isPending}
                      onClick={() => updateForm((prev) => requestClearAiApiKey(prev))}
                    >
                      {t("aiSettings.clearKey")}
                    </Button>
                  )}
                  {clearKey && (
                    <span className="text-xs text-muted-foreground">{t("aiSettings.clearKeyHint")}</span>
                  )}
                </div>
                {save.isError && (
                  <div className="flex items-center gap-2 text-xs text-destructive" role="alert">
                    <AlertCircle className="size-3.5" />
                    {save.error instanceof ApiError ? save.error.message : t("aiSettings.saveError")}
                  </div>
                )}
                {save.isSuccess && !effectiveForm.dirty && (
                  <div role="status" className="flex items-center gap-2 text-xs text-vital-good">
                    <CheckCircle2 className="size-3.5" />
                    {t("aiSettings.saveSuccess")}
                  </div>
                )}
              </fieldset>
            </form>
          ) : null}
        </CardContent>
      </Card>

      <ProjectAiCard />
      <AgentTokensCard />
      <RegisteredAgentsCard />
    </PageContainer>
  );
}

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="min-w-0 space-y-1">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}
