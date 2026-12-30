import { useState } from "react";
import { useBlocker } from "@tanstack/react-router";
import {
  ChevronDown,
  Eye,
  EyeOff,
  KeyRound,
  Plus,
  Trash2,
  Waypoints,
  X,
} from "lucide-react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Field, Toggle } from "@/components/form-controls";
import type { Account, Service } from "./use-providers";

type ProviderEditorProps = {
  service: Service;
  adding: boolean;
  busy: boolean;
  onSave: (
    service: Service,
    options: { isNew: boolean; activate: boolean },
  ) => Promise<string | null>;
  onDelete: (id: string, name: string) => Promise<string | null>;
  onClose: () => void;
  onDirtyChange: (dirty: boolean) => void;
};

export function ProviderEditorEmpty() {
  useLocale();
  return (
    <section className="pa-editor" aria-labelledby="pa-editor-title">
      <div className="pa-dialog-heading">
        <h2 id="pa-editor-title">{t("Provider settings")}</h2>
      </div>
      <p className="pa-dialog-description">
        {t("Select a provider on the left to edit its URL or manage accounts.")}
      </p>
      <div className="pa-empty">
        <Waypoints size={28} />
        <strong>{t("Select a provider")}</strong>
        <p>{t("Select a provider on the left, or add a new one.")}</p>
      </div>
    </section>
  );
}

