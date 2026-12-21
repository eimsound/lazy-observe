import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Loader2, Pencil, Plus, RefreshCw, Target, Trash2 } from "lucide-react";
import {
  listScrapeTargets,
  createScrapeTarget,
  updateScrapeTarget,
  deleteScrapeTarget,
  listTargetHealth,
  type ScrapeTarget,
  type ScrapeTargetInput,
  type TargetHealthBatchItem,
} from "@/lib/api/scrape-targets";
import { useEffectiveRole } from "@/lib/auth/use-effective-role";
import { hasCapability } from "@/lib/auth/permissions";
import { useProject } from "@/lib/project/project-provider";
import { projectQueryKey } from "@/lib/project/project-scope";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { useOptimisticList } from "@/hooks/use-optimistic-list";
import { formatRelativeTime } from "@/lib/format";
import dayjs from "@/lib/dayjs";
import { PageActions, PageContainer } from "@/components/layout/page";
import { EmptyState } from "@/components/common/empty-state";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { ConfirmDialog } from "@/components/common/confirm-dialog";
import { KvEditor } from "@/components/common/kv-editor";
import { pairsToRecord, recordToPairs, type Pair } from "@/components/common/kv-pairs";
import { Card, CardContent } from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogFooter,
} from "@/components/ui/dialog";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip";
import { queryViewState } from "./query-view-state";
import { resolveTargetHealthView } from "./scrape-target-health";
import { ScrapeTargetHealthCell } from "./scrape-target-health-cell";

function isValidUrl(url: string): boolean {
  try {
    const u = new URL(url);
    return u.protocol === "http:" || u.protocol === "https:";
  } catch {
    return false;
  }
}

async function invalidateTargetsAndHealth(queryClient: QueryClient, project: string) {
  const targetsKey = projectQueryKey(project, ["scrape-targets"]);
  const healthKey = projectQueryKey(project, ["scrape-targets-health"]);
  await queryClient.cancelQueries({ queryKey: healthKey });
  await Promise.all([
    queryClient.invalidateQueries({ queryKey: targetsKey }),
    queryClient.invalidateQueries({ queryKey: healthKey }),
  ]);
}

