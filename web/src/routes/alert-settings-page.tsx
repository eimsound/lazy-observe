import { useTranslation } from "react-i18next";
import { ShieldAlert } from "lucide-react";
import { useAuth } from "@/lib/auth/auth-provider";
import { hasCapability } from "@/lib/auth/permissions";
import { PageContainer } from "@/components/layout/page";
import { EmptyState } from "@/components/common/empty-state";
import { AlertConfigCard } from "@/components/settings/alert-config-card";
import { Card, CardContent } from "@/components/ui/card";

export function AlertSettingsPage() {
  const { t } = useTranslation();
  const { role } = useAuth();
  const canRead = hasCapability(role, "alerts:read");

  if (!canRead) {
    return (
      <PageContainer>
        <Card>
          <CardContent>
            <EmptyState
              icon={<ShieldAlert className="size-6" />}
              title={t("common.forbiddenTitle")}
              desc={t("alerts.settingsForbiddenDesc")}
            />
          </CardContent>
        </Card>
      </PageContainer>
    );
  }

  return (
    <PageContainer className="max-w-3xl space-y-6">
      <AlertConfigCard />
    </PageContainer>
  );
}
