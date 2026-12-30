import { useState } from "react";
import { createFileRoute } from "@tanstack/react-router";
import { t, useLocale, type MessageKey } from "@/lib/i18n";
import { AppShell } from "@/components/app-shell";
import { Button } from "@/components/ui/button";
import { Alert, AlertDescription } from "@/components/ui/alert";
import type { AdminTab } from "./-admin/api";
import { useAdmin } from "./-admin/use-admin";
import { AuthForm } from "./-admin/auth-form";
import { ChannelsTab } from "./-admin/channels-tab";
import { PricingTab } from "./-admin/pricing-tab";
import { TokensTab } from "./-admin/tokens-tab";
import { WalletsTab } from "./-admin/wallets-tab";
import { GatewayLogsTab } from "./-admin/logs-tab";
import { AuditTab } from "./-admin/audit-tab";

const adminTabs = [
  ["channels", "Channels"],
  ["pricing", "Pricing"],
  ["tokens", "API tokens"],
  ["wallets", "Wallets"],
  ["logs", "Gateway logs"],
  ["audit", "Audit log"],
] as const satisfies readonly (readonly [AdminTab, MessageKey])[];

function AdminConsole() {
  useLocale();
  const [tab, setTab] = useState<AdminTab>("channels");
  const admin = useAdmin();
  const shared = {
    token: admin.token,
    setError: admin.setError,
    setNotice: admin.setNotice,
    reload: admin.reload,
  };

  return (
    <AppShell active="admin" settingsAvailable={false} mainClassName="p-6">
      <div className="mb-4 flex items-center justify-between">
        <h1>{t("Admin console")}</h1>
        {admin.token && (
          <Button variant="outline" onClick={() => void admin.logout()}>
            {t("Sign out")}
          </Button>
        )}
      </div>

      {admin.error && (
        <Alert variant="destructive" className="mb-4">
          <AlertDescription>{admin.error}</AlertDescription>
        </Alert>
      )}
      {admin.notice && (
        <Alert className="mb-4">
          <AlertDescription>{admin.notice}</AlertDescription>
        </Alert>
      )}

      {!admin.token ? (
        <AuthForm
          setupRequired={admin.setupRequired}
          onSetup={admin.setup}
          onLogin={admin.login}
        />
      ) : (
        <div>
          <div className="mb-4 flex flex-wrap gap-2">
            {adminTabs.map(([id, label]) => (
              <Button
                key={id}
                variant={tab === id ? "default" : "outline"}
                onClick={() => setTab(id)}
              >
                {t(label)}
              </Button>
            ))}
          </div>

          {tab === "channels" && (
            <ChannelsTab
              {...shared}
              channels={admin.channels}
              channelKeys={admin.channelKeys}
            />
          )}
          {tab === "pricing" && (
            <PricingTab {...shared} prices={admin.prices} />
          )}
          {tab === "tokens" && <TokensTab {...shared} tokens={admin.tokens} />}
          {tab === "wallets" && <WalletsTab {...shared} />}
          {tab === "logs" && (
            <GatewayLogsTab {...shared} obsLogs={admin.obsLogs} />
          )}
          {tab === "audit" && (
            <AuditTab
              audits={admin.audits}
              actionFilter={admin.auditActionFilter}
              onActionFilterChange={admin.setAuditActionFilter}
            />
          )}
        </div>
      )}
    </AppShell>
  );
}

const AdminRouteComponent =
  typeof __TOKENHUB_EDITION__ === "undefined" ||
  __TOKENHUB_EDITION__ === "server"
    ? AdminConsole
    : () => null;

export const Route = createFileRoute("/admin")({
  component: AdminRouteComponent,
});
