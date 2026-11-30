import { Fragment, useEffect } from "react";
import { Outlet, useNavigate, useRouterState } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { FolderKanban } from "lucide-react";
import { useAuth } from "@/lib/auth/auth-provider";
import { canAccessRoute } from "@/lib/auth/permissions";
import { ProjectProvider, useProject } from "@/lib/project/project-provider";
import { isGlobalProjectRoute, routeProjectScopeKey } from "@/lib/project/route-scope";
import { initWebSelfMonitoring } from "@/lib/self-monitoring";
import { EmptyState } from "@/components/common/empty-state";
import { PageContainer } from "@/components/layout/page";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { AppShell } from "./app-shell";
import { RouteAccessGuard } from "./route-access-guard";

function ScopedOutlet() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const { user } = useAuth();
  const { projects, currentSlug } = useProject();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const scopeKey = routeProjectScopeKey(pathname, currentSlug);
  const isAdmin = user?.role === "admin";

  return (
    <RouteAccessGuard>
      {projects.length === 0 && !isGlobalProjectRoute(pathname) ? (
        <PageContainer>
          <Card>
            <CardContent className="py-12">
              <EmptyState
                icon={<FolderKanban className="size-6" />}
                title={isAdmin ? t("projects.empty") : t("projects.noAccessTitle")}
                desc={isAdmin ? t("projects.noProjectsAdminDesc") : t("projects.noAccessUserDesc")}
                action={
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() =>
                      void navigate({ to: isAdmin ? "/settings/projects" : "/account" })
                    }
                  >
                    {isAdmin ? t("projects.goToProjects") : t("projects.goToAccount")}
                  </Button>
                }
              />
            </CardContent>
          </Card>
        </PageContainer>
      ) : (
        <Fragment key={scopeKey}>
          <Outlet />
        </Fragment>
      )}
    </RouteAccessGuard>
  );
}

export function AuthenticatedAppLayout() {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const blockReplay = !canAccessRoute(pathname, "viewer");

  useEffect(() => {
    void initWebSelfMonitoring();
  }, []);

  return (
    <ProjectProvider>
      <AppShell blockReplay={blockReplay}>
        <ScopedOutlet />
      </AppShell>
    </ProjectProvider>
  );
}