export function ProviderEditor({
  service,
  adding,
  busy,
  onSave,
  onDelete,
  onClose,
  onDirtyChange,
}: ProviderEditorProps) {
  useLocale();
  const [draft, setDraft] = useState<Service>(() => structuredClone(service));
  const [baseline, setBaseline] = useState(() => JSON.stringify(service));
  const [initialAccountName] = useState(() => t("Personal account"));
  const [accountEditor, setAccountEditor] = useState<Account | null>(() =>
    adding
      ? {
          id: crypto.randomUUID(),
          name: initialAccountName,
          key: "",
        }
      : null,
  );
  const [showKey, setShowKey] = useState(false);
  const [error, setError] = useState("");
  const [deleting, setDeleting] = useState(false);
  const [addToCurrent, setAddToCurrent] = useState(adding);

  const dirty = JSON.stringify(draft) !== baseline || accountEditor !== null;

  useBlocker({
    enableBeforeUnload: dirty,
    shouldBlockFn: () => dirty && !confirm(t("Discard unsaved changes?")),
  });

  function updateDraft(next: Service, nextAccount = accountEditor) {
    setDraft(next);
    setError("");
    onDirtyChange(JSON.stringify(next) !== baseline || nextAccount !== null);
  }

  function updateAccountEditor(next: Account | null) {
    setAccountEditor(next);
    setError("");
    onDirtyChange(JSON.stringify(draft) !== baseline || next !== null);
  }

  function patch(values: Partial<Service>) {
    updateDraft({ ...draft, ...values });
  }

  function applyAccount(): Service | null {
    if (!accountEditor) return draft;
    if (
      adding &&
      draft.accounts.length === 0 &&
      accountEditor.key.trim() === "" &&
      accountEditor.name === initialAccountName
    )
      return draft;
    const account = {
      ...accountEditor,
      name: accountEditor.name.trim(),
      key: accountEditor.key.trim(),
    };
    if (!account.name || !account.key) {
      setError(t("Enter an account name and API key."));
      return null;
    }
    if (
      draft.accounts.some(
        (item) => item.id !== account.id && item.name === account.name,
      )
    ) {
      setError(t("This account name already exists. Choose another name."));
      return null;
    }
    const exists = draft.accounts.some((item) => item.id === account.id);
    return {
      ...draft,
      accounts: exists
        ? draft.accounts.map((item) =>
            item.id === account.id ? account : item,
          )
        : [...draft.accounts, account],
      active: draft.active || account.id,
    };
  }

  async function handleSubmit() {
    const next = applyAccount();
    if (!next) return;
    if (!next.name.trim() || !next.address.trim()) {
      setError(t("Enter a provider name and service URL."));
      return;
    }
    try {
      const url = new URL(next.address);
      if (!["http:", "https:"].includes(url.protocol)) throw Error();
    } catch {
      setError(t("Enter a complete URL starting with https:// or http://."));
      return;
    }
    next.name = next.name.trim();
    next.address = next.address.trim();
    const err = await onSave(next, {
      isNew: adding,
      activate: adding && addToCurrent,
    });
    if (err) {
      setError(err);
      return;
    }
    setDraft(next);
    setBaseline(JSON.stringify(next));
    setAccountEditor(null);
    setShowKey(false);
    setError("");
    onDirtyChange(false);
  }

  async function handleDelete() {
    const err = await onDelete(draft.id, draft.name);
    if (err) {
      setError(err);
      return;
    }
    onDirtyChange(false);
  }

  return (
    <section className="pa-editor" aria-labelledby="pa-editor-title">
      <div className="pa-dialog-heading">
        <h2 id="pa-editor-title">
          {adding ? t("Add provider") : draft.name || t("Provider settings")}
        </h2>
        <Button
          variant="ghost"
          size="icon"
          aria-label={t("Close editor")}
          onClick={onClose}
        >
          <X />
        </Button>
      </div>
      <p className="pa-dialog-description">
        {adding
          ? t("Enter a name, URL, and API key for your custom service.")
          : t("Manage this provider's URL and accounts.")}
      </p>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          void handleSubmit();
        }}
      >
        <fieldset disabled={busy} className="pa-dialog-fields">
          <div className="pa-dialog-body">
            <Field label={t("Name")}>
              <Input
                autoFocus={adding}
                value={draft.name}
                placeholder={t("e.g. OpenRouter")}
                onChange={(event) => patch({ name: event.target.value })}
              />
            </Field>
            <Field label={t("Service URL")}>
              <Input
                value={draft.address}
                placeholder="https://api.example.com"
                onChange={(event) => patch({ address: event.target.value })}
              />
            </Field>
            <div className="pa-section-title">
              <h2>
                {t("Account")}
                <span>{draft.accounts.length}</span>
              </h2>
              {!accountEditor && (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => {
                    updateAccountEditor({
                      id: crypto.randomUUID(),
                      name: "",
                      key: "",
                    });
                    setShowKey(false);
                  }}
                >
                  <Plus />
                  {t("Add account")}
                </Button>
              )}
            </div>
            <div className="pa-accounts">
              {draft.accounts.map((account) => (
                <div className="pa-account-row" key={account.id}>
                  <KeyRound size={16} />
                  <div>
                    <strong>{account.name}</strong>
                    <small>{t("API key configured")}</small>
                  </div>
                  <label className="pa-account-radio">
                    <input
                      type="radio"
                      name="active-account"
                      checked={draft.active === account.id}
                      onChange={() => patch({ active: account.id })}
                    />
                    <span>
                      {draft.active === account.id
                        ? t("Current account")
                        : t("Use this account")}
                    </span>
                  </label>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    disabled={!!accountEditor}
                    onClick={() => {
                      updateAccountEditor({ ...account });
                      setShowKey(false);
                    }}
                  >
                    {t("Edit")}
                  </Button>
                </div>
              ))}
              {!draft.accounts.length && !accountEditor && (
                <p className="pa-no-accounts">
                  {t("No accounts yet. Local services can work without a key.")}
                </p>
              )}
            </div>
            {accountEditor && (
              <div className="pa-account-form">
                <h3>
                  {draft.accounts.some(
                    (account) => account.id === accountEditor.id,
                  )
                    ? t("Edit account")
                    : t("New account")}
                </h3>
                <Field label={t("Account name")}>
                  <Input
                    autoFocus={!adding}
                    value={accountEditor.name}
                    placeholder={t("e.g. Personal, Work")}
                    onChange={(event) =>
                      updateAccountEditor({
                        ...accountEditor,
                        name: event.target.value,
                      })
                    }
                  />
                </Field>
                <Field label="API Key" inputId="pa-api-key">
                  <div className="pa-secret">
                    <Input
                      id="pa-api-key"
                      type={showKey ? "text" : "password"}
                      autoComplete="off"
                      spellCheck={false}
                      value={accountEditor.key}
                      placeholder={t("Paste your API key")}
                      onChange={(event) =>
                        updateAccountEditor({
                          ...accountEditor,
                          key: event.target.value,
                        })
                      }
                    />
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      aria-label={
                        showKey ? t("Hide API key") : t("Show API key")
                      }
                      aria-pressed={showKey}
                      onClick={() => setShowKey(!showKey)}
                    >
                      {showKey ? <EyeOff /> : <Eye />}
                    </Button>
                  </div>
                </Field>
                <div className="pa-account-form-actions">
                  {draft.accounts.some(
                    (account) => account.id === accountEditor.id,
                  ) && (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="danger"
                      onClick={() => {
                        if (
                          !confirm(
                            t(
                              'Delete account "{0}"? This takes effect after saving the provider.',
                              [accountEditor.name],
                            ),
                          )
                        )
                          return;
                        const accounts = draft.accounts.filter(
                          (account) => account.id !== accountEditor.id,
                        );
                        updateDraft(
                          {
                            ...draft,
                            accounts,
                            active:
                              draft.active === accountEditor.id
                                ? accounts[0]?.id || ""
                                : draft.active,
                          },
                          null,
                        );
                        setAccountEditor(null);
                      }}
                    >
                      <Trash2 />
                      {t("Delete account")}
                    </Button>
                  )}
                  <span />
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => updateAccountEditor(null)}
                  >
                    {t("Cancel")}
                  </Button>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => {
                      const next = applyAccount();
                      if (next) {
                        updateDraft(next, null);
                        setAccountEditor(null);
                      }
                    }}
                  >
                    {t("Done")}
                  </Button>
                </div>
              </div>
            )}
            <details className="pa-advanced">
              <summary>
                {t("Advanced settings")}
                <ChevronDown size={14} />
              </summary>
              <Field label={t("Authorization header")}>
                <Input
                  value={draft.header}
                  onChange={(event) => patch({ header: event.target.value })}
                />
              </Field>
              <Field label={t("Key format")}>
                <Input
                  value={draft.template}
                  onChange={(event) => patch({ template: event.target.value })}
                />
              </Field>
              <Field
                label={t("Upstream proxy")}
                help={t(
                  "When enabled, use the upstream proxy in General settings. Otherwise, connect directly to the provider.",
                )}
              >
                <Toggle
                  label={t("Enable upstream proxy")}
                  value={draft.proxy_enabled}
                  onChange={(value) => patch({ proxy_enabled: value })}
                />
              </Field>
              <Field label={t("Request logs")}>
                <Toggle
                  label={t("Record requests for this provider")}
                  value={draft.logging}
                  onChange={(value) => patch({ logging: value })}
                />
              </Field>
            </details>
            {adding && (
              <label className="pa-use-after">
                <input
                  type="checkbox"
                  checked={addToCurrent}
                  onChange={(event) => setAddToCurrent(event.target.checked)}
                />
                {t("Use this provider after adding")}
              </label>
            )}
            {error && (
              <p className="pa-error" role="alert">
                {error}
              </p>
            )}
            {deleting && (
              <div className="pa-delete-confirm" role="alert">
                <p>{t("Delete {0} and all its accounts?", [draft.name])}</p>
                <div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => setDeleting(false)}
                  >
                    {t("Cancel")}
                  </Button>
                  <Button
                    type="button"
                    variant="destructive"
                    size="sm"
                    onClick={() => void handleDelete()}
                  >
                    {t("Confirm deletion")}
                  </Button>
                </div>
              </div>
            )}
          </div>
          <div className="pa-dialog-footer">
            {!adding && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="danger"
                onClick={() => setDeleting(true)}
              >
                <Trash2 />
                {t("Delete provider")}
              </Button>
            )}
            <span />
            <Button type="button" variant="outline" size="sm" onClick={onClose}>
              {t("Cancel")}
            </Button>
            <Button type="submit" size="sm">
              {busy ? t("Saving…") : adding ? t("Add provider") : t("Saved")}
            </Button>
          </div>
        </fieldset>
      </form>
    </section>
  );
}
