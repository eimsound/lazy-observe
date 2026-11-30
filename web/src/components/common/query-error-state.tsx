import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { AlertCircle, ShieldAlert } from "lucide-react";
import { useTranslation } from "react-i18next";
import {
  formatErrorMessage,
  isForbiddenError,
  isProjectForbiddenError,
} from "@/lib/api/errors";
import { useOptionalProject } from "@/lib/project/project-provider";
import { EmptyState } from "@/components/common/empty-state";
import { Button } from "@/components/ui/button";

/**
 * Renders a clear error or 403 forbidden state instead of letting failed queries
 * fall through into a misleading empty-list state.
 */
export function QueryErrorState({
  error,
  onRetry,
  forbiddenTitle,
  forbiddenDesc,
  errorTitle,
}: {
  error: unknown;
  onRetry?: () => void;
  forbiddenTitle?: string;
  forbiddenDesc?: string;
  errorTitle?: string;
}) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const projectCtx = useOptionalProject();

  if (isProjectForbiddenError(error)) {
    const otherProject = projectCtx?.projects.find((p) => p.slug !== projectCtx.currentSlug);
    return (
      <EmptyState
        icon={<ShieldAlert className="size-6 text-destructive" />}
        title={t("common.projectForbiddenTitle")}
        desc={t("common.projectForbiddenDesc")}
        action={
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              void queryClient.invalidateQueries({ queryKey: ["projects"] });
              if (otherProject) {
                projectCtx?.setCurrent(otherProject.slug);
                void navigate({ to: "/" });
              } else {
                void navigate({ to: "/account" });
              }
            }}
          >
            {otherProject
              ? t("topbar.openProject", { name: otherProject.name || otherProject.slug })
              : t("projects.goToAccount")}
          </Button>
        }
      />
    );
  }

  if (isForbiddenError(error)) {
    return (
      <EmptyState
        icon={<ShieldAlert className="size-6 text-destructive" />}
        title={forbiddenTitle ?? t("common.forbiddenTitle")}
        desc={forbiddenDesc ?? t("common.forbiddenDesc")}
      />
    );
  }

  return (
    <EmptyState
      icon={<AlertCircle className="size-6 text-destructive" />}
      title={errorTitle ?? t("common.loadFailed")}
      desc={formatErrorMessage(error, t("common.queryErrorDesc"))}
      action={
        onRetry ? (
          <Button variant="outline" size="sm" onClick={onRetry}>
            {t("common.retry")}
          </Button>
        ) : undefined
      }
    />
  );
}
