import { useEffect, useState } from "react";
import { useBlocker, useNavigate } from "@tanstack/react-router";
import { t } from "@/lib/i18n";
import { editDraft, readDraft } from "@/lib/config";
import { request as api, restartService, setSession } from "@/lib/api";
import type { SettingsTab } from "@/components/sidebar";
import type { Preferences } from "./-context";

export type Status = {
  state: string;
  error?: string;
  pending: boolean;
  address: string;
  config_file: string;
  active_provider?: string;
};

type ConfigResponse = { toml: string; version: string; filename: string };

export function useSettings() {
  const navigate = useNavigate();
  const [config, setConfig] = useState<ConfigResponse>();
  const [draft, setDraft] = useState("");
  const [status, setStatus] = useState<Status>();
  const [prefs, setPrefs] = useState<Preferences>();
  const [loginSupported, setLoginSupported] = useState(false);
  const [finderSupported, setFinderSupported] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [busy, setBusy] = useState(false);
  const [restarting, setRestarting] = useState(false);
  const [offline, setOffline] = useState(false);

  const { config: cfg, error: tomlError } = readDraft(draft);
  const dirty = !!config && draft !== config.toml;

  useEffect(() => {
    let cancelled = false;
    async function load() {
      try {
        setSession((await api<{ token: string }>("/api/session")).token);
        const [c, s, p, capabilities] = await Promise.all([
          api<ConfigResponse>("/api/config"),
          api<Status>("/api/status"),
          api<{ preferences: Preferences; login_supported: boolean }>(
            "/api/preferences",
          ),
          api<{ finder: boolean }>("/api/capabilities"),
        ]);
        if (cancelled) return;
        setConfig(c);
        setDraft(c.toml);
        setStatus(s);
        setPrefs(p.preferences);
        setLoginSupported(p.login_supported);
        setFinderSupported(capabilities.finder);
        try {
          if (readDraft(c.toml).error)
            void navigate({ to: "/settings/toml", replace: true });
        } catch {
          void navigate({ to: "/settings/toml", replace: true });
        }
      } catch (e) {
        if (!cancelled) setError(String(e));
      }
    }
    void load();
    const timer = setInterval(() => {
      api<Status>("/api/status")
        .then((s) => {
          if (!cancelled) {
            setStatus(s);
            setOffline(false);
          }
        })
        .catch(() => {
          if (!cancelled) setOffline(true);
        });
    }, 1500);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, [navigate]);

  useBlocker({
    enableBeforeUnload: dirty,
    shouldBlockFn: ({ next }) => {
      if (
        dirty &&
        (!next.pathname.startsWith("/settings/") ||
          next.pathname === "/settings/providers")
      ) {
        return !confirm(
          t("Leaving will discard unsaved configuration changes. Continue?"),
        );
      }
      return false;
    },
  });

  function edit(path: (string | number)[], value: unknown) {
    try {
      setDraft(editDraft(draft, path, value));
      setNotice("");
    } catch {
      setError(
        t(
          "The TOML contains syntax errors. Fix them on the Full TOML page first.",
        ),
      );
    }
  }

  function choose(next: SettingsTab, replace = false) {
    void navigate({ to: `/settings/${next}`, replace });
  }

  async function perform(action: () => Promise<void>) {
    setBusy(true);
    setError("");
    setNotice("");
    try {
      await action();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  }

  async function reload() {
    const next = await api<ConfigResponse>("/api/config");
    setConfig(next);
    setDraft(next.toml);
    try {
      if (readDraft(next.toml).error) choose("toml", true);
    } catch {
      choose("toml", true);
    }
  }

  async function restart() {
    setRestarting(true);
    let next: Status;
    try {
      next = await restartService<Status>();
    } finally {
      setRestarting(false);
    }
    setStatus(next);
    setNotice(t("Service restarted with the saved configuration."));
  }

  async function save() {
    if (!config) return;
    await api("/api/config/validate", { toml: draft });
    const result = await api<{ version: string }>("/api/config", {
      toml: draft,
      version: config.version,
    });
    setConfig({ ...config, toml: draft, version: result.version });
    setStatus(await api("/api/status"));
    setNotice(
      t("Configuration saved. ") +
        (status?.state === "running"
          ? t("Restart the proxy to apply changes.")
          : t("Changes apply the next time the proxy starts.")),
    );
  }

  async function switchAccount(account: string) {
    if (!config || !status?.active_provider) return;
    const result = await api<{ status: Status }>("/api/providers", {
      action: "account",
      provider: status.active_provider,
      account,
      version: config.version,
    });
    const next = await api<ConfigResponse>("/api/config");
    setConfig(next);
    setDraft(next.toml);
    setStatus(result.status);
    setNotice(t("Account switched. New requests use it immediately."));
  }

  async function switchProvider(provider: string) {
    if (!config) return;
    const updated = await api<ConfigResponse>("/api/provider", {
      provider,
      version: config.version,
    });
    setConfig(updated);
    setDraft(updated.toml);
    setStatus(await api<Status>("/api/status"));
    setNotice(
      provider
        ? t("Switched to {0}.", [provider])
        : t("Provider disabled. New requests will return 503."),
    );
  }

  async function startService() {
    setStatus(await api("/api/service/start", {}));
  }

  async function stopService() {
    setStatus(await api("/api/service/stop", {}));
  }

  const locked =
    busy || offline || ["starting", "stopping"].includes(status?.state || "");

  return {
    config,
    cfg,
    draft,
    setDraft,
    tomlError,
    dirty,
    status,
    prefs,
    setPrefs,
    loginSupported,
    finderSupported,
    error,
    setError,
    notice,
    setNotice,
    restarting,
    offline,
    locked,
    edit,
    choose,
    perform,
    reload,
    restart,
    save,
    switchAccount,
    switchProvider,
    startService,
    stopService,
  };
}
