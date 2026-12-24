import { useTranslation } from "react-i18next";
import { HelpTip } from "@/components/common/help-tip";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { issueAiBounds, type AiSettings } from "@/lib/api/ai-contract";
import { isRetentionShortened, parseNullableInt } from "@/routes/ai-settings-state";

type NumberField = keyof typeof issueAiBounds;

export function IssueAiFields({ draft, saved, patch, setProviderSetting }: {
  draft: AiSettings;
  saved: AiSettings;
  patch: (fields: Partial<AiSettings>) => void;
  setProviderSetting: (key: string, value: string) => void;
}) {
  const { t } = useTranslation();
  const seconds = saved.issue_analysis_inherited_history_retention_seconds;
  const days = seconds / 86400;
  const hours = seconds / 3600;
  const duration = Number.isInteger(days)
    ? t(days === 1 ? "aiSettings.day" : "aiSettings.days", { count: days })
    : Number.isInteger(hours)
      ? t(hours === 1 ? "aiSettings.hour" : "aiSettings.hours", { count: hours })
      : seconds + " s";
  const bytes = draft.issue_analysis_context_budget_bytes;
  const retention = draft.issue_analysis_history_retention_days;
  const fields: [NumberField, string, string?][] = [
    ["issue_analysis_retry_count", t("aiSettings.retries")],
    ["issue_analysis_context_budget_bytes", t("aiSettings.contextBudget"),
      Number.isFinite(bytes) ? (bytes % 1024 === 0 ? bytes / 1024 + " KiB" : bytes + " B") : undefined],
    ["issue_analysis_history_retention_days", t("aiSettings.retention"),
      retention === null ? t("aiSettings.inherited", { duration }) : undefined],
    ["issue_analysis_max_output_tokens", t("aiSettings.outputTokens")],
    ["issue_analysis_connect_timeout_seconds", t("aiSettings.connectTimeout")],
    ["issue_analysis_total_timeout_seconds", t("aiSettings.totalTimeout")],
  ];
  return (
    <section className="space-y-3 border-t pt-4">
      <h3 className="text-sm font-semibold">{t("aiSettings.issueAnalysis")}</h3>
      <div className="grid items-end gap-3 sm:grid-cols-2 lg:grid-cols-3">
        {fields.map(([key, label, detail]) => {
          const [min, max] = issueAiBounds[key];
          const optional = key === "issue_analysis_history_retention_days" || key === "issue_analysis_max_output_tokens";
          const value = draft[key];
          return (
            <div key={key} className="space-y-1.5">
              <div className="flex flex-wrap items-center gap-2">
                <Label className="text-xs" htmlFor={key}>{label}</Label>
                {detail && <span className="text-xs tabular-nums text-muted-foreground">{detail}</span>}
              </div>
              <Input
                className="h-8 text-xs tabular-nums" id={key} name={key} type="number" autoComplete="off"
                required={!optional} min={min} max={max} step={1}
                placeholder={key === "issue_analysis_max_output_tokens" && draft.provider === "anthropic"
                  ? "Anthropic · 16384" : min + "–" + max}
                value={value === null || Number.isNaN(value) ? "" : value}
                onChange={({ target }) => {
                  const next = target.valueAsNumber;
                  patch({ [key]: optional && (target.value === "" || Number.isSafeInteger(next))
                    ? parseNullableInt(target.value) : next });
                }}
              />
            </div>
          );
        })}
      </div>
      {isRetentionShortened(saved, retention) && (
        <p role="alert" className="rounded-md bg-destructive/10 p-3 text-xs font-medium text-destructive">
          {t("aiSettings.shortenWarning")}
        </p>
      )}
      <div className="grid gap-3 empty:hidden sm:grid-cols-2">
        {draft.provider_field_specs[draft.provider]?.map((field) => (
          <div key={field.key} className="space-y-1.5">
            <div className="flex items-center gap-1.5">
              <Label className="text-xs" htmlFor={"ai-" + field.key}>{field.key}</Label>
              <HelpTip content={field.key === "thinking.type" ? t("aiSettings.thinkingHint")
                : field.key === "reasoning_effort" ? t("aiSettings.effortHint") : field.description} />
            </div>
            <Select value={draft.provider_settings[field.key] ?? field.default}
              onValueChange={(option) => setProviderSetting(field.key, option)}>
              <SelectTrigger className="h-8 text-xs [&>svg]:size-3.5" id={"ai-" + field.key}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {field.options.map((option) => <SelectItem key={option} value={option}>{option}</SelectItem>)}
              </SelectContent>
            </Select>
          </div>
        ))}
      </div>
    </section>
  );
}
