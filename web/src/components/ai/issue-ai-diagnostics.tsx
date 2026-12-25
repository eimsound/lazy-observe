import { useId, useRef, useState } from "react";
import { ChevronDown, ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";
import { getIssueAiAttempts, type IssueAiAttempt } from "@/lib/api/ai";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { IssueAiContext } from "./issue-ai-context";
import { DiagnosticFields, DiagnosticResult, DiagnosticText, TerminalReason, ThinkingConfig } from "./issue-ai-diagnostic-fields";
import { IssueAiInvocationSheet } from "./issue-ai-invocation-sheet";

export function IssueAiDiagnostics({ jobId, published, reason }: {
  jobId: number;
  published?: boolean;
  reason?: string;
}) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const id = useId();
  const Icon = open ? ChevronDown : ChevronRight;
  return (
    <div className="min-w-0 text-xs">
      <Button
        variant="ghost" size="sm" className="px-1 [&_svg]:size-3.5"
        aria-expanded={open} aria-controls={open ? id : undefined} onClick={() => setOpen(!open)}
      >
        <Icon aria-hidden />
        {published ? t("aiAnalysis.diagnostics") : t("aiAnalysis.runDiagnostics")}
      </Button>
      {open && (
        <Tabs id={id} defaultValue="attempts" className="pt-2">
          <TabsList className="h-8 p-0.5">
            <TabsTrigger value="attempts" className="h-full px-2 text-xs">{t("aiAnalysis.attempts")}</TabsTrigger>
            <TabsTrigger value="context" className="h-full px-2 text-xs">{t("aiAnalysis.context")}</TabsTrigger>
          </TabsList>
          <TabsContent value="attempts">
            {reason && (
              <DiagnosticFields rows={[[t("aiAnalysis.terminal"), <TerminalReason reason={reason} />]]} />
            )}
            <Attempts jobId={jobId} />
          </TabsContent>
          <TabsContent value="context">
            <IssueAiContext jobId={jobId} />
          </TabsContent>
        </Tabs>
      )}
    </div>
  );
}

function Attempts({ jobId }: { jobId: number }) {
  const { t } = useTranslation();
  const query = useProjectQuery({
    queryKey: ["issue-ai-attempts", jobId],
    queryFn: ({ signal, project }) => getIssueAiAttempts(jobId, signal, project),
    retry: false,
  });
  return (
    <DiagnosticResult query={query}>
      {({ attempts }) => attempts.length === 0 ? (
        <p className="text-muted-foreground">{t("aiAnalysis.noAttempts")}</p>
      ) : (
        <ol className="divide-y">
          {attempts.map((attempt) => <Attempt key={attempt.id} attempt={attempt} />)}
        </ol>
      )}
    </DiagnosticResult>
  );
}

function Attempt({ attempt }: { attempt: IssueAiAttempt }) {
  const { t } = useTranslation();
  const [inspect, setInspect] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  const { job_id: jobId, seq, status, thinking_config: thinking } = attempt;
  return (
    <li className="space-y-3 py-3">
      <div className="flex flex-wrap items-center gap-2">
        <span className="font-semibold tabular-nums">#{seq}</span>
        <Badge variant={status === "failed" ? "destructive" : "secondary"}>{t(`aiAnalysis.${status}`)}</Badge>
        <span className="font-mono">{attempt.provider} / {attempt.model} / {attempt.protocol}</span>
        <Button ref={trigger} size="sm" variant="outline" className="ml-auto" onClick={() => setInspect(true)}>
          {t("aiAnalysis.inspect")}
        </Button>
      </div>
      <DiagnosticFields rows={[
        [t("aiAnalysis.thinking"), thinking?.thinking || thinking?.reasoning_effort
          ? <ThinkingConfig config={thinking} /> : null],
        [t("aiAnalysis.start"), attempt.started_at],
        [t("aiAnalysis.end"), attempt.finished_at ?? "—"],
        [t("aiAnalysis.retryAt"), attempt.next_retry_at],
        ["HTTP", attempt.http_status],
        [t("aiAnalysis.errorClass"), attempt.error_class],
        [t("aiAnalysis.errorMessage"), attempt.error_message],
        [t("aiAnalysis.parseError"), attempt.parse_error],
        [t("aiAnalysis.finish"), attempt.finish_reason],
        [t("aiAnalysis.request"), attempt.provider_request_id],
      ]} />
      <div className="space-y-1">
        <h5 className="font-medium">{t("aiAnalysis.tokens")}</h5>
        <dl className="grid grid-cols-3 gap-2 bg-muted/40 p-2 sm:grid-cols-6">
          {[
            [t("aiAnalysis.input"), attempt.input_tokens],
            [t("aiAnalysis.output"), attempt.output_tokens],
            [t("aiAnalysis.total"), attempt.total_tokens],
            [t("aiAnalysis.reasoningTokens"), attempt.reasoning_tokens],
            [t("aiAnalysis.cacheRead"), attempt.cache_read_tokens],
            [t("aiAnalysis.cacheCreation"), attempt.cache_creation_tokens],
          ].map(([label, value]) => (
            <div key={label}>
              <dt className="text-muted-foreground">{label}</dt>
              <dd className="mt-1 font-medium tabular-nums">{value ?? "—"}</dd>
            </div>
          ))}
        </dl>
      </div>
      <div>
        {status === "succeeded" && attempt.response_reasoning?.trim() && (
          <DiagnosticText label={t("aiAnalysis.reasoning")} text={attempt.response_reasoning} prose />
        )}
        {attempt.raw_usage && <DiagnosticText label={t("aiAnalysis.usage")} text={attempt.raw_usage} />}
      </div>
      {inspect && (
        <IssueAiInvocationSheet
          key={`${jobId}:${seq}`} jobId={jobId} seq={seq}
          onClose={() => setInspect(false)}
          restoreFocus={() => trigger.current?.focus()}
        />
      )}
    </li>
  );
}
