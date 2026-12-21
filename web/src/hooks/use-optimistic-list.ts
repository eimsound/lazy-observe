import {
  useMutation,
  useQueryClient,
  type QueryClient,
  type QueryKey,
  type UseMutationResult,
} from "@tanstack/react-query";
import { formatErrorMessage } from "@/lib/api/errors";

/**
 * Pure optimistic cache helper: applies `updater` only when cached data exists.
 */
export function applyOptimisticData<TData>(
  previous: TData | undefined,
  updater: (data: TData) => TData,
): TData | undefined {
  if (previous === undefined) return previous;
  return updater(previous);
}

export interface OptimisticListContext<TData> {
  previous: TData | undefined;
  hasPrevious: boolean;
  targetQueryKey: QueryKey;
  targetInvalidateKey: QueryKey;
  targetExtraInvalidateKeys: readonly QueryKey[];
}

export interface UseOptimisticListOptions<TData, TVariables, TResult = unknown> {
  /** Exact query key whose cached list/envelope is optimistically updated. */
  queryKey: QueryKey;
  /** Broader prefix key invalidated on settle (defaults to `queryKey`). */
  invalidateKey?: QueryKey;
  /** Additional query keys snapshotted on mutate and invalidated on settle. */
  extraInvalidateKeys?: readonly QueryKey[];
  /** Performs the backend mutation. */
  mutationFn: (variables: TVariables) => Promise<TResult>;
  /** Produces the next cached value synchronously before the request settles. */
  optimisticUpdate: (previous: TData, variables: TVariables) => TData;
  /** Optional error callback (called with `null` on mutate start and a formatted message on error). */
  onErrorMessage?: (message: string | null) => void;
  /** Fallback error message when the error lacks a human-readable message. */
  fallbackError: string;
}

/**
 * Builds optimistic mutation lifecycle callbacks that snapshot `queryKey` and
 * `invalidateKey` inside `onMutate`, ensuring mid-flight project/tab/page
 * switches never roll back or invalidate the wrong cache entry.
 */
export function createOptimisticListHandlers<TData, TVariables, TResult = unknown>(
  queryClient: QueryClient,
  getOptions: () => Omit<UseOptimisticListOptions<TData, TVariables, TResult>, "mutationFn">,
) {
  return {
    onMutate: (variables: TVariables): OptimisticListContext<TData> => {
      const { queryKey, invalidateKey, extraInvalidateKeys, optimisticUpdate, onErrorMessage } =
        getOptions();
      onErrorMessage?.(null);
      const targetQueryKey = queryKey;
      const targetInvalidateKey = invalidateKey ?? queryKey;
      const targetExtraInvalidateKeys = extraInvalidateKeys ? [...extraInvalidateKeys] : [];
      const previous = queryClient.getQueryData<TData>(targetQueryKey);
      const hasPrevious = previous !== undefined;
      queryClient.setQueryData<TData>(targetQueryKey, (old) =>
        applyOptimisticData(old, (data) => optimisticUpdate(data, variables)),
      );
      return {
        previous,
        hasPrevious,
        targetQueryKey,
        targetInvalidateKey,
        targetExtraInvalidateKeys,
      };
    },
    onError: (
      err: unknown,
      _variables: TVariables,
      context: OptimisticListContext<TData> | undefined,
    ) => {
      const { onErrorMessage, fallbackError } = getOptions();
      if (context?.hasPrevious) {
        queryClient.setQueryData<TData>(context.targetQueryKey, context.previous);
      }
      onErrorMessage?.(formatErrorMessage(err, fallbackError));
    },
    onSettled: async (
      _data: TResult | undefined,
      _err: unknown,
      _variables: TVariables,
      context: OptimisticListContext<TData> | undefined,
    ) => {
      const { queryKey, invalidateKey, extraInvalidateKeys } = getOptions();
      const primaryKey = context?.targetInvalidateKey ?? invalidateKey ?? queryKey;
      const extras = context?.targetExtraInvalidateKeys ?? extraInvalidateKeys ?? [];
      if (extras.length === 0) {
        await queryClient.invalidateQueries({ queryKey: primaryKey });
        return;
      }
      await Promise.all(
        extras.map((key) => queryClient.cancelQueries({ queryKey: key })),
      );
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: primaryKey }),
        ...extras.map((key) => queryClient.invalidateQueries({ queryKey: key })),
      ]);
    },
  };
}

/**
 * Shared optimistic list mutation hook: snapshots cached data, applies an
 * immediate optimistic update, rolls back cleanly on error while surfacing a
 * formatted message, and invalidates the backing query prefix on settle.
 */
export function useOptimisticList<TData, TVariables, TResult = unknown>({
  queryKey,
  invalidateKey,
  extraInvalidateKeys,
  mutationFn,
  optimisticUpdate,
  onErrorMessage,
  fallbackError,
}: UseOptimisticListOptions<TData, TVariables, TResult>): UseMutationResult<
  TResult,
  unknown,
  TVariables,
  OptimisticListContext<TData>
> {
  const queryClient = useQueryClient();
  const handlers = createOptimisticListHandlers<TData, TVariables, TResult>(
    queryClient,
    () => ({
      queryKey,
      invalidateKey,
      extraInvalidateKeys,
      optimisticUpdate,
      onErrorMessage,
      fallbackError,
    }),
  );

  return useMutation<TResult, unknown, TVariables, OptimisticListContext<TData>>({
    mutationFn,
    onMutate: handlers.onMutate,
    onError: handlers.onError,
    onSettled: (data, err, variables, context) => {
      void handlers.onSettled(data, err, variables, context);
    },
  });
}
