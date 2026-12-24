import { useTranslation } from "react-i18next";
import { getIssueAiContext, type IssueAiContextOmissionManifest } from "@/lib/api/ai";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { DiagnosticFields, DiagnosticResult, DiagnosticText } from "./issue-ai-diagnostic-fields";

export function IssueAiContext({ jobId }: { jobId: number }) {
  const { t } = useTranslation();
  const query = useProjectQuery({
    queryKey: ["issue-ai-context", jobId],
    queryFn: ({ project, signal }) => getIssueAiContext(jobId, signal, project),
    retry: false,
  });
  return (
    <DiagnosticResult query={query} missing={t("aiAnalysis.unavailable")}>
      {(snapshot) => {
        const manifest = snapshot.omission_manifest;
        const cleaning = Object.entries(manifest.cleaning).filter(([, n]) => n > 0);
        return (
          <div className="space-y-3 pt-1">
            <DiagnosticFields rows={[
              [t("aiAnalysis.cutoff"), manifest.cutoff_at],
              [t("aiAnalysis.digest"), <code>{manifest.digest_algorithm} · {snapshot.digest}</code>],
              [t("aiAnalysis.budget"), `${snapshot.context_bytes} / ${manifest.budget_bytes}`],
              [t("aiAnalysis.includedBytes"), manifest.included_bytes],
              [t("aiAnalysis.overhead"), manifest.overhead_bytes],
              [t("aiAnalysis.cleaning"), cleaning.map(([key, n]) => `${key} = ${n}`).join(" · ")],
            ]} />
            <OmissionTable manifest={manifest} />
            <DiagnosticText label={t("aiAnalysis.contextText")} text={snapshot.context_text} />
          </div>
        );
      }}
    </DiagnosticResult>
  );
}

function OmissionTable({ manifest }: { manifest: IssueAiContextOmissionManifest }) {
  const { t } = useTranslation();
  return (
    <div className="overflow-x-auto">
      <table aria-label={t("aiAnalysis.context")} className="w-full text-right text-xs whitespace-nowrap tabular-nums">
        <thead className="bg-muted/40 text-muted-foreground">
          <tr className="[&>th]:px-2 [&>th]:py-1.5 [&>th]:font-medium">
            <th className="text-left">{t("aiAnalysis.category")}</th>
            <th>{t("aiAnalysis.limit")}</th>
            {["candidate", "included", "omitted"].map((key) => (
              <th key={key}>{t(`aiAnalysis.${key}`)}<br />{t("aiAnalysis.itemsBytes")}</th>
            ))}
            <th>{t("aiAnalysis.truncated")}</th>
            <th className="text-left">{t("aiAnalysis.reason")}</th>
            <th className="text-left">{t("aiAnalysis.sources")}</th>
          </tr>
        </thead>
        <tbody className="divide-y">
          {manifest.categories.map((c) => (
            <tr key={c.category} className="[&>td]:px-2 [&>td]:py-2">
              <th scope="row" className="px-2 text-left font-mono font-normal">{c.category}</th>
              <td>{c.candidate_limit}</td>
              <td>{c.candidate_items} / {c.candidate_bytes}</td>
              <td>{c.included_items} / {c.included_bytes}</td>
              <td>{c.omitted_items} / {c.omitted_bytes}</td>
              <td>{c.truncated_items}</td>
              <td className="text-left font-mono">{c.reason}</td>
              <td className="text-left font-mono">{c.unavailable_sources?.join(", ") || "—"}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
