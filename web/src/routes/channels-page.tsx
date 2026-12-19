import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import {
  Check,
  Loader2,
  Pencil,
  Plus,
  Send,
  ShieldAlert,
  Trash2,
  X,
} from "lucide-react";
import {
  listChannels,
  createChannel,
  updateChannel,
  deleteChannel,
  testChannel,
  CHANNEL_TYPES,
  type NotificationChannel,
  type ChannelInput,
  type ChannelType,
  type ChannelTestResult,
} from "@/lib/api/alerts";
import {
  CHANNEL_FIELDS,
  buildChannelConfigPayload,
  formatChannelSummary,
  hasChannelDestinationChanged,
  initChannelFormConfig,
} from "@/lib/alerts/channel-summary";
import { useEffectiveRole } from "@/lib/auth/use-effective-role";
import { hasCapability } from "@/lib/auth/permissions";
import { useProject } from "@/lib/project/project-provider";
import { projectQueryKey } from "@/lib/project/project-scope";
import { useProjectQuery } from "@/lib/project/use-project-query";
import { PageActions, PageContainer } from "@/components/layout/page";
import { EmptyState } from "@/components/common/empty-state";
import { formatErrorMessage } from "@/lib/api/errors";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { ConfirmDialog } from "@/components/common/confirm-dialog";
import { Card, CardContent } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Badge } from "@/components/ui/badge";
import { Switch } from "@/components/ui/switch";
import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogFooter,
} from "@/components/ui/dialog";
import { queryViewState } from "./query-view-state";

function typeLabelKey(type: ChannelType): string {
  if (type === "smtp") return "alerts.typeEmail";
  if (type === "slack") return "alerts.typeSlack";
  return `alerts.type${type.charAt(0).toUpperCase()}${type.slice(1)}`;
}

function invalidateChannelQueries(
  queryClient: ReturnType<typeof useQueryClient>,
  project: string,
): void {
  void queryClient.invalidateQueries({ queryKey: projectQueryKey(project, ["channels"]) });
  void queryClient.invalidateQueries({ queryKey: projectQueryKey(project, ["alert-rules"]) });
  void queryClient.invalidateQueries({ queryKey: ["alert-config"] });
}

export function ChannelsPage() {
  const { currentSlug } = useProject();
  return <ChannelsPageContent key={currentSlug} project={currentSlug} />;
}

