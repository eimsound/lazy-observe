import type { ReactNode } from "react";
import type { UseQueryResult } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { ApiError } from "@/lib/api/client";
import type { IssueAiAttempt } from "@/lib/api/ai";
import { QueryErrorState } from "@/components/common/query-error-state";

export function DiagnosticResult<T>({ query, missing, children }: {
  query: UseQueryResult<T>;
  missing?: string;
  children: (data: T) => ReactNode;
}) {
  const { t } = useTranslation();
  if (query.isPending) return <div role="status">{t("common.loading")}</div>;
  if (query.isError) {
    if (query.error instanceof ApiError && query.error.status === 404) {
      return <div role="status" className="text-muted-foreground">{missing ?? t("aiAnalysis.expired")}</div>;
    }
    return <QueryErrorState error={query.error} onRetry={() => void query.refetch()} />;
  }
  return children(query.data);
}

export function DiagnosticFields({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 text-xs tabular-nums">
      {rows.map(([label, value]) => value != null && value !== "" && (
        <div className="contents" key={label}>
          <dt className="text-muted-foreground">{label}</dt>
          <dd className="min-w-0 whitespace-pre-wrap wrap-anywhere">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

export function ThinkingConfig({ config }: { config: IssueAiAttempt["thinking_config"] }) {
  if (!config) return null;
  return (
    <span className="font-mono">
      {[config.thinking && `thinking.type = ${config.thinking.type}`,
        config.reasoning_effort && `reasoning_effort = ${config.reasoning_effort}`].filter(Boolean).join(" · ")}
    </span>
  );
}

export function DiagnosticText({ label, text, prose }: { label: string; text: string; prose?: boolean }) {
  return (
    <details>
      <summary className="cursor-pointer py-2 text-xs font-medium hover:underline focus-visible:ring-2 focus-visible:ring-ring">
        {label}
      </summary>
      <div className="max-h-80 overflow-auto bg-muted/40 p-3 whitespace-pre-wrap wrap-anywhere">
        {prose ? <p className="text-sm leading-relaxed">{text}</p> : <pre className="whitespace-pre-wrap font-mono text-xs">{text}</pre>}
      </div>
    </details>
  );
}

export function TerminalReason({ reason }: { reason: string }) {
  const { t, i18n } = useTranslation();
  if (!/^[a-z][a-z_]*$/.test(reason)) return reason;
  const key = `aiAnalysis.reasons.${reason}`;
  return i18n.exists(key) ? t(key) : reason;
}
