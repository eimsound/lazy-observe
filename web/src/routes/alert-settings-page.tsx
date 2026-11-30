import { PageContainer } from "@/components/layout/page";
import { AlertConfigCard } from "@/components/settings/alert-config-card";

export function AlertSettingsPage() {
  return (
    <PageContainer className="max-w-3xl space-y-6">
      <AlertConfigCard />
    </PageContainer>
  );
}
