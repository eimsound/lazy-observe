import { AlertCircle } from "lucide-react";
import type { TargetHealthStatus } from "@/lib/api/scrape-targets";
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from "@/components/ui/tooltip";
import { cn } from "@/lib/utils";

const STATUS_DOT: Record<TargetHealthStatus, string> = {
  up: "bg-vital-good",
  down: "bg-vital-poor",
  unknown: "bg-muted-foreground/50",
};

export function ScrapeTargetHealthCell({
  status,
  statusLabel,
  lastScrapeText,
  lastError,
  lastErrorLabel,
  lastErrorAria,
}: {
  status: TargetHealthStatus;
  statusLabel: string;
  lastScrapeText?: string;
  lastError?: string;
  lastErrorLabel: string;
  lastErrorAria?: string;
}) {
  return (
    <div className="flex flex-col gap-0.5">
      <div className="flex items-center gap-2">
        <span className={cn("size-2.5 shrink-0 rounded-full", STATUS_DOT[status])} aria-hidden="true" />
        <span className="text-xs font-medium">{statusLabel}</span>
      </div>
      {lastScrapeText && (
        <div className="pl-[1.125rem] text-xs text-muted-foreground">
          {lastScrapeText}
        </div>
      )}
      {lastError && (
        <div className="pl-[1.125rem]">
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                className="inline-flex max-w-60 items-center gap-1 rounded-sm text-left text-xs text-destructive focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                aria-label={lastErrorAria ?? lastError}
              >
                <AlertCircle className="size-3.5 shrink-0" aria-hidden="true" />
                <span className="truncate optical-center">{lastError}</span>
              </button>
            </TooltipTrigger>
            <TooltipContent className="max-w-sm whitespace-normal break-words text-left">
              <p className="font-medium">{lastErrorLabel}</p>
              <p className="mt-0.5 font-mono text-xs">{lastError}</p>
            </TooltipContent>
          </Tooltip>
        </div>
      )}
    </div>
  );
}
