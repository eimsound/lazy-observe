import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertCircle, Loader2, RefreshCw, Sparkles } from "lucide-react";
import {
  getAiStatus,
  getIssueAiAnalysis,
  requestIssueAiAnalysis,
  getIssueAiJob,
  isIssueAiJobActive,
  shouldPollIssueAiJob,
  type IssueAiAnalysisStatus,
  type IssueAiJob,
  type IssueAiAnalysis,
} from "@/lib/api/ai";
import { ApiError } from "@/lib/api/client";
import { useEffectiveRole } from "@/lib/auth/use-effective-role";
import { hasCapability } from "@/lib/auth/permissions";
import { useProject } from "@/lib/project/project-provider";
import { projectQueryKey } from "@/lib/project/project-scope";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { formatRelativeTime } from "@/lib/format";
import { ConfidenceBadge } from "@/components/ai/confidence-badge";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { Card, CardContent } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip";
import { queryViewState } from "@/routes/query-view-state";

/**
 * Minimal-footprint AI analysis card for the Issue detail page. When no analysis
 * exists it offers a generate action (member+; disabled with a tooltip when AI
 * is off); once generated it renders the summary, confidence-scored probable
 * causes and suggested actions, and surfaces a stale->refresh flow.
 */
export function IssueAiAnalysisCard({ issueId }: { issueId: string }) {
  const { t } = useTranslation();
  const role = useEffectiveRole();
  const { currentSlug: project } = useProject();
  const queryClient = useQueryClient();

  const statusQuery = useQuery({
    queryKey: ["ai-status"],
    queryFn: ({ signal }) => getAiStatus(signal),
    staleTime: 10_000,
  });

  const analysisQuery = useProjectQuery<IssueAiAnalysisStatus, ApiError>({
    queryKey: ["issue-ai", issueId],
    queryFn: ({ signal, project: activeProject }) =>
      getIssueAiAnalysis(issueId, signal, activeProject),
    retry: false,
  });

  // The detail page keys this card by project and issue. Remember the run after
  // it leaves active_job so a failed refresh can still report its outcome.
  const [trackedId, setTrackedId] = useState<number>();
  const generate = useMutation({
    mutationFn: () => requestIssueAiAnalysis(issueId, { project }),
    onSuccess: ({ job_id }) => setTrackedId(job_id),
  });
  const active = analysisQuery.data?.active_job;
  const jobId = Math.max(active?.id ?? 0, trackedId ?? 0);
  if (active && active.id > (trackedId ?? 0)) setTrackedId(active.id);
  const jobQuery = useProjectQuery<IssueAiJob, ApiError>({
    queryKey: ["issue-ai-job", jobId],
    enabled: jobId > 0,
    staleTime: ({ state }) => state.data && !isIssueAiJobActive(state.data.status) ? Infinity : 0,
    queryFn: ({ signal, project: activeProject }) => getIssueAiJob(jobId, signal, activeProject),
    refetchInterval: ({ state }) => shouldPollIssueAiJob(state.data?.status, state.error) ? 1500 : false,
    retry: false,
  });
  const run = jobQuery.data ?? (active?.id === jobId ? active : undefined);
  const terminal = run && !isIssueAiJobActive(run.status) ? run.id : undefined;
  useEffect(() => {
    if (!terminal) return;
    for (const key of ["issue-ai", "issue"]) {
      void queryClient.invalidateQueries({ queryKey: projectQueryKey(project, [key, issueId]) });
    }
  }, [terminal, project, issueId, queryClient]);

  const analysis = analysisQuery.data?.analysis;
  // Include the render before the invalidation effect starts the first result fetch.
  const awaitingResult = run?.status === "succeeded" && !analysis &&
    (analysisQuery.isFetching || (!analysisQuery.isError && analysisQuery.dataUpdatedAt <= jobQuery.dataUpdatedAt));
  const busy = generate.isPending || awaitingResult ||
    (jobId > 0 && shouldPollIssueAiJob(run?.status, jobQuery.error));
  const aiEnabled = statusQuery.data?.enabled ?? true;
  const allowed = hasCapability(role, "ai:analyze");
  const viewState = queryViewState({
    hasData: analysis !== undefined,
    isLoading: analysisQuery.isLoading,
    isError: analysisQuery.isError,
    isEmpty: analysis === null,
  });

  return (
    <Card>
      <CardContent className="min-w-0 space-y-4 p-4 wrap-anywhere">
        <div className="flex items-center justify-between gap-3">
          <div className="flex items-center gap-2">
            <div className="flex size-7 items-center justify-center rounded-md bg-primary/10 text-primary">
              <Sparkles className="size-3.5" />
            </div>
            <h3 className="text-sm font-semibold">{t("aiAnalysis.title")}</h3>
          </div>
          {analysis && (
            <RefreshButton
              busy={busy}
              disabled={!aiEnabled || !allowed}
              onClick={() => generate.mutate()}
              enabledHint={aiEnabled ? (allowed ? undefined : t("aiAnalysis.permissionHint")) : t("aiAnalysis.disabledHint")}
            />
          )}
        </div>

        {viewState === "stale" && (
          <QueryStaleNotice
            isRetrying={analysisQuery.isFetching}
            onRetry={() => void analysisQuery.refetch()}
          />
        )}

        {busy && (
          <div role="status" className="flex items-center gap-2 text-xs text-muted-foreground">
            {!analysis && <Loader2 className="size-3.5 animate-spin motion-reduce:animate-none" aria-hidden />}
            {run?.status === "running" || awaitingResult ? t("aiAnalysis.generating") : t("aiAnalysis.pending")}
          </div>
        )}
        {jobQuery.isError && (
          <QueryErrorState error={jobQuery.error} onRetry={() => void jobQuery.refetch()} />
        )}
        {!busy && !generate.isError && (run?.status === "failed" || run?.status === "cancelled") && (
          <div role="alert" className="flex items-center gap-2 text-xs text-destructive">
            <AlertCircle className="size-3.5" aria-hidden />
            {run.status === "failed" ? t("aiAnalysis.error") : t("aiAnalysis.cancelled")}
          </div>
        )}

        {viewState === "pending" ? (
          <div className="space-y-2">
            <Skeleton className="h-4 w-2/3" />
            <Skeleton className="h-16 w-full" />
          </div>
        ) : viewState === "error" ? (
          <QueryErrorState error={analysisQuery.error} onRetry={() => void analysisQuery.refetch()} />
        ) : analysis ? (
          <AnalysisBody analysis={analysis} stale={analysis.stale} />
        ) : !busy ? (
          <NotGenerated
            aiEnabled={aiEnabled}
            allowed={allowed}
            error={generate.error}
            onGenerate={() => generate.mutate()}
          />
        ) : null}

        {/* Generation error (when an analysis already exists but refresh failed) */}
        {analysis && generate.isError && (
          <div className="flex items-center gap-2 text-xs text-destructive">
            <AlertCircle className="size-3.5" />
            {generate.error instanceof ApiError ? generate.error.message : t("aiAnalysis.error")}
          </div>
        )}
      </CardContent>
    </Card>
  );
}