function ChannelsPageContent({ project }: { project: string }) {
  const { t } = useTranslation();
  const role = useEffectiveRole();
  const canManage = hasCapability(role, "channels:write");
  const queryClient = useQueryClient();

  const channels = useProjectQuery({
    queryKey: ["channels"],
    queryFn: ({ signal, project: slug }) => listChannels(signal, slug),
    enabled: canManage,
    retry: false,
  });

  const [formOpen, setFormOpen] = useState(false);
  const [editing, setEditing] = useState<NotificationChannel | null>(null);
  const [deleting, setDeleting] = useState<NotificationChannel | null>(null);
  const [testResults, setTestResults] = useState<Record<string, ChannelTestResult>>({});
  const testTimersRef = useRef<Map<string, ReturnType<typeof setTimeout>>>(new Map());

  useEffect(() => {
    const timers = testTimersRef.current;
    return () => {
      for (const timer of timers.values()) {
        clearTimeout(timer);
      }
      timers.clear();
    };
  }, []);

  function recordTestResult(id: string, result: ChannelTestResult) {
    const prevTimer = testTimersRef.current.get(id);
    if (prevTimer !== undefined) {
      clearTimeout(prevTimer);
    }
    setTestResults((prev) => ({ ...prev, [id]: result }));
    const timer = setTimeout(() => {
      testTimersRef.current.delete(id);
      setTestResults((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
    }, 4000);
    testTimersRef.current.set(id, timer);
  }

  const test = useMutation({
    mutationFn: (id: string) => testChannel(id, project),
    onSuccess: (res, id) => {
      recordTestResult(id, res);
    },
    onError: (err, id) => {
      recordTestResult(id, {
        ok: false,
        message: formatErrorMessage(err, t("alerts.testFailed")),
      });
    },
  });

  if (!canManage) {
    return (
      <PageContainer>
        <Card>
          <CardContent>
            <EmptyState
              icon={<ShieldAlert className="size-6" />}
              title={t("common.forbiddenTitle")}
              desc={t("alerts.channelsForbiddenDesc")}
            />
          </CardContent>
        </Card>
      </PageContainer>
    );
  }

  function openNew() {
    setEditing(null);
    setFormOpen(true);
  }
  function openEdit(ch: NotificationChannel) {
    setEditing(ch);
    setFormOpen(true);
  }

  const rows = channels.data ?? [];
  const viewState = queryViewState({
    hasData: channels.data !== undefined,
    isLoading: channels.isLoading,
    isError: channels.isError,
    isEmpty: rows.length === 0,
  });

  return (
    <PageContainer>
      <PageActions>
        <Button onClick={openNew} className="gap-1.5">
          <Plus className="size-4" />
          {t("alerts.newChannel")}
        </Button>
      </PageActions>

      {viewState === "stale" && (
        <QueryStaleNotice
          isRetrying={channels.isFetching}
          onRetry={() => void channels.refetch()}
        />
      )}

      {viewState === "pending" ? (
        <div className="grid gap-3 sm:grid-cols-2">
          {[0, 1, 2, 3].map((i) => (
            <Skeleton key={i} className="h-28 w-full" />
          ))}
        </div>
      ) : viewState === "error" ? (
        <Card>
          <CardContent>
            <QueryErrorState
              error={channels.error}
              forbiddenDesc={t("alerts.channelsForbiddenDesc")}
              onRetry={() => void channels.refetch()}
            />
          </CardContent>
        </Card>
      ) : viewState === "empty" ? (
        <Card>
          <CardContent>
            <EmptyState
              icon={<Send className="size-6" />}
              title={t("alerts.noChannels")}
              desc={t("alerts.noChannelsDesc")}
            />
          </CardContent>
        </Card>
      ) : (
        <div className="grid gap-3 sm:grid-cols-2">
          {rows.map((ch) => {
            const result = testResults[ch.id];
            const testing = test.isPending && test.variables === ch.id;
            return (
              <Card key={ch.id}>
                <CardContent className="flex flex-col gap-3 p-4">
                  <div className="flex items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <span className="truncate font-medium">{ch.name}</span>
                        {!ch.enabled && (
                          <Badge variant="secondary" className="shrink-0 text-[11px]">
                            {t("common.disabled")}
                          </Badge>
                        )}
                      </div>
                      <Badge variant="outline" className="mt-1 text-[11px]">
                        {t(typeLabelKey(ch.type))}
                      </Badge>
                    </div>
                    <div className="flex shrink-0 items-center gap-1">
                      <Button variant="ghost" size="icon" aria-label={t("common.edit")} onClick={() => openEdit(ch)}>
                        <Pencil className="size-4" />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        aria-label={t("alerts.deleteChannel")}
                        onClick={() => setDeleting(ch)}
                      >
                        <Trash2 className="size-4 text-destructive" />
                      </Button>
                    </div>
                  </div>

                  <div className="truncate font-mono text-xs text-muted-foreground">
                    {formatChannelSummary(ch)}
                  </div>

                  <div className="flex flex-wrap items-center gap-2">
                    <Button
                      variant="outline"
                      size="sm"
                      className="gap-1.5"
                      disabled={testing}
                      onClick={() => test.mutate(ch.id)}
                    >
                      {testing ? <Loader2 className="size-3.5 animate-spin" /> : <Send className="size-3.5" />}
                      {testing ? t("common.testing") : t("alerts.sendTest")}
                    </Button>
                    {result && (
                      <span
                        className={cn(
                          "inline-flex min-w-0 items-center gap-1 text-xs font-medium",
                          result.ok ? "text-level-info" : "text-destructive",
                        )}
                        role={result.ok ? "status" : "alert"}
                      >
                        {result.ok ? <Check className="size-3.5 shrink-0" /> : <X className="size-3.5 shrink-0" />}
                        <span className="shrink-0">
                          {result.ok ? t("alerts.testSuccess") : t("alerts.testFailed")}
                        </span>
                        <span className="truncate font-normal text-muted-foreground" title={result.message}>
                          · {result.message}
                        </span>
                      </span>
                    )}
                  </div>
                </CardContent>
              </Card>
            );
          })}
        </div>
      )}

      {formOpen && (
        <ChannelFormDialog
          key={`${project}:${editing?.id ?? "new"}`}
          open={formOpen}
          onOpenChange={setFormOpen}
          editing={editing}
          project={project}
        />
      )}
      {deleting && (
        <ConfirmDialog
          key={deleting.id}
          open
          onOpenChange={(o) => !o && setDeleting(null)}
          title={t("alerts.deleteChannelConfirm", { name: deleting.name })}
          description={t("alerts.deleteChannelConfirmDesc")}
          confirmLabel={t("alerts.deleteChannel")}
          onConfirm={async () => {
            await deleteChannel(deleting.id, project);
            invalidateChannelQueries(queryClient, project);
            setDeleting(null);
          }}
        />
      )}
    </PageContainer>
  );
}

function ChannelFormDialog({
  open,
  onOpenChange,
  editing,
  project,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  editing: NotificationChannel | null;
  project: string;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();

  const initial = initChannelFormConfig(editing);
  const [name, setName] = useState(editing?.name ?? "");
  const [type, setType] = useState<ChannelType>(editing?.type ?? "webhook");
  const [config, setConfig] = useState<Record<string, string>>(initial.values);
  const [storedSecrets, setStoredSecrets] = useState<Record<string, boolean>>(initial.storedSecrets);
  const [enabled, setEnabled] = useState<boolean>(editing?.enabled ?? true);
  const [error, setError] = useState<string | null>(null);

  const fields = CHANNEL_FIELDS[type];
  const savedValues = editing && type === editing.type ? initial.values : undefined;
  const destinationChanged = hasChannelDestinationChanged(type, config, savedValues);

  const mutation = useMutation({
    mutationFn: (input: ChannelInput) =>
      editing ? updateChannel(editing.id, input, project) : createChannel(input, project),
    onSuccess: () => {
      invalidateChannelQueries(queryClient, project);
      onOpenChange(false);
    },
    onError: (e) => setError((e as Error).message || t("alerts.channelSaveError")),
  });

  function submit() {
    if (!name.trim()) return setError(t("alerts.channelNameRequired"));
    for (const f of fields) {
      const hasValue = (config[f.key] ?? "").trim() !== "";
      const hasStoredSecret = Boolean(
        editing && f.password && storedSecrets[f.key] && !destinationChanged,
      );
      if (f.required && !hasValue && !hasStoredSecret) {
        return setError(t("alerts.configRequired"));
      }
    }
    setError(null);
    const cleanConfig = buildChannelConfigPayload(
      type,
      config,
      storedSecrets,
      Boolean(editing),
      savedValues,
    );
    mutation.mutate({ name: name.trim(), type, config: cleanConfig, enabled });
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{editing ? t("alerts.editChannel") : t("alerts.newChannel")}</DialogTitle>
        </DialogHeader>

        <div className="space-y-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="c-name">{t("alerts.channelName")}</Label>
              <Input
                id="c-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                autoFocus
              />
            </div>
            <div className="space-y-1.5">
              <Label>{t("alerts.channelType")}</Label>
              <Select
                value={type}
                onValueChange={(v) => {
                  const nextType = v as ChannelType;
                  setType(nextType);
                  if (editing && nextType !== editing.type) {
                    setStoredSecrets({});
                  }
                }}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {CHANNEL_TYPES.map((ty) => (
                    <SelectItem key={ty} value={ty}>
                      {t(typeLabelKey(ty))}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="space-y-3 rounded-lg border border-border p-3">
            {fields.map((f) => (
              <div key={f.key} className="space-y-1.5">
                <Label htmlFor={`c-${f.key}`}>
                  {t(f.labelKey)}
                  {!f.required && (
                    <span className="ml-1 text-xs font-normal text-muted-foreground">
                      ({t("common.optional")})
                    </span>
                  )}
                </Label>
                <Input
                  id={`c-${f.key}`}
                  type={f.password ? "password" : "text"}
                  value={config[f.key] ?? ""}
                  placeholder={
                    f.password && storedSecrets[f.key]
                      ? t(destinationChanged ? "alerts.secretReentryPlaceholder" : "alerts.secretStoredPlaceholder")
                      : undefined
                  }
                  onChange={(e) => setConfig((prev) => ({ ...prev, [f.key]: e.target.value }))}
                  className="font-mono text-sm"
                  spellCheck={false}
                  autoComplete="off"
                />
              </div>
            ))}
          </div>

          <div className="flex items-center justify-between rounded-lg border border-border px-3 py-2">
            <Label htmlFor="c-enabled" className="cursor-pointer">
              {t("common.enabled")}
            </Label>
            <Switch id="c-enabled" checked={enabled} onCheckedChange={setEnabled} />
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
