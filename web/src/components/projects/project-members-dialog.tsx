import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Loader2, Plus, Trash2, Users } from "lucide-react";
import { PROJECT_ROLES, type ProjectRole } from "@/lib/api/auth";
import { formatErrorMessage } from "@/lib/api/errors";
import {
  filterAddableProjectUsers,
  listProjectMembers,
  removeProjectMember,
  upsertProjectMember,
  type Project,
  type ProjectMember,
} from "@/lib/api/projects";
import { listUsers } from "@/lib/api/users";
import { ConfirmDialog } from "@/components/common/confirm-dialog";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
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

/**
 * Admin-only dialog to assign, change, and revoke explicit per-project
 * memberships (`member` | `viewer`) for non-admin users (`role === "user"`),
 * including on the protected `lazy-observe` self-monitoring project.
 */
export function ProjectMembersDialog({
  project,
  onOpenChange,
}: {
  project: Project;
  onOpenChange: (open: boolean) => void;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const projectId = project.id;

  const membersQuery = useQuery({
    queryKey: ["project-members", projectId],
    queryFn: ({ signal }) => listProjectMembers(projectId, signal),
    retry: false,
    refetchOnWindowFocus: false,
  });

  const usersQuery = useQuery({
    queryKey: ["users"],
    queryFn: ({ signal }) => listUsers(signal),
    retry: false,
    refetchOnWindowFocus: false,
  });

  const [selectedUserId, setSelectedUserId] = useState("");
  const [selectedRole, setSelectedRole] = useState<ProjectRole>("viewer");
  const [removing, setRemoving] = useState<ProjectMember | null>(null);
  const [error, setError] = useState<string | null>(null);

  const memberRows = membersQuery.data ?? [];
  const candidates = filterAddableProjectUsers(usersQuery.data ?? [], memberRows);
  const effectiveSelectedUserId = candidates.some((u) => u.id === selectedUserId)
    ? selectedUserId
    : "";

  const invalidateMembershipQueries = () => {
    void queryClient.invalidateQueries({ queryKey: ["project-members", projectId] });
    void queryClient.invalidateQueries({ queryKey: ["projects"] });
  };

  const addMutation = useMutation({
    mutationFn: () => upsertProjectMember(projectId, effectiveSelectedUserId, selectedRole),
    onMutate: () => setError(null),
    onSuccess: () => {
      setSelectedUserId("");
      invalidateMembershipQueries();
    },
    onError: (err) => setError(formatErrorMessage(err, t("projects.memberSaveError"))),
  });

  const roleMutation = useMutation({
    mutationFn: ({ userId, role }: { userId: string; role: ProjectRole }) =>
      upsertProjectMember(projectId, userId, role),
    onMutate: () => setError(null),
    onSuccess: invalidateMembershipQueries,
    onError: (err) => setError(formatErrorMessage(err, t("projects.memberSaveError"))),
  });

  const viewState = queryViewState({
    hasData: membersQuery.data !== undefined,
    isLoading: membersQuery.isLoading,
    isError: membersQuery.isError,
    isEmpty: memberRows.length === 0,
  });

  return (
    <Dialog open onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[90vh] max-w-2xl overflow-y-auto" aria-describedby={undefined}>
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2 pr-6">
            <Users className="size-4" />
            {t("projects.membersFor", { name: project.name })}
          </DialogTitle>
        </DialogHeader>

        <div className="flex flex-wrap items-end gap-2">
          <div className="min-w-44 flex-1 space-y-1.5">
            <Label htmlFor="pm-user">{t("projects.selectUser")}</Label>
            <Select
              value={effectiveSelectedUserId}
              onValueChange={setSelectedUserId}
              disabled={candidates.length === 0 || addMutation.isPending}
            >
              <SelectTrigger id="pm-user" aria-label={t("projects.selectUser")}>
                <SelectValue
                  placeholder={
                    candidates.length === 0
                      ? t("projects.noAddableUsers")
                      : t("projects.selectUserPlaceholder")
                  }
                />
              </SelectTrigger>
              <SelectContent>
                {candidates.map((u) => (
                  <SelectItem key={u.id} value={u.id}>
                    {u.display_name && u.display_name !== u.username
                      ? `${u.username} (${u.display_name})`
                      : u.username}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="w-28 space-y-1.5">
            <Label htmlFor="pm-role">{t("projects.memberRole")}</Label>
            <Select
              value={selectedRole}
              onValueChange={(v) => setSelectedRole(v as ProjectRole)}
              disabled={addMutation.isPending}
            >
              <SelectTrigger id="pm-role" aria-label={t("projects.memberRole")}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {PROJECT_ROLES.map((r) => (
                  <SelectItem key={r} value={r}>
                    {t(`roles.${r}`)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <Button
            onClick={() => addMutation.mutate()}
            disabled={!effectiveSelectedUserId || addMutation.isPending}
            className="gap-1.5"
          >
            {addMutation.isPending ? (
              <Loader2 className="size-4 animate-spin" />
            ) : (
              <Plus className="size-4" />
            )}
            {t("projects.addMember")}
          </Button>
        </div>

        {usersQuery.isError && (
          <p className="text-sm text-destructive" role="alert">
            {formatErrorMessage(usersQuery.error, t("common.loadFailed"))}
          </p>
        )}

        {error && (
          <p className="text-sm text-destructive" role="alert">
            {error}
          </p>
        )}

        {viewState === "stale" && (
          <QueryStaleNotice
            isRetrying={membersQuery.isFetching}
            onRetry={() => void membersQuery.refetch()}
          />
        )}

        <div className="rounded-lg border border-border">
          {viewState === "pending" ? (
            <div className="space-y-2 p-3">
              <Skeleton className="h-8 w-full" />
              <Skeleton className="h-8 w-full" />
            </div>
          ) : viewState === "error" ? (
            <QueryErrorState
              error={membersQuery.error}
              onRetry={() => void membersQuery.refetch()}
            />
          ) : viewState === "empty" ? (
            <p className="px-3 py-6 text-center text-sm text-muted-foreground">
              {t("projects.noMembers")}
            </p>
          ) : (
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border text-left text-xs uppercase tracking-wider text-muted-foreground">
                  <th className="px-3 py-2 font-medium">{t("users.colUser")}</th>
                  <th className="px-3 py-2 font-medium">{t("projects.memberRole")}</th>
                  <th className="px-3 py-2" />
                </tr>
              </thead>
              <tbody>
                {memberRows.map((m) => (
                  <tr key={m.user_id} className="border-b border-border/60 last:border-0">
                    <td className="px-3 py-2 font-medium">
                      <span>{m.username}</span>
                      {m.display_name && m.display_name !== m.username && (
                        <span className="ml-2 text-xs font-normal text-muted-foreground">
                          {m.display_name}
                        </span>
                      )}
                    </td>
                    <td className="px-3 py-2">
                      <Select
                        value={m.role}
                        onValueChange={(v) =>
                          roleMutation.mutate({ userId: m.user_id, role: v as ProjectRole })
                        }
                        disabled={roleMutation.isPending}
                      >
                        <SelectTrigger className="w-28" aria-label={t("projects.memberRole")}>
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {PROJECT_ROLES.map((r) => (
                            <SelectItem key={r} value={r}>
                              {t(`roles.${r}`)}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </td>
                    <td className="px-3 py-2 text-right">
                      <Button
                        variant="ghost"
                        size="icon"
                        aria-label={t("projects.removeMember")}
                        onClick={() => setRemoving(m)}
                      >
                        <Trash2 className="size-4 text-destructive" />
                      </Button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      </DialogContent>

      {removing && (
        <ConfirmDialog
          key={removing.user_id}
          open
          onOpenChange={(o) => !o && setRemoving(null)}
          title={t("projects.removeMemberConfirm", { name: removing.username })}
          description={t("projects.removeMemberConfirmDesc")}
          confirmLabel={t("projects.removeMember")}
          onConfirm={async () => {
            await removeProjectMember(projectId, removing.user_id);
            invalidateMembershipQueries();
            setRemoving(null);
          }}
        />
      )}
    </Dialog>
  );
}
