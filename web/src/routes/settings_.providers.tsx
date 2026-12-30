import { useState } from "react";
import { ChevronRight, Plus, Waypoints } from "lucide-react";
import { createFileRoute } from "@tanstack/react-router";
import { t, useLocale } from "@/lib/i18n";
import { AppShell } from "@/components/app-shell";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Picker, ServiceMark } from "./-providers/picker";
import {
  ProviderEditor,
  ProviderEditorEmpty,
} from "./-providers/provider-editor";
import { useProviderCatalog, type Service } from "./-providers/use-providers";
import "./settings_.providers.css";

type Selection =
  | { mode: "edit"; id: string }
  | { mode: "create"; service: Service }
  | null;

function createBlankService(): Service {
  return {
    id: crypto.randomUUID(),
    name: "",
    kind: "custom",
    address: "",
    accounts: [],
    active: "",
    header: "Authorization",
    template: "Bearer {}",
    logging: true,
    proxy_enabled: true,
  };
}

function ProviderSettings() {
  useLocale();
  const {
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
  } = useProviderCatalog();

  const [search, setSearch] = useState("");
  const [selected, setSelected] = useState<Selection>(null);
  const [editorDirty, setEditorDirty] = useState(false);

  const services = catalog?.services || [];
  const activeId = catalog?.active || "";
  const current = services.find((service) => service.id === activeId);
  const currentAccount = current?.accounts.find(
    (account) => account.id === current.active,
  );
  const visible = services.filter((service) =>
    `${service.name} ${service.address} ${service.accounts.map((account) => account.name).join(" ")}`
      .toLowerCase()
      .includes(search.toLowerCase()),
  );

  const editingService =
    selected?.mode === "create"
      ? selected.service
      : selected?.mode === "edit"
        ? services.find((service) => service.id === selected.id) || null
        : null;

  function confirmDiscard() {
    return !editorDirty || confirm(t("Discard unsaved changes?"));
  }

  function openService(service: Service) {
    if (!confirmDiscard()) return;
    setSelected({ mode: "edit", id: service.id });
    setEditorDirty(false);
  }

  function createService() {
    if (busy || !confirmDiscard()) return;
    setSelected({ mode: "create", service: createBlankService() });
    setEditorDirty(true);
  }

  function closeEditor() {
    if (busy || !confirmDiscard()) return;
    setSelected(null);
    setEditorDirty(false);
  }

  async function handleSave(
    next: Service,
    options: { isNew: boolean; activate: boolean },
  ) {
    const err = await saveService(next, options);
    if (!err) {
      setSelected({ mode: "edit", id: next.id });
      setEditorDirty(false);
    }
    return err;
  }

  async function handleDelete(id: string, name: string) {
    const err = await deleteService(id, name);
    if (!err) {
      setSelected(null);
      setEditorDirty(false);
    }
    return err;
  }

  return (
    <AppShell
      active="providers"
      brandTo="/settings/providers"
      shellClassName="provider-settings"
      mainClassName="pa-main"
      topbar={
        <>
          {catalog && (
            <span className={`status ${catalog.status.state}`}>
              <i />
              {catalog.status.state === "running"
                ? t("Running")
                : catalog.status.state === "error"
                  ? t("Failed to start")
                  : t("Stopped")}
            </span>
          )}
          <div className="pa-header-actions">
            <Button
              variant="ghost"
              size="sm"
              disabled={busy || editorDirty}
              onClick={() => void reload()}
            >
              {t("Reload")}
            </Button>
            {catalog?.status.pending && (
              <Button
                size="sm"
                disabled={busy || editorDirty}
                onClick={() => void restart()}
              >
                {t("Restart and apply")}
              </Button>
            )}
          </div>
        </>
      }
    >
      {error && !editingService && (
        <p className="pa-error" role="alert">
          {error}
        </p>
      )}
      {catalog?.status.pending && (
        <p className="pa-error" role="status">
          {t(
            'Other configuration changes are pending. Click "Restart and apply" before editing providers or switching accounts.',
          )}
        </p>
      )}
      {!catalog ? (
        <div className="empty">
          {error
            ? t("Could not load providers. Please reload.")
            : t("Loading providers…")}
        </div>
      ) : (
        <>
          <div className="heading">
            <div>
              <h1>{t("Provider")}</h1>
              <p className="intro">
                {t(
                  "Manage service URLs and accounts, and switch between accounts.",
                )}
              </p>
            </div>
            <Button
              size="sm"
              disabled={busy || catalog.status.pending}
              onClick={createService}
            >
              <Plus />
              {t("Add provider")}
            </Button>
          </div>
          <div className="pa-current">
            <div className="pa-current-title">
              <span className="pa-dot" />
              <span>{t("In use")}</span>
            </div>
            <div className="pa-switch">
              <span>{t("Provider")}</span>
              <Picker
                label={t("Switch provider")}
                disabled={busy || editorDirty || catalog.status.pending}
                placeholder={t("No service provider selected")}
                value={activeId}
                options={services.map((service) => ({
                  value: service.id,
                  label: service.name,
                }))}
                onChange={(id) => void switchService(id)}
              />
              <span>{t("Account")}</span>
              <Picker
                label={t("Switch account")}
                disabled={busy || editorDirty || catalog.status.pending}
                value={current?.active || ""}
                options={
                  current?.accounts.map((account) => ({
                    value: account.id,
                    label: account.name,
                  })) || []
                }
                onChange={(id) => void switchAccount(id)}
              />
            </div>
          </div>
          <p className="pa-switch-help">
            {t("Each provider remembers the last account you used.")}
          </p>
          <div className="pa-workspace">
            <div className="pa-list">
              <div className="pa-list-heading">
                <h2>
                  {t("Configured providers")}
                  <span>{services.length}</span>
                </h2>
                <Input
                  className="pa-search"
                  aria-label={t("Search providers")}
                  placeholder={t("Search name, URL, or account")}
                  value={search}
                  onChange={(event) => setSearch(event.target.value)}
                />
              </div>
              <div className="pa-services">
                {visible.map((service) => (
                  <button
                    className={`pa-service-row${editingService?.id === service.id ? " selected" : ""}`}
                    aria-pressed={editingService?.id === service.id}
                    key={service.id}
                    onClick={() => openService(service)}
                    aria-label={t("Edit {0}", [service.name])}
                    disabled={busy || catalog.status.pending}
                  >
                    <ServiceMark kind={service.kind} />
                    <span className="pa-service-info">
                      <strong>
                        {service.name}
                        {service.id === activeId && (
                          <span className="pa-using">{t("In use")}</span>
                        )}
                      </strong>
                      <small>{service.address}</small>
                    </span>
                    <span className="pa-account-summary">
                      <span>
                        {service.accounts.find(
                          (account) => account.id === service.active,
                        )?.name || t("No key required")}
                      </span>
                      <small>
                        {service.accounts.length
                          ? t("{0} accounts", [service.accounts.length])
                          : t("No accounts")}
                      </small>
                    </span>
                    <ChevronRight size={16} />
                  </button>
                ))}
                {!visible.length && (
                  <div className="pa-empty">
                    <Waypoints size={24} />
                    <strong>
                      {services.length
                        ? t("No providers found")
                        : t("Add your first provider")}
                    </strong>
                    <p>
                      {services.length
                        ? t("Try another name, URL, or account.")
                        : t(
                            "Enter a service name, URL, and API key to get started.",
                          )}
                    </p>
                    <Button
                      size="sm"
                      variant="outline"
                      onClick={() =>
                        services.length ? setSearch("") : createService()
                      }
                    >
                      {services.length ? t("Clear search") : t("Add provider")}
                    </Button>
                  </div>
                )}
              </div>
              <p className="pa-list-help">
                {t("Select a provider to edit its URL or manage accounts.")}
              </p>
            </div>
            {editingService ? (
              <ProviderEditor
                key={`${selected?.mode === "create" ? "new" : "edit"}:${editingService.id}:${editingService.active}`}
                service={editingService}
                adding={selected?.mode === "create"}
                busy={busy}
                onSave={handleSave}
                onDelete={handleDelete}
                onClose={closeEditor}
                onDirtyChange={setEditorDirty}
              />
            ) : (
              <ProviderEditorEmpty />
            )}
          </div>
          <div className="pa-notice" role="status">
            {notice ||
              t("Selected: {0}{1}", [
                current?.name || t("No service provider selected"),
                currentAccount ? ` · ${currentAccount.name}` : "",
              ])}
          </div>
          <p className="pa-local-note">
            {t(
              "Switching affects new requests only. Requests already in progress will complete.",
            )}
          </p>
        </>
      )}
    </AppShell>
  );
}

export const Route = createFileRoute("/settings_/providers")({
  component: ProviderSettings,
});
