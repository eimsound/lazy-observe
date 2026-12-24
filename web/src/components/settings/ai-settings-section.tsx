import type { ReactNode } from "react";
import type { UseQueryResult } from "@tanstack/react-query";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { QueryErrorState } from "@/components/common/query-error-state";
import { QueryStaleNotice } from "@/components/common/query-stale-notice";
import { queryViewState } from "@/routes/query-view-state";

export function AiSettingsSection({ title, action, children }: {
  title: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <Card className="min-w-0">
      <CardHeader className="flex-row flex-wrap items-center justify-between gap-2 border-b p-4">
        <CardTitle className="text-sm">{title}</CardTitle>
        {action}
      </CardHeader>
      <CardContent className="space-y-3 p-4">{children}</CardContent>
    </Card>
  );
}

export function AiQueryContent<T>({ query, empty, children }: {
  query: UseQueryResult<T>;
  empty?: string;
  children: (data: T) => ReactNode;
}) {
  const isEmpty = Array.isArray(query.data) && query.data.length === 0;
  const state = queryViewState({
    hasData: query.data !== undefined, isLoading: query.isLoading, isError: query.isError,
    isEmpty,
  });
  const retry = () => void query.refetch();
  if (state === "pending") return <Skeleton className="h-8 w-full" />;
  if (state === "error") return <QueryErrorState error={query.error} onRetry={retry} />;
  return (
    <>
      {state === "stale" && <QueryStaleNotice isRetrying={query.isFetching} onRetry={retry} />}
      {query.data === undefined || isEmpty
        ? <p className="text-xs text-muted-foreground">{empty}</p>
        : children(query.data)}
    </>
  );
}
