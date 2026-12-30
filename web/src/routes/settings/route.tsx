import { useEffect, useState } from "react";
import { createFileRoute, Outlet, useLocation } from "@tanstack/react-router";
import { t, useLocale, type MessageKey } from "@/lib/i18n";
import { ServiceControls } from "@/components/service-toolbar";
import { AppShell } from "@/components/app-shell";
import { Button } from "@/components/ui/button";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { settingsTab } from "@/components/sidebar";
import { SettingsLayoutContext } from "./-context";
import { useSettings } from "./-use-settings";

const labels: Record<string, MessageKey> = {
  stopped: "Stopped",
  starting: "Starting",
  running: "Running",
  stopping: "Stopping",
  error: "Failed to start",
};

function Settings() {
  const locale = useLocale();
  useEffect(() => {
    document.title = t("Settings · TokenHub");
  }, [locale]);

  const tab = useLocation({
    select: (location) => settingsTab(location.pathname),
  });
  const [copiedAddress, setCopiedAddress] = useState("");
  useEffect(() => {
    if (!copiedAddress) return;
    const timer = setTimeout(() => setCopiedAddress(""), 2000);
    return () => clearTimeout(timer);
  }, [copiedAddress]);

  const state = useSettings();
  const { config, cfg, status, dirty, locked, offline, restarting } = state;

  const providerHelp = dirty
    ? t("Save or discard your changes before switching providers.")
    : status?.pending
      ? t("Configuration pending. Restart the proxy before switching.")
      : t(
          "The selection is saved immediately. New requests use the selected provider. Requests in progress are unaffected.",
        );

  return (
    <AppShell
      active={tab}
      topbar={
        <>
          <span className={`status ${status?.state || "stopped"}`}>
            <i />
            {offline
              ? t("Management service offline")
              : restarting
                ? t("Restarting…")
                : t(labels[status?.state || "stopped"])}
          </span>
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
            providers={Object.keys(cfg?.providers || {})}
            providerLabels={Object.fromEntries(
              Object.entries(cfg?.providers || {}).map(([id, provider]) => [
                id,
                provider.name || id,
              ]),
            )}
            activeProvider={
              status?.active_provider ?? cfg?.active_provider ?? ""
            }
            locked={locked}
            switchingLocked={dirty}
            providerLocked={!config || !cfg || !status || status.pending}
            providerHelp={providerHelp}
            canRestart={status?.state === "running"}
            pending={status?.pending}
            restarting={restarting}
            onRestart={() => void state.perform(state.restart)}
            onAccountChange={(account) =>
              void state.perform(() => state.switchAccount(account))
            }
            onProviderChange={(provider) =>
              void state.perform(() => state.switchProvider(provider))
            }
          />
        </>
      }
    >
      {tab === "basic" && (
        <div className="service-bar">
          <div>
            {status?.state === "running" && status.address ? (
              <div className="endpoint">
                <span className="endpoint-label">{t("Proxy address")}</span>
                <div className="endpoint-row">
                  <code title={status.address}>{status.address}</code>
                  <Button
                    variant="outline"
                    size="sm"
                    className="copy-address"
                    disabled={locked}
                    onClick={async () => {
                      try {
                        await navigator.clipboard.writeText(status.address);
                        setCopiedAddress(status.address);
                      } catch {
                        state.setError(
                          t(
                            "Could not copy. Select the address and copy it manually.",
                          ),
                        );
                      }
                    }}
                  >
                    <span aria-live="polite">
                      {copiedAddress === status.address
                        ? t("Copied")
                        : t("Copy address")}
                    </span>
                  </Button>
                </div>
              </div>
            ) : (
              <strong>{t("Proxy is not running")}</strong>
            )}
            {status?.pending && (
              <p>{t("Configuration saved. Restart to apply changes.")}</p>
            )}
          </div>
          <div className="buttons">
            <Button
              variant="outline"
              size="sm"
              disabled={locked || status?.state === "running"}
              onClick={() => void state.perform(state.startService)}
            >
              {t("Start")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={locked || status?.state !== "running"}
              onClick={() => void state.perform(state.stopService)}
            >
              {t("Stop")}
            </Button>
          </div>
        </div>
      )}
      {offline && (
        <Alert variant="destructive" className="message error" role="alert">
          <AlertDescription>
            {t(
              "Cannot connect to TokenHub. Reopen the app from the menu bar, then refresh this page.",
            )}
          </AlertDescription>
        </Alert>
      )}
      {(state.error || status?.error) && (
        <Alert variant="destructive" className="message error" role="alert">
          <AlertDescription>{state.error || status?.error}</AlertDescription>
        </Alert>
      )}
      {state.notice && (
        <Alert variant="default" className="message success" role="status">
          <AlertDescription>{state.notice}</AlertDescription>
        </Alert>
      )}
      {!config ? (
        <div className="empty">
          {state.error
            ? t("Could not load configuration.")
            : t("Loading configuration…")}
          {state.error && (
            <Button
              variant="outline"
              size="sm"
              onClick={() => location.reload()}
            >
              {t("Reload")}
            </Button>
          )}
        </div>
      ) : (
        <>
          {tab !== "toml" && !cfg && (
            <div className="message error">
              {t("Could not parse TOML.")}
              <Button
                variant="outline"
                size="sm"
                onClick={() => state.choose("toml")}
              >
                {t("Open full TOML")}
              </Button>
            </div>
          )}
          <SettingsLayoutContext.Provider
            value={{
              cfg,
              draft: state.draft,
              setDraft: state.setDraft,
              tomlError: state.tomlError,
              prefs: state.prefs,
              setPrefs: state.setPrefs,
              filename: config.filename,
              locked,
              loginSupported: state.loginSupported,
              finderSupported: state.finderSupported,
              edit: state.edit,
              setError: state.setError,
              setNotice: state.setNotice,
              onOpenToml: () => state.choose("toml"),
              perform: state.perform,
            }}
          >
            <Outlet />
          </SettingsLayoutContext.Provider>
          <footer className="savebar">
            <span>
              {dirty
                ? t("Unsaved changes")
                : status?.pending
                  ? t("Saved, restart required")
                  : t("Configuration saved")}
            </span>
            <div className="buttons">
              <Button
                variant="outline"
                size="sm"
                disabled={locked}
                onClick={() => {
                  if (
                    dirty &&
                    !confirm(
                      t("Reloading will discard the current draft. Continue?"),
                    )
                  )
                    return;
                  void state.perform(state.reload);
                }}
              >
                {t("Reload")}
              </Button>
              <Button
                size="sm"
                className="primary"
                disabled={locked || !dirty || !!state.tomlError}
                onClick={() => void state.perform(state.save)}
              >
                {t("Save configuration")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                disabled={
                  locked ||
                  dirty ||
                  !status?.pending ||
                  status?.state !== "running"
                }
                onClick={() => void state.perform(state.restart)}
              >
                {restarting ? t("Restarting…") : t("Restart and apply")}
              </Button>
            </div>
          </footer>
        </>
      )}
    </AppShell>
  );
}

export const Route = createFileRoute("/settings")({
  component: Settings,
});
