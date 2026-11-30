import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, Copy, KeyRound, Loader2, Plus, Trash2 } from "lucide-react";
import {
  createUserAPIToken,
  listUserAPITokens,
  resolveUserTokenSnippetSlug,
  revokeUserAPIToken,
  type IssuedUserAPIToken,
  type ProjectScope,
  type UserAPIToken,
} from "@/lib/api/user-api-tokens";
import { formatDateTime } from "@/lib/format";
import dayjs from "@/lib/dayjs";
import { useProject } from "@/lib/project/project-provider";
import {
  grafanaDataSourceUrl,
  grafanaHeaderBlock,
  mcpCommand,
} from "@/lib/tokens/token-usage";
import { ConfirmDialog } from "@/components/common/confirm-dialog";
import { HelpTip } from "@/components/common/help-tip";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { SnippetBlock } from "@/components/common/snippet-block";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { queryViewState } from "@/routes/query-view-state";

const fmt = (iso: string) => formatDateTime(dayjs(iso).valueOf());

export function UserAPITokensCard() {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const { projects, currentSlug } = useProject();
  const origin = window.location.origin;
  const [name, setName] = useState("");
  const [projectScope, setProjectScope] = useState<ProjectScope>("all_accessible");
  const [selectedProjectIds, setSelectedProjectIds] = useState<number[]>([]);
  const [created, setCreated] = useState<IssuedUserAPIToken | null>(null);
  const [copied, setCopied] = useState(false);
  const [revoking, setRevoking] = useState<UserAPIToken | null>(null);
  const [error, setError] = useState<string | null>(null);

  const accessibleIdSet = new Set(
    projects
      .map((p) => Number(p.id))
      .filter((id) => Number.isSafeInteger(id) && id > 0),
  );
  const validSelectedIds = selectedProjectIds.filter((id) => accessibleIdSet.has(id));
  const canCreate =
    name.trim().length > 0 &&
    (projectScope === "all_accessible" || validSelectedIds.length > 0);

  const tokens = useQuery({
    queryKey: ["user-api-tokens"],
    queryFn: ({ signal }) => listUserAPITokens(signal),
    retry: false,
  });
  const issue = useMutation({
    mutationFn: () =>
      createUserAPIToken({
        name: name.trim(),
        project_scope: projectScope,
        project_ids: projectScope === "selected_projects" ? validSelectedIds : [],
      }),
    onSuccess: (token) => {
      setCreated(token);
      setName("");
      setProjectScope("all_accessible");
      setSelectedProjectIds([]);
      setCopied(false);
      setError(null);
      void queryClient.invalidateQueries({ queryKey: ["user-api-tokens"] });
    },
    onError: (cause) => setError((cause as Error).message),
  });

  function toggleProjectId(projectId: number) {
    if (!Number.isSafeInteger(projectId) || projectId <= 0) return;
    setSelectedProjectIds((prev) =>
      prev.includes(projectId) ? prev.filter((id) => id !== projectId) : [...prev, projectId],
    );
  }

  async function copy(value: string) {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      setError(t("userTokens.copyFailed"));
    }
  }

  const projectById = new Map<number, string>();
  for (const project of projects) {
    const id = Number(project.id);
    if (Number.isSafeInteger(id) && id > 0) {
      projectById.set(id, project.name || project.slug);
    }
  }

  const snippetSlug = created
    ? resolveUserTokenSnippetSlug(created, projects, currentSlug)
    : "<project-slug>";

  const rows = tokens.data ?? [];
  const viewState = queryViewState({
    hasData: tokens.data !== undefined,
    isLoading: tokens.isLoading,
    isError: tokens.isError,
    isEmpty: rows.length === 0,
  });

  return (
    <Card data-lo-block>
      <CardHeader>
        <CardTitle className="flex items-center gap-2">
          <KeyRound className="size-4" />
          {t("userTokens.title")}
          <HelpTip
            scopeTitle={t("common.applicableScope")}
            scope={[
              {
                text: t("userTokens.scopeReadTitle"),
                children: [
                  t("userTokens.scopeQueryApi"),
                  t("userTokens.scopeMcp"),
                  t("userTokens.scopeGrafana"),
                ],
              },
            ]}
          />
        </CardTitle>
      </CardHeader>
      <CardContent className="space-y-4">
        {created && (
          <div data-lo-block className="space-y-2 rounded-lg border border-primary/40 bg-primary/5 p-3">
            <div className="flex items-center gap-2 text-sm font-medium">
              <Check className="size-4 text-primary" />
              {t("userTokens.createdTitle")}
            </div>
            <p className="text-xs text-muted-foreground">{t("common.tokenCopyOnce")}</p>
            <div className="flex items-center gap-2">
              <code className="flex-1 truncate rounded border border-border bg-background px-2 py-1.5 font-mono text-xs">
                {created.value}
              </code>
              <Button size="sm" variant="outline" onClick={() => copy(created.value)}>
                {copied ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
                {copied ? t("common.copied") : t("common.copy")}
              </Button>
            </div>

            {/* ADR 0009: a user API token is the read credential for MCP and Grafana. */}
            <div className="space-y-3 border-t border-primary/20 pt-3">
              <p className="text-xs font-medium">{t("userTokens.usageTitle")}</p>
              <SnippetBlock
                label={t("userTokens.mcpLabel")}
                value={mcpCommand(origin, snippetSlug, created.value)}
              />
              <div className="space-y-2">
                <p className="text-xs font-medium">{t("userTokens.grafanaTitle")}</p>
                <SnippetBlock
                  label={t("userTokens.grafanaUrlLabel")}
                  value={grafanaDataSourceUrl(origin)}
                />
                <SnippetBlock
                  label={t("userTokens.grafanaHeadersLabel")}
                  value={grafanaHeaderBlock(created.value, snippetSlug)}
                />
              </div>
            </div>
          </div>
        )}

        <div className="space-y-3">
          <div className="flex flex-wrap items-end gap-2">
            <div className="min-w-44 flex-1 space-y-1.5">
              <Label htmlFor="user-token-name">{t("userTokens.name")}</Label>
              <Input
                id="user-token-name"
                value={name}
                onChange={(event) => setName(event.target.value)}
                placeholder={t("userTokens.namePlaceholder")}
                onKeyDown={(event) => {
                  if (event.key === "Enter" && canCreate && !issue.isPending) issue.mutate();
                }}
              />
            </div>
            <div className="w-48 space-y-1.5">
              <Label htmlFor="user-token-scope">{t("userTokens.projectScope")}</Label>
              <Select
                value={projectScope}
                onValueChange={(value) => {
                  const next = value as ProjectScope;
                  setProjectScope(next);
                  if (next === "all_accessible") {
                    setSelectedProjectIds([]);
                  }
                }}
              >
                <SelectTrigger id="user-token-scope" aria-label={t("userTokens.projectScope")}>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all_accessible">
                    {t("userTokens.scopeAllAccessible")}
                  </SelectItem>
                  <SelectItem value="selected_projects" disabled={projects.length === 0}>
                    {t("userTokens.scopeSelectedProjects")}
                  </SelectItem>
                </SelectContent>
              </Select>
            </div>
            <Button
              onClick={() => issue.mutate()}
              disabled={!canCreate || issue.isPending}
              className="gap-1.5"
            >
              {issue.isPending ? (
                <Loader2 className="size-4 animate-spin" />
              ) : (
                <Plus className="size-4" />
              )}
              {t("userTokens.create")}
            </Button>
          </div>

          {projectScope === "selected_projects" && projects.length > 0 && (
            <div className="space-y-1.5">
              <Label id="user-token-projects-label">{t("userTokens.selectProjects")}</Label>
              <div
                role="group"
                aria-labelledby="user-token-projects-label"
                className="grid gap-2 rounded-lg border border-border p-3 sm:grid-cols-2"
              >
                {projects.map((project) => {
                  const pid = Number(project.id);
                  const checked = Number.isSafeInteger(pid) && validSelectedIds.includes(pid);
                  return (
                    <label
                      key={project.id}
                      className="flex cursor-pointer items-center gap-2 rounded-md px-2 py-1 text-sm hover:bg-muted/50"
                    >
                      <input
                        type="checkbox"
                        className="size-4 accent-primary"
                        checked={checked}
                        onChange={() => toggleProjectId(pid)}
                      />
                      <span className="truncate font-medium">{project.name}</span>
                      <span className="ml-auto shrink-0 font-mono text-xs text-muted-foreground">
                        {project.slug}
                      </span>
                    </label>
                  );
                })}
              </div>
            </div>
          )}
        </div>
        {error && <p className="text-sm text-destructive" role="alert">{error}</p>}

        {viewState === "stale" && (
          <QueryStaleNotice
            isRetrying={tokens.isFetching}
            onRetry={() => void tokens.refetch()}
          />
        )}

        <div className="rounded-lg border border-border">
          {viewState === "pending" ? (
            <div className="space-y-2 p-3">
              <Skeleton className="h-8 w-full" />
              <Skeleton className="h-8 w-full" />
            </div>
          ) : viewState === "error" ? (
            <QueryErrorState error={tokens.error} onRetry={() => void tokens.refetch()} />
          ) : viewState === "empty" ? (
            <p className="px-3 py-6 text-center text-sm text-muted-foreground">{t("userTokens.empty")}</p>
          ) : (
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border text-left text-xs uppercase tracking-wider text-muted-foreground">
                  <th className="px-3 py-2 font-medium">{t("userTokens.name")}</th>
                  <th className="px-3 py-2 font-medium">{t("userTokens.prefix")}</th>
                  <th className="px-3 py-2 font-medium">{t("userTokens.projectScope")}</th>
                  <th className="hidden px-3 py-2 font-medium sm:table-cell">{t("userTokens.lastUsed")}</th>
                  <th className="px-3 py-2" />
                </tr>
              </thead>
              <tbody>
                {rows.map((token) => {
                  const matchedNames = token.project_ids.map(
                    (id) => projectById.get(id) ?? `#${id}`,
                  );
                  return (
                    <tr key={token.id} className="border-b border-border/60 last:border-0">
                      <td className="px-3 py-2 font-medium">
                        <span className={token.revoked ? "text-muted-foreground line-through" : ""}>{token.name}</span>
                        {token.revoked && <span className="ml-1.5 text-xs text-muted-foreground">{t("userTokens.revoked")}</span>}
                      </td>
                      <td className="px-3 py-2 font-mono text-xs text-muted-foreground">{token.prefix}…</td>
                      <td className="px-3 py-2">
                        {token.project_scope === "all_accessible" ? (
                          <Badge variant="secondary">{t("userTokens.scopeAllAccessible")}</Badge>
                        ) : token.project_ids.length === 0 ? (
                          <Badge variant="destructive">{t("userTokens.scopeZeroProjects")}</Badge>
                        ) : (
                          <Badge
                            variant="outline"
                            className="max-w-56 truncate"
                            title={matchedNames.join(", ")}
                          >
                            <span className="optical-center truncate">
                              {matchedNames.length <= 2
                                ? matchedNames.join(", ")
                                : t("userTokens.scopeSelectedCount", {
                                    count: matchedNames.length,
                                  })}
                            </span>
                          </Badge>
                        )}
                      </td>
                      <td className="hidden px-3 py-2 text-xs text-muted-foreground sm:table-cell">
                        {token.last_used_at ? fmt(token.last_used_at) : t("userTokens.neverUsed")}
                      </td>
                      <td className="px-3 py-2 text-right">
                        <Button
                          variant="ghost"
                          size="icon"
                          disabled={token.revoked}
                          aria-label={t("userTokens.revoke")}
                          onClick={() => setRevoking(token)}
                        >
                          <Trash2 className="size-4 text-destructive" />
                        </Button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          )}
        </div>
      </CardContent>

      {revoking && (
        <ConfirmDialog
          key={revoking.id}
          open
          onOpenChange={(open) => !open && setRevoking(null)}
          title={t("userTokens.revokeConfirm", { name: revoking.name })}
          description={t("userTokens.revokeDescription")}
          confirmLabel={t("userTokens.revoke")}
          onConfirm={async () => {
            await revokeUserAPIToken(revoking.id);
            await queryClient.invalidateQueries({ queryKey: ["user-api-tokens"] });
            setRevoking(null);
          }}
        />
      )}
    </Card>
  );
}
