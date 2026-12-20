import type { EndpointStat } from "@/lib/api/performance";

export type EndpointRouteFields = Pick<
  EndpointStat,
  "service" | "method" | "route" | "route_unmatched"
>;

type TranslateFn = (key: string) => string;

export function formatEndpointRoute(
  endpoint: Pick<EndpointStat, "route" | "route_unmatched">,
  t: TranslateFn,
): string {
  if (endpoint.route_unmatched || endpoint.route === null) {
    return t("performance.unmatchedRoute");
  }
  return endpoint.route;
}

export function endpointRowKey(endpoint: EndpointRouteFields): string {
  if (endpoint.route_unmatched || endpoint.route === null) {
    return `${endpoint.service}\0${endpoint.method}\0unmatched`;
  }
  return `${endpoint.service}\0${endpoint.method}\0matched\0${endpoint.route}`;
}

export function compareEndpointRoutes(
  a: Pick<EndpointStat, "route" | "route_unmatched">,
  b: Pick<EndpointStat, "route" | "route_unmatched">,
): number {
  if (a.route_unmatched !== b.route_unmatched) {
    return a.route_unmatched ? 1 : -1;
  }
  return (a.route ?? "").localeCompare(b.route ?? "");
}
