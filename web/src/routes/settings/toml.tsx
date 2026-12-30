import { createFileRoute } from "@tanstack/react-router";
import { t, useLocale } from "@/lib/i18n";
import { request as api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { useSettingsLayout } from "./-context";

function TomlSettings() {
  useLocale();
  const { draft, setDraft, tomlError, locked, setNotice, perform } =
    useSettingsLayout();
  return (
    <section>
      <h1>{t("Full TOML")}</h1>
      <p className="intro">
        {t(
          "Shares the same draft as the form. Form edits preserve unknown fields.",
        )}
      </p>
      <Textarea
        className="toml-editor"
        aria-label={t("Full TOML configuration")}
        spellCheck={false}
        value={draft}
        onChange={(e) => {
          setDraft(e.target.value);
          setNotice("");
        }}
      />
      {tomlError && (
        <Alert variant="destructive" className="message error" role="alert">
          <AlertDescription>{tomlError}</AlertDescription>
        </Alert>
      )}
      <Button
        variant="outline"
        size="sm"
        disabled={locked}
        onClick={() =>
          perform(async () => {
            await api("/api/config/validate", { toml: draft });
            setNotice(t("Configuration is valid."));
          })
        }
      >
        {t("Validate configuration")}
      </Button>
    </section>
  );
}

export const Route = createFileRoute("/settings/toml")({
  component: TomlSettings,
});
