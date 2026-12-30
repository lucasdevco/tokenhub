import { useCallback, useEffect, useState } from "react";
import { t } from "@/lib/i18n";
import {
  adminFetch,
  clearAdminToken,
  readAdminToken,
  saveAdminToken,
  type AuditRow,
  type ChannelKeyRow,
  type ChannelRow,
  type ObsLogRow,
  type PriceRow,
  type TokenRow,
} from "./api";

export function useAdmin() {
  const [token, setToken] = useState<string>(readAdminToken);
  const [setupRequired, setSetupRequired] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [auditActionFilter, setAuditActionFilter] = useState("");

  const [channels, setChannels] = useState<ChannelRow[]>([]);
  const [channelKeys, setChannelKeys] = useState<ChannelKeyRow[]>([]);
  const [prices, setPrices] = useState<PriceRow[]>([]);
  const [tokens, setTokens] = useState<TokenRow[]>([]);
  const [obsLogs, setObsLogs] = useState<ObsLogRow[]>([]);
  const [audits, setAudits] = useState<AuditRow[]>([]);

  const loadData = useCallback(
    async (sessionToken: string, actionFilter = "") => {
      if (!sessionToken) return;
      const auditQuery = actionFilter
        ? `/api/admin/audit?limit=50&action=${encodeURIComponent(actionFilter)}`
        : "/api/admin/audit?limit=50";
      try {
        const [chRes, prRes, tokRes, logRes, audRes] = await Promise.all([
          adminFetch("/api/admin/channels", sessionToken),
          adminFetch("/api/admin/pricing", sessionToken),
          adminFetch("/api/admin/tokens", sessionToken),
          adminFetch("/api/admin/logs?limit=50", sessionToken),
          adminFetch(auditQuery, sessionToken),
        ]);
        setError("");
        if (chRes.status === 401) {
          setToken("");
          clearAdminToken();
          return;
        }
        if (chRes.ok) {
          const d = await chRes.json();
          setChannels(Array.isArray(d.channels) ? d.channels : []);
          setChannelKeys(Array.isArray(d.keys) ? d.keys : []);
        }
        if (prRes.ok) {
          const d = await prRes.json();
          setPrices(Array.isArray(d.prices) ? d.prices : []);
        }
        if (tokRes.ok) {
          const d = await tokRes.json();
          setTokens(Array.isArray(d.tokens) ? d.tokens : []);
        }
        if (logRes.ok) {
          const d = await logRes.json();
          setObsLogs(Array.isArray(d.logs) ? d.logs : []);
        }
        if (audRes.ok) {
          const d = await audRes.json();
          setAudits(Array.isArray(d.records) ? d.records : []);
        }
      } catch {
        setError(t("Could not load admin data."));
      }
    },
    [],
  );

  useEffect(() => {
    let cancelled = false;
    async function sync() {
      if (token) {
        await loadData(token, auditActionFilter);
        return;
      }
      try {
        const res = await fetch("/api/auth/setup");
        const data = res.ok ? await res.json() : null;
        if (!cancelled && data && data.initialized === false) {
          setSetupRequired(true);
        }
      } catch {
        // Ignore network errors while checking setup status.
      }
    }
    void sync();
    return () => {
      cancelled = true;
    };
  }, [token, auditActionFilter, loadData]);

  const reload = useCallback(
    () => loadData(token, auditActionFilter),
    [token, auditActionFilter, loadData],
  );

  async function setup(username: string, password: string) {
    setError("");
    setNotice("");
    try {
      const res = await fetch("/api/auth/setup", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ username: username.trim(), password }),
      });
      const data = await res.json();
      if (!res.ok) {
        setError(data?.error ?? t("Initial setup failed."));
        return false;
      }
      const nextToken = typeof data.token === "string" ? data.token : "";
      setSetupRequired(false);
      setToken(nextToken);
      saveAdminToken(nextToken);
      return true;
    } catch {
      setError(t("Initial setup failed."));
      return false;
    }
  }

  async function login(username: string, password: string) {
    setError("");
    try {
      const res = await fetch("/api/auth/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ username, password }),
      });
      if (!res.ok) {
        setError(t("Invalid username or password."));
        return false;
      }
      const data = await res.json();
      const nextToken = typeof data.token === "string" ? data.token : "";
      setToken(nextToken);
      saveAdminToken(nextToken);
      return true;
    } catch {
      setError(t("Sign in failed."));
      return false;
    }
  }

  async function logout() {
    if (token) {
      await adminFetch("/api/auth/logout", token, { method: "POST" }).catch(
        () => {},
      );
    }
    setToken("");
    clearAdminToken();
  }

  return {
    token,
    setupRequired,
    error,
    notice,
    setError,
    setNotice,
    channels,
    channelKeys,
    prices,
    tokens,
    obsLogs,
    audits,
    auditActionFilter,
    setAuditActionFilter,
    reload,
    setup,
    login,
    logout,
  };
}
