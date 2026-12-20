/**
 * Cursor-based pagination history stack for newest-first feeds (audit log,
 * notification history, alert events). The stack stores `TCursor | undefined`
 * so page 1 (`before === undefined`) is always preserved and reachable via
 * `popCursorPage`.
 */
export interface CursorPaginationState<TCursor = number> {
  before: TCursor | undefined;
  history: Array<TCursor | undefined>;
}

export function initialCursorPagination<TCursor = number>(): CursorPaginationState<TCursor> {
  return {
    before: undefined,
    history: [],
  };
}

export const INITIAL_CURSOR_PAGINATION: CursorPaginationState<number> = initialCursorPagination();

export function pushCursorPage<TCursor>(
  state: CursorPaginationState<TCursor>,
  nextBefore: TCursor,
): CursorPaginationState<TCursor> {
  return {
    before: nextBefore,
    history: [...state.history, state.before],
  };
}

export function popCursorPage<TCursor>(
  state: CursorPaginationState<TCursor>,
): CursorPaginationState<TCursor> {
  if (state.history.length === 0) return state;
  return {
    before: state.history[state.history.length - 1],
    history: state.history.slice(0, -1),
  };
}

export function canGoBackCursor<TCursor>(state: CursorPaginationState<TCursor>): boolean {
  return state.history.length > 0;
}
