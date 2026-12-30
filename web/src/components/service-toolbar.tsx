import { useEffect, useState } from "react";
import { KeyRound, RotateCw, Waypoints } from "lucide-react";
import { t, useLocale } from "@/lib/i18n";
import { request, restartService, setSession } from "@/lib/api";
import { readDraft } from "@/lib/config";
import { NativeSelect } from "@/components/ui/native-select";
import { Button } from "@/components/ui/button";

type ServiceControlsProps = {
  accounts: { id: string; name: string }[];
  activeAccount: string;
  providers: string[];
  providerLabels?: Record<string, string>;
  activeProvider: string;
  locked: boolean;
  switchingLocked?: boolean;
  providerLocked?: boolean;
  providerHelp: string;
  canRestart: boolean;
  pending?: boolean;
  restarting: boolean;
  onAccountChange: (account: string) => void;
  onProviderChange: (provider: string) => void;
  onRestart: () => void;
};

export function ServiceControls({
  accounts,
  activeAccount,
  providers,
  providerLabels = {},
  activeProvider,
  locked,
  switchingLocked = false,
  providerLocked = false,
  providerHelp,
  canRestart,
  pending,
  restarting,
  onAccountChange,
  onProviderChange,
  onRestart,
}: ServiceControlsProps) {
  useLocale();
  return (
    <div className="topbar-controls" aria-label={t("Runtime configuration")}>
      <label className="topbar-switch" title={providerHelp}>
        <Waypoints aria-hidden="true" />
        <span className="topbar-control-label">Provider</span>
        <NativeSelect
          aria-label={t("Current provider")}
          title={providerHelp}
          size="sm"
          value={activeProvider}
          disabled={locked || switchingLocked || providerLocked}
          onChange={(event) => onProviderChange(event.target.value)}
        >
          <option value="">{t("No provider selected")}</option>
          {activeProvider && !providers.includes(activeProvider) && (
            <option value={activeProvider}>
              {activeProvider}
              {t(" (running)")}
            </option>
          )}
          {providers.map((name) => (
            <option key={name} value={name}>
              {providerLabels[name] || name}
            </option>
          ))}
        </NativeSelect>
      </label>
      <label
        className="topbar-switch"
        title={
          switchingLocked
            ? t("Save or discard your changes before switching accounts.")
            : t("Switch accounts. New requests use the selection immediately.")
        }
      >
        <KeyRound aria-hidden="true" />
        <span className="topbar-control-label">{t("Account")}</span>
        <NativeSelect
          aria-label={t("Current account")}
          size="sm"
          value={activeAccount}
          disabled={
            locked || !accounts.length || switchingLocked || providerLocked
          }
          onChange={(event) => onAccountChange(event.target.value)}
        >
          {!accounts.length && <option value="">{t("No key required")}</option>}
          {accounts.map((account) => (
            <option key={account.id} value={account.id}>
              {account.name}
            </option>
          ))}
        </NativeSelect>
      </label>
      <Button
        variant="outline"
        size="sm"
        disabled={locked || !canRestart}
        onClick={onRestart}
        title={
          pending
            ? t("Restart and apply saved configuration")
            : t("Restart service")
        }
      >
        <RotateCw
          aria-hidden="true"
          className={restarting ? "restart-spinning" : ""}
        />
        {restarting ? t("Restarting…") : t("Restart")}
      </Button>
    </div>
  );
}

type Status = { state: string; pending: boolean; active_provider?: string };
type Config = { toml: string; version: string };

// Read-only pages have no settings draft to protect.
export default function ServiceToolbar() {
  useLocale();
  const [available, setAvailable] = useState(false);
  const [config, setConfig] = useState<Config>();
  const [status, setStatus] = useState<Status>();
  const [busy, setBusy] = useState(false);
  const [restarting, setRestarting] = useState(false);
  const [offline, setOffline] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  useEffect(() => {
    let active = true;
    let supported = false;
    async function load() {
      try {
        const capabilities = await request<{ settings: boolean }>(
          "/api/capabilities",
        );
        if (!active || !capabilities.settings) return;
        supported = true;
        setAvailable(true);
        setSession((await request<{ token: string }>("/api/session")).token);
        const [config, status] = await Promise.all([
          request<Config>("/api/config"),
          request<Status>("/api/status"),
        ]);
        if (!active) return;
        setConfig(config);
        setStatus(status);
      } catch (error) {
        if (active) setError(String(error));
      }
    }
    void load();
    const timer = setInterval(() => {
      if (!supported) return;
      request<Status>("/api/status")
        .then((status) => {
          if (active) {
            setStatus(status);
            setOffline(false);
          }
        })
        .catch(() => {
          if (active) setOffline(true);
        });
    }, 1500);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, []);

  async function perform(action: () => Promise<string>) {
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const message = await action();
      setStatus(await request<Status>("/api/status"));
      setNotice(message);
    } catch (error) {
      setError(error instanceof Error ? error.message : String(error));
    } finally {
      setBusy(false);
    }
  }
  if (!available) return null;
  const cfg = config && readDraft(config.toml).config;
  const locked =
    busy ||
    offline ||
    !status ||
    ["starting", "stopping"].includes(status.state);
  return (
    <>
      <ServiceControls
        accounts={
          cfg?.providers?.[
            status?.active_provider ?? cfg?.active_provider ?? ""
          ]?.accounts || []
        }
        activeAccount={
          cfg?.providers?.[
            status?.active_provider ?? cfg?.active_provider ?? ""
          ]?.active_account || ""
        }
        providerLabels={Object.fromEntries(
          Object.entries(cfg?.providers || {}).map(([id, provider]) => [
            id,
            provider.name || id,
          ]),
        )}
        providers={Object.keys(cfg?.providers || {})}
        activeProvider={status?.active_provider ?? cfg?.active_provider ?? ""}
        locked={locked}
        providerLocked={!config || !cfg || status?.pending}
        providerHelp={
          status?.pending
            ? t("Configuration pending. Restart the proxy before switching.")
            : t(
                "The selection is saved immediately. New requests use the selected provider.",
              )
        }
        canRestart={status?.state === "running"}
        pending={status?.pending}
        restarting={restarting}
        onAccountChange={(account) => {
          if (!config || !status?.active_provider) return;
          void perform(async () => {
            await request("/api/providers", {
              action: "account",
              provider: status.active_provider,
              account,
              version: config.version,
            });
            setConfig(await request<Config>("/api/config"));
            return t("Account switched. New requests use it immediately.");
          });
        }}
        onProviderChange={(provider) => {
          if (!config) return;
          void perform(async () => {
            setConfig(
              await request<Config>("/api/provider", {
                provider,
                version: config.version,
              }),
            );
            return provider
              ? t("Switched to {0}.", [provider])
              : t("Provider disabled. New requests will return 503.");
          });
        }}
        onRestart={() =>
          void perform(async () => {
            setRestarting(true);
            try {
              setStatus(await restartService<Status>());
            } finally {
              setRestarting(false);
            }
            return t("Service restarted with the saved configuration.");
          })
        }
      />
      {(error || notice || offline) && (
        <div
          className="topbar-feedback"
          role={error || offline ? "alert" : "status"}
        >
          {error || (offline ? t("Management service offline") : notice)}
        </div>
      )}
    </>
  );
}
