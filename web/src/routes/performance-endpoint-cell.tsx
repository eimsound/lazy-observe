import { HelpTip } from "@/components/common/help-tip";
import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";
import type { EndpointRouteFields } from "./performance-endpoints";

export function EndpointRouteCell({
  endpoint,
  routeLabel,
  routeHint,
}: {
  endpoint: EndpointRouteFields;
  routeLabel: string;
  routeHint?: string;
}) {
  return (
    <div className="flex items-center gap-1.5 text-left">
      <Badge variant="outline" className="font-mono text-[10px]">
        {endpoint.method}
      </Badge>
      <span>
        <span className="inline-flex items-center gap-1">
          <span
            className={cn(
              "text-xs",
              endpoint.route_unmatched ? "italic text-muted-foreground" : "font-mono",
            )}
          >
            {routeLabel}
          </span>
          {routeHint && (
            <span
              className="inline-flex"
              onClick={(event) => event.stopPropagation()}
              onKeyDown={(event) => event.stopPropagation()}
            >
              <HelpTip content={routeHint} />
            </span>
          )}
        </span>
        <span className="block text-[10px] text-muted-foreground">{endpoint.service}</span>
      </span>
    </div>
  );
}
