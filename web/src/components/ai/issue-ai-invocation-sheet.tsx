import { useTranslation } from "react-i18next";
import { getIssueAiInvocation } from "@/lib/api/ai";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { Sheet, SheetContent, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { DiagnosticFields, DiagnosticResult, ThinkingConfig } from "./issue-ai-diagnostic-fields";

export function IssueAiInvocationSheet({ jobId, seq, onClose, restoreFocus }: {
  jobId: number;
  seq: number;
  onClose: () => void;
  restoreFocus: () => void;
}) {
  const { t } = useTranslation();
  const query = useProjectQuery({
    queryKey: ["issue-ai-invocation", jobId, seq],
    queryFn: ({ project, signal }) => getIssueAiInvocation(jobId, seq, signal, project),
    retry: false,
    gcTime: 0,
  });

  return (
    <Sheet open onOpenChange={(open) => { if (!open) onClose(); }}>
      <SheetContent
        aria-describedby={undefined}
        className="w-full gap-0 sm:max-w-2xl"
        onCloseAutoFocus={(event) => {
          event.preventDefault();
          restoreFocus();
        }}
      >
        <SheetHeader>
          <SheetTitle className="text-sm">{t("aiAnalysis.invocation")} #{seq}</SheetTitle>
        </SheetHeader>
        <div className="min-h-0 space-y-4 overflow-auto overscroll-contain p-4 text-xs wrap-anywhere">
          <DiagnosticResult query={query}>
            {(inv) => (
              <>
                <DiagnosticFields rows={[
                  [t("aiAnalysis.start"), inv.started_at],
                  [t("aiSettings.provider"), inv.provider],
                  [t("aiSettings.model"), inv.model],
                  [t("aiAnalysis.protocol"), inv.protocol],
                  [t("aiSettings.baseUrl"), inv.base_url],
                  [t("aiAnalysis.thinking"), inv.thinking_config?.thinking || inv.thinking_config?.reasoning_effort
                    ? <ThinkingConfig config={inv.thinking_config} /> : null],
                  [t("aiAnalysis.params"), <code>{JSON.stringify(inv.model_params)}</code>],
                  [t("aiAnalysis.connect"), inv.connect_timeout_seconds],
                  [t("aiAnalysis.timeout"), inv.total_timeout_seconds],
                  [t("aiAnalysis.responseLimit"), inv.max_response_bytes],
                ]} />
                <section className="space-y-2 border-t pt-3">
                  <h4 className="font-medium">{t("aiAnalysis.prompt")}</h4>
                  <pre className="whitespace-pre-wrap">{inv.system_prompt}</pre>
                </section>
                <section className="space-y-2 border-t pt-3">
                  <h4 className="font-medium">{t("aiAnalysis.messages")}</h4>
                  {inv.messages.map((message, i) => (
                    <div key={i} className="space-y-1 bg-muted/40 p-3">
                      <div className="font-medium text-muted-foreground">{message.role}</div>
                      <pre className="whitespace-pre-wrap">{message.content}</pre>
                    </div>
                  ))}
                </section>
              </>
            )}
          </DiagnosticResult>
        </div>
      </SheetContent>
    </Sheet>
  );
}
