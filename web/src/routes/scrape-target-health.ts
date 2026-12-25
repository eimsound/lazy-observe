import type {
  ScrapeTarget,
  TargetHealth,
  TargetHealthStatus,
} from "@/lib/api/scrape-targets";

export interface TargetHealthView {
  status: TargetHealthStatus;
  lastScrapeAt: string | null;
  lastError?: string;
}

export function resolveTargetHealthView(
  target: Pick<ScrapeTarget, "enabled">,
  health?: TargetHealth,
): TargetHealthView {
  if (!target.enabled) {
    return { status: "unknown", lastScrapeAt: null };
  }
  const status: TargetHealthStatus = health?.status ?? "unknown";
  const rawError = health?.last_error;
  const lastError = status !== "up" && rawError && rawError.trim() !== "" ? rawError : undefined;
  return {
    status,
    lastScrapeAt: health?.last_scrape_at ?? null,
    ...(lastError !== undefined ? { lastError } : {}),
  };
}