export function ScrapeTargetsPage() {
  const { t } = useTranslation();
  const role = useEffectiveRole();
  const { currentSlug: project } = useProject();
  const canManage = hasCapability(role, "scrape:write");
  const queryClient = useQueryClient();

  const targets = useProjectQuery({
    queryKey: ["scrape-targets"],
    queryFn: ({ signal, project: activeProject }) => listScrapeTargets(signal, activeProject),
    retry: false,
  });

  const [formOpen, setFormOpen] = useState(false);
  const [editing, setEditing] = useState<ScrapeTarget | null>(null);
  const [deleting, setDeleting] = useState<ScrapeTarget | null>(null);
  const [toggleError, setToggleError] = useState<string | null>(null);

  const targetsQueryKey = projectQueryKey(project, ["scrape-targets"]);
  const healthQueryKey = projectQueryKey(project, ["scrape-targets-health"]);
  const rows = targets.data ?? [];
  const hasEnabledTargets = useMemo(
    () => targets.data?.some((row) => row.enabled) ?? false,
    [targets.data],
  );

  const toggle = useOptimisticList<ScrapeTarget[], ScrapeTarget, ScrapeTarget>({
    queryKey: targetsQueryKey,
    extraInvalidateKeys: [healthQueryKey],
    mutationFn: (target: ScrapeTarget) => {
      const { id, ...rest } = target;
      return updateScrapeTarget(id, { ...rest, enabled: !target.enabled }, project);
    },
    optimisticUpdate: (previous, target) =>
      previous.map((item) => (item.id === target.id ? { ...item, enabled: !item.enabled } : item)),
    onErrorMessage: setToggleError,
    fallbackError: t("scrapeTargets.saveError"),
  });

  const targetHealth = useProjectQuery({
    queryKey: ["scrape-targets-health"],
    queryFn: ({ signal, project: activeProject }) => listTargetHealth(signal, activeProject),
    enabled: hasEnabledTargets && !toggle.isPending,
    staleTime: 60_000,
    refetchOnWindowFocus: false,
    retry: false,
  });

  const healthById = useMemo(() => {
    const map = new Map<string, TargetHealthBatchItem>();
    for (const item of targetHealth.data ?? []) {
      map.set(item.target_id, item);
    }
    return map;
  }, [targetHealth.data]);

  const showHealthErrorNotice =
    targets.data !== undefined && hasEnabledTargets && targetHealth.isError;
  const isHealthInitialError = targetHealth.data === undefined;

  function refreshAll() {
    void queryClient.invalidateQueries({ queryKey: targetsQueryKey });
    void queryClient.invalidateQueries({ queryKey: healthQueryKey });
  }

  const isRefreshing = targets.isFetching || targetHealth.isFetching;
  const viewState = queryViewState({
    hasData: targets.data !== undefined,
    isLoading: targets.isLoading,
    isError: targets.isError,
    isEmpty: rows.length === 0,
  });

  return (
    <PageContainer>
      <PageActions>
        <Button variant="outline" size="sm" onClick={refreshAll} disabled={isRefreshing}>
          {isRefreshing ? <Loader2 className="size-3.5 animate-spin" /> : <RefreshCw className="size-3.5" />}
          {t("common.refresh")}
        </Button>
        {canManage ? (
          <Button
            onClick={() => {
              setEditing(null);
              setFormOpen(true);
            }}
            className="gap-1.5"
          >
            <Plus className="size-4" />
            {t("scrapeTargets.newTarget")}
          </Button>
        ) : (
          <Tooltip>
            <TooltipTrigger asChild>
              <span className="inline-flex cursor-not-allowed">
                <Button disabled className="gap-1.5">
                  <Plus className="size-4" />
                  {t("scrapeTargets.newTarget")}
                </Button>
              </span>
            </TooltipTrigger>
            <TooltipContent>{t("scrapeTargets.readOnlyHint")}</TooltipContent>
          </Tooltip>
        )}
      </PageActions>

      {toggleError && (
        <p className="mb-3 text-sm text-destructive" role="alert">
          {toggleError}
        </p>
      )}

      {viewState === "stale" && (
        <QueryStaleNotice
          isRetrying={targets.isFetching}
          onRetry={() => void targets.refetch()}
        />
      )}

      {showHealthErrorNotice && (
        <QueryStaleNotice
          testId="scrape-targets-health-notice"
          variant={isHealthInitialError ? "error" : "warning"}
          title={t(
            isHealthInitialError
              ? "scrapeTargets.healthLoadErrorTitle"
              : "scrapeTargets.healthStaleTitle",
          )}
          description={t(
            isHealthInitialError
              ? "scrapeTargets.healthLoadErrorDesc"
              : "scrapeTargets.healthStaleDesc",
          )}
          isRetrying={targetHealth.isFetching}
          onRetry={() => void targetHealth.refetch()}
        />
      )}

      <Card>
        <CardContent className="p-0">
          {viewState === "pending" ? (
            <div className="space-y-2 p-4">
              {[0, 1, 2].map((i) => (
                <Skeleton key={i} className="h-12 w-full" />
              ))}
            </div>
          ) : viewState === "error" ? (
            <QueryErrorState error={targets.error} onRetry={() => void targets.refetch()} />
          ) : viewState === "empty" ? (
            <EmptyState
              icon={<Target className="size-6" />}
              title={t("scrapeTargets.empty")}
              desc={canManage ? t("scrapeTargets.emptyDesc") : undefined}
            />
          ) : (
            <div className="overflow-x-auto">
              <table className="w-full text-sm">
                <thead>
                  <tr className="border-b border-border text-left text-xs uppercase tracking-wider text-muted-foreground">
                    <th className="px-4 py-2.5 font-medium">{t("scrapeTargets.colName")}</th>
                    <th className="px-4 py-2.5 font-medium">{t("scrapeTargets.colHealth")}</th>
                    <th className="hidden px-4 py-2.5 font-medium md:table-cell">
                      {t("scrapeTargets.colInterval")}
                    </th>
                    <th className="px-4 py-2.5 font-medium">{t("common.enabled")}</th>
                    <th className="px-4 py-2.5" />
                  </tr>
                </thead>
                <tbody>
                  {rows.map((target) => (
                    <tr
                      key={target.id}
                      className="border-b border-border/60 align-top last:border-0"
                    >
                      <td className="px-4 py-3">
                        <div className="font-medium">{target.name}</div>
                        <div className="mt-0.5 max-w-md truncate font-mono text-xs text-muted-foreground">
                          {target.url}
                        </div>
                        {Object.keys(target.labels).length > 0 && (
                          <div className="mt-1 flex flex-wrap gap-1">
                            {Object.entries(target.labels).map(([k, v]) => (
                              <Badge key={k} variant="outline" className="text-[10px]">
                                {k}={v}
                              </Badge>
                            ))}
                          </div>
                        )}
                      </td>
                      <td className="px-4 py-3">
                        <HealthCell target={target} health={healthById.get(target.id)} />
                      </td>
                      <td className="hidden px-4 py-3 font-mono text-xs text-muted-foreground md:table-cell">
                        {target.interval}
                      </td>
                      <td className="px-4 py-3">
                        <Switch
                          checked={target.enabled}
                          disabled={!canManage || toggle.isPending}
                          onCheckedChange={() => toggle.mutate(target)}
                          aria-label={t("common.enabled")}
                        />
                      </td>
                      <td className="px-4 py-3">
                        {canManage && (
                          <div className="flex items-center justify-end gap-1">
                            <Button
                              variant="ghost"
                              size="icon"
                              aria-label={t("common.edit")}
                              onClick={() => {
                                setEditing(target);
                                setFormOpen(true);
                              }}
                            >
                              <Pencil className="size-4" />
                            </Button>
                            <Button
                              variant="ghost"
                              size="icon"
                              aria-label={t("scrapeTargets.deleteTarget")}
                              onClick={() => setDeleting(target)}
                            >
                              <Trash2 className="size-4 text-destructive" />
                            </Button>
                          </div>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </CardContent>
      </Card>

      {formOpen && (
        <TargetFormDialog
          key={editing?.id ?? "new"}
          open={formOpen}
          onOpenChange={setFormOpen}
          editing={editing}
        />
      )}
      {deleting && (
        <ConfirmDialog
          key={deleting.id}
          open
          onOpenChange={(o) => !o && setDeleting(null)}
          title={t("scrapeTargets.deleteConfirm", { name: deleting.name })}
          description={t("scrapeTargets.deleteConfirmDesc")}
          confirmLabel={t("scrapeTargets.deleteTarget")}
          onConfirm={async () => {
            await deleteScrapeTarget(deleting.id, project);
            void invalidateTargetsAndHealth(queryClient, project);
            setDeleting(null);
          }}
        />
      )}
    </PageContainer>
  );
}

function HealthCell({
  target,
  health,
}: {
  target: ScrapeTarget;
  health?: TargetHealthBatchItem;
}) {
  const { t, i18n } = useTranslation();
  const view = resolveTargetHealthView(target, health);
  const lastScrapeText = view.lastScrapeAt
    ? formatRelativeTime(dayjs(view.lastScrapeAt).valueOf(), i18n.language)
    : undefined;

  return (
    <ScrapeTargetHealthCell
      status={view.status}
      statusLabel={t(`scrapeTargets.status_${view.status}`)}
      lastScrapeText={lastScrapeText}
      lastError={view.lastError}
      lastErrorLabel={t("scrapeTargets.lastErrorLabel")}
      lastErrorAria={
        view.lastError
          ? t("scrapeTargets.lastErrorAria", { error: view.lastError })
          : undefined
      }
    />
  );
}

function TargetFormDialog({
  open,
  onOpenChange,
  editing,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  editing: ScrapeTarget | null;
}) {
  const { t } = useTranslation();
  const { currentSlug: project } = useProject();
  const queryClient = useQueryClient();

  const [name, setName] = useState(editing?.name ?? "");
  const [url, setUrl] = useState(editing?.url ?? "");
  const [interval, setInterval] = useState(editing?.interval ?? "15s");
  const [enabled, setEnabled] = useState<boolean>(editing?.enabled ?? true);
  const [labels, setLabels] = useState<Pair[]>(recordToPairs(editing?.labels ?? {}));
  const [error, setError] = useState<string | null>(null);

  const urlInvalid = url.trim().length > 0 && !isValidUrl(url.trim());

  const input = useMemo<ScrapeTargetInput>(
    () => ({
      name: name.trim(),
      url: url.trim(),
      interval: interval.trim() || "15s",
      labels: pairsToRecord(labels),
      enabled,
    }),
    [name, url, interval, labels, enabled],
  );

  const mutation = useMutation({
    mutationFn: () =>
      editing
        ? updateScrapeTarget(editing.id, input, project)
        : createScrapeTarget(input, project),
    onSuccess: () => {
      void invalidateTargetsAndHealth(queryClient, project);
      onOpenChange(false);
    },
    onError: (e) => setError((e as Error).message || t("scrapeTargets.saveError")),
  });

  function submit() {
    if (!input.name) return setError(t("scrapeTargets.nameRequired"));
    if (!input.url) return setError(t("scrapeTargets.urlRequired"));
    if (!isValidUrl(input.url)) return setError(t("scrapeTargets.urlInvalid"));
    setError(null);
    mutation.mutate();
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>
            {editing ? t("scrapeTargets.editTarget") : t("scrapeTargets.newTarget")}
          </DialogTitle>
        </DialogHeader>

        <div className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="tgt-name">{t("scrapeTargets.name")}</Label>
            <Input
              id="tgt-name"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder={t("scrapeTargets.namePlaceholder")}
              autoFocus
            />
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="tgt-url">{t("scrapeTargets.url")}</Label>
            <Input
              id="tgt-url"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              placeholder={t("scrapeTargets.urlPlaceholder")}
              className={cn("font-mono text-sm", urlInvalid && "border-destructive")}
              spellCheck={false}
              autoComplete="off"
            />
            {urlInvalid && (
              <p className="text-xs text-destructive">{t("scrapeTargets.urlInvalid")}</p>
            )}
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="tgt-interval">{t("scrapeTargets.interval")}</Label>
            <Input
              id="tgt-interval"
              value={interval}
              onChange={(e) => setInterval(e.target.value)}
              placeholder="15s"
              className="w-32 font-mono text-sm"
            />
          </div>

          <div className="space-y-1.5">
            <Label>{t("scrapeTargets.labels")}</Label>
            <KvEditor pairs={labels} onChange={setLabels} />
          </div>

          <div className="flex items-center justify-between rounded-lg border border-border px-3 py-2">
            <Label htmlFor="tgt-enabled" className="cursor-pointer">
              {t("common.enabled")}
            </Label>
            <Switch id="tgt-enabled" checked={enabled} onCheckedChange={setEnabled} />
          </div>

          {error && (
            <p className="text-sm text-destructive" role="alert">
              {error}
            </p>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={mutation.isPending}>
            {t("common.cancel")}
          </Button>
          <Button onClick={submit} disabled={mutation.isPending}>
            {mutation.isPending && <Loader2 className="size-4 animate-spin" />}
            {editing ? t("common.saveChanges") : t("common.create")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
