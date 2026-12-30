import { useEffect, useState } from "react";
import { t, useLocale } from "@/lib/i18n";
import { request, setSession } from "@/lib/api";

export type Account = { id: string; name: string; key: string };

export type Service = {
  id: string;
  name: string;
  address: string;
  kind: string;
  accounts: Account[];
  active: string;
  header: string;
  template: string;
  logging: boolean;
  proxy_enabled: boolean;
};

export type Catalog = {
  services: Service[];
  active: string;
  version: string;
  status: { state: string; pending: boolean; address: string; error?: string };
};

export function useProviderCatalog() {
  const locale = useLocale();
  useEffect(() => {
    document.title = t("Providers · TokenHub");
  }, [locale]);

  const [catalog, setCatalog] = useState<Catalog>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");

  useEffect(() => {
    let cancelled = false;
    async function initialize() {
      try {
        setSession((await request<{ token: string }>("/api/session")).token);
        const result = await request<Catalog>("/api/providers");
        if (!cancelled) setCatalog(result);
      } catch (value) {
        if (!cancelled)
          setError(value instanceof Error ? value.message : String(value));
      }
    }
    void initialize();
    const timer = setInterval(() => {
      request<Catalog["status"]>("/api/status")
        .then((status) => {
          if (!cancelled)
            setCatalog((prev) => (prev ? { ...prev, status } : prev));
        })
        .catch(() => {});
    }, 3000);
    return () => {
      cancelled = true;
      clearInterval(timer);
    };
  }, []);

  async function mutate(
    body: Record<string, unknown>,
    message: string,
    surfaceError: boolean,
  ): Promise<string | null> {
    if (!catalog || busy) return null;
    setBusy(true);
    setError("");
    setNotice("");
    try {
      const result = await request<Catalog>("/api/providers", {
        ...body,
        version: catalog.version,
      });
      setCatalog(result);
      setNotice(message);
      return null;
    } catch (value) {
      const err = value instanceof Error ? value.message : String(value);
      if (surfaceError) setError(err);
      return err;
    } finally {
      setBusy(false);
    }
  }

  async function reload() {
    setBusy(true);
    setError("");
    try {
      setSession((await request<{ token: string }>("/api/session")).token);
      setCatalog(await request<Catalog>("/api/providers"));
    } catch (value) {
      setError(value instanceof Error ? value.message : String(value));
    } finally {
      setBusy(false);
    }
  }

  async function restart() {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      await request("/api/service/restart", {});
      setCatalog(await request<Catalog>("/api/providers"));
      setNotice(t("Service restarted. Saved configuration applied."));
    } catch (value) {
      setError(value instanceof Error ? value.message : String(value));
    } finally {
      setBusy(false);
    }
  }

  async function switchService(id: string) {
    const service = catalog?.services.find((item) => item.id === id);
    if (!service) return;
    await mutate(
      { action: "select", provider: id },
      t("Switched to {0}.", [service.name]),
      true,
    );
  }

  async function switchAccount(id: string) {
    const current = catalog?.services.find(
      (service) => service.id === catalog.active,
    );
    if (!current) return;
    await mutate(
      { action: "account", provider: current.id, account: id },
      t("Switched to {0}. New requests use it immediately.", [
        current.accounts.find((account) => account.id === id)?.name || "",
      ]),
      true,
    );
  }

  async function saveService(
    service: Service,
    options: { isNew: boolean; activate: boolean },
  ): Promise<string | null> {
    return mutate(
      {
        action: "save",
        service,
        new: options.isNew,
        activate: options.activate,
      },
      t("{0} {1}. New requests will use the saved settings.", [
        options.isNew ? t("Added") : t("Saved"),
        service.name,
      ]),
      false,
    );
  }

  async function deleteService(
    id: string,
    name: string,
  ): Promise<string | null> {
    return mutate(
      { action: "delete", provider: id },
      t("Deleted {0}.", [name]),
      false,
    );
  }

  return {
    catalog,
    busy,
    error,
    notice,
    reload,
    restart,
    switchService,
    switchAccount,
    saveService,
    deleteService,
  };
}
