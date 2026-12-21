import { AlertCircle, Loader2, RefreshCw } from "lucide-react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

export function QueryStaleNotice({
  onRetry,
  isRetrying = false,
  title,
  description,
  variant = "warning",
  testId = "query-stale-notice",
}: {
  onRetry: () => void;
  isRetrying?: boolean;
  title?: string;
  description?: string;
  variant?: "warning" | "error";
  testId?: string;
}) {
  const { t } = useTranslation();
  const isError = variant === "error";

  return (
    <div
      data-testid={testId}
      role={isError ? "alert" : "status"}
      className={cn(
        "mb-3 flex flex-wrap items-center justify-between gap-3 rounded-md border px-3 py-2",
        isError
          ? "border-destructive/30 bg-destructive/5"
          : "border-amber-500/30 bg-amber-500/5",
      )}
    >
      <div className="flex min-w-0 items-start gap-2">
        <AlertCircle
          aria-hidden="true"
          className={cn(
            "mt-0.5 size-4 shrink-0",
            isError ? "text-destructive" : "text-amber-600",
          )}
        />
        <div>
          <div className="text-sm font-medium">{title ?? t("common.staleDataTitle")}</div>
          <p className="text-xs text-muted-foreground">
            {description ?? t("common.staleDataDesc")}
          </p>
        </div>
      </div>
      <Button variant="outline" size="sm" onClick={onRetry} disabled={isRetrying}>
        {isRetrying ? (
          <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />
        ) : (
          <RefreshCw className="size-3.5" aria-hidden="true" />
        )}
        {t("common.retry")}
      </Button>
    </div>
  );
}
