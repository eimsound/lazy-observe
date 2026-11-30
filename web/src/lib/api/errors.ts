import { AUTH_ERROR_CODES } from "@/lib/api/auth-contract";
import { ApiError } from "@/lib/api/client";

export function isForbiddenError(error: unknown): boolean {
  return error instanceof ApiError && error.status === 403;
}

export function isProjectForbiddenError(error: unknown): boolean {
  if (typeof error !== "object" || error === null) return false;
  const { status, code } = error as { status?: unknown; code?: unknown };
  return status === 403 && code === AUTH_ERROR_CODES.projectForbidden;
}

export function formatErrorMessage(error: unknown, fallback: string): string {
  if (error instanceof ApiError && error.message) return error.message;
  if (error instanceof Error && error.message) return error.message;
  return fallback;
}
