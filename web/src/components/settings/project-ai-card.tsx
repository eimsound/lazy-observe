import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { Input } from "@/components/ui/input";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { getProjectAiConfig, updateProjectAiConfig, type ProjectAiConfigUpdate } from "@/lib/api/ai";
import { useProject } from "@/lib/project/project-provider";
import { AiQueryContent, AiSettingsSection } from "./ai-settings-section";

export function ProjectAiCard() {
  const { t } = useTranslation();
  const { current, projects } = useProject();
  const [selected, setSelected] = useState<string>();
  const projectId = projects.find((p) => p.id === selected)?.id ?? current?.id;
  return (
    <AiSettingsSection title={t("aiSettings.projectPolicy")} action={projectId && (
      <Select value={projectId} onValueChange={setSelected}>
        <SelectTrigger id="ai-project" aria-label={t("aiSettings.project")}
          className="h-8 w-48 max-w-full text-xs [&>svg]:size-3.5">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {projects.map((p) => <SelectItem key={p.id} value={p.id}>{p.name || p.slug}</SelectItem>)}
        </SelectContent>
      </Select>
    )}>
      {projectId ? <ProjectPolicyForm key={projectId} projectId={projectId} />
        : <p className="text-xs text-muted-foreground">{t("projects.noAccessTitle")}</p>}
    </AiSettingsSection>
  );
}

function ProjectPolicyForm({ projectId }: { projectId: string }) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const queryKey = ["project-ai-config", projectId];
  const query = useQuery({
    queryKey, queryFn: ({ signal }) => getProjectAiConfig(projectId, signal),
    refetchOnWindowFocus: false, retry: false,
  });
  const [edits, setEdits] = useState<ProjectAiConfigUpdate>({});
  const save = useMutation({
    mutationFn: () => updateProjectAiConfig(projectId, edits),
    onSuccess: (saved) => {
      client.setQueryData(queryKey, saved);
      setEdits({});
    },
  });
  const dirty = Object.keys(edits).length > 0;
  return (
    <AiQueryContent query={query}>{(saved) => {
      const policy = { ...saved, ...edits };
      return (
        <form onSubmit={(event) => { event.preventDefault(); save.mutate(); }}>
          <fieldset disabled={save.isPending} className="flex flex-wrap items-center gap-x-6 gap-y-3">
            {(["automatic_issue_analysis_enabled", "notify_on_automatic_analysis"] as const).map((key) => (
              <div key={key} className="flex items-center gap-2">
                <Switch id={key} checked={policy[key]}
                  onCheckedChange={(value) => setEdits({ ...edits, [key]: value })} />
                <Label className="text-xs" htmlFor={key}>
                  {key === "automatic_issue_analysis_enabled" ? t("aiSettings.automatic") : t("aiSettings.notify")}
                </Label>
              </div>
            ))}
            <div className="flex items-center gap-2">
              <Label className="text-xs" htmlFor="daily-limit">{t("aiSettings.dailyLimit")}</Label>
              <Input id="daily-limit" name="automatic_daily_limit" autoComplete="off" className="h-8 w-24 text-xs tabular-nums"
                type="number" required min={1} max={10000}
                value={Number.isNaN(policy.automatic_daily_limit) ? "" : policy.automatic_daily_limit}
                onChange={(e) => setEdits({ ...edits, automatic_daily_limit: e.target.valueAsNumber })} />
            </div>
            <Button size="sm" variant="secondary" type="submit" disabled={!dirty} className="ml-auto">
              {t("aiSettings.saveProject")}
            </Button>
          </fieldset>
          {save.isError && <p className="mt-2 text-xs text-destructive" role="alert">{t("aiSettings.saveError")}</p>}
          {save.isSuccess && !dirty && <p role="status" className="mt-2 text-xs text-vital-good">{t("aiSettings.projectSaved")}</p>}
        </form>
      );
    }}</AiQueryContent>
  );
}