function NotGenerated({
  aiEnabled,
  allowed,
  error,
  onGenerate,
}: {
  aiEnabled: boolean;
  allowed: boolean;
  error: unknown;
  onGenerate: () => void;
}) {
  const { t } = useTranslation();
  const disabled = !aiEnabled || !allowed;
  const hint = !aiEnabled
    ? t("aiAnalysis.disabledHint")
    : !allowed
      ? t("aiAnalysis.permissionHint")
      : undefined;

  const button = (
    <Button disabled={disabled} onClick={onGenerate}>
      <Sparkles className="size-3.5" />
      {t("aiAnalysis.generate")}
    </Button>
  );

  return (
    <div className="flex flex-col items-center gap-3 py-6 text-center">
      <p className="max-w-sm text-sm text-muted-foreground">{t("aiAnalysis.emptyDesc")}</p>
      {hint ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <span tabIndex={0}>{button}</span>
          </TooltipTrigger>
          <TooltipContent>{hint}</TooltipContent>
        </Tooltip>
      ) : (
        button
      )}
      {error != null && (
        <span role="alert" className="flex items-center gap-1.5 text-xs text-destructive">
          <AlertCircle className="size-3.5" />
          {error instanceof ApiError ? error.message : t("aiAnalysis.error")}
        </span>
      )}
    </div>
  );
}

function RefreshButton({
  busy,
  disabled,
  onClick,
  enabledHint,
}: {
  busy: boolean;
  disabled: boolean;
  onClick: () => void;
  enabledHint?: string;
}) {
  const { t } = useTranslation();
  const button = (
    <Button variant="outline" disabled={disabled || busy} onClick={onClick}>
      {busy ? <Loader2 className="size-3.5 animate-spin motion-reduce:animate-none" /> : <RefreshCw className="size-3.5" />}
      {t("aiAnalysis.refresh")}
    </Button>
  );
  if (disabled && enabledHint) {
    return (
      <Tooltip>
        <TooltipTrigger asChild>
          <span tabIndex={0}>{button}</span>
        </TooltipTrigger>
        <TooltipContent>{enabledHint}</TooltipContent>
      </Tooltip>
    );
  }
  return button;
}

function AnalysisBody({ analysis, stale }: { analysis: IssueAiAnalysis; stale: boolean }) {
  const { t, i18n } = useTranslation();
  return (
    <div className="space-y-4">
      {stale && (
        <div className="flex items-start gap-2 rounded-md border border-vital-ni/30 bg-vital-ni/10 px-3 py-2 text-sm">
          <AlertCircle className="mt-0.5 size-4 shrink-0 text-vital-ni" />
          <div className="min-w-0">
            <div className="font-medium text-vital-ni">{t("aiAnalysis.staleTitle")}</div>
            <p className="text-xs text-muted-foreground">{t("aiAnalysis.staleDesc")}</p>
          </div>
        </div>
      )}

      {/* Summary */}
      <div className="space-y-1">
        <div className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t("aiAnalysis.summary")}
        </div>
        <p className="text-sm leading-relaxed text-foreground/90">{analysis.summary}</p>
      </div>

      {/* Probable causes */}
      <div className="space-y-2">
        <div className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t("aiAnalysis.probableCauses")}
        </div>
        <ul className="space-y-2">
          {analysis.probable_causes.map((c, i) => (
            <li key={i} className="rounded-md border border-border p-3">
              <div className="flex items-start justify-between gap-2">
                <span className="min-w-0 text-sm font-medium text-foreground">{c.cause}</span>
                <ConfidenceBadge confidence={c.confidence} />
              </div>
              <p className="mt-1 text-xs text-muted-foreground">
                <span className="font-medium">{t("aiAnalysis.evidence")}：</span>
                {c.evidence}
              </p>
            </li>
          ))}
        </ul>
      </div>

      {/* Suggested actions */}
      <div className="space-y-2">
        <div className="text-xs font-medium uppercase tracking-wide text-muted-foreground">
          {t("aiAnalysis.suggestedActions")}
        </div>
        <ul className="space-y-1.5">
          {analysis.suggested_actions.map((a, i) => (
            <li key={i} className="flex items-start gap-2 text-sm text-foreground/90">
              <span className="mt-1.5 size-1.5 shrink-0 rounded-full bg-primary" aria-hidden />
              <span className="min-w-0">{a}</span>
            </li>
          ))}
        </ul>
      </div>

      <div className="text-xs text-muted-foreground">
        {t("aiAnalysis.analyzedAt", { time: formatRelativeTime(analysis.ai_analysis_at, i18n.language) })}
      </div>
    </div>
  );
}
