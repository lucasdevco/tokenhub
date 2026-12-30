import { useState, type FormEvent } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";

export function AuthForm({
  setupRequired,
  onSetup,
  onLogin,
}: {
  setupRequired: boolean;
  onSetup: (username: string, password: string) => Promise<boolean>;
  onLogin: (username: string, password: string) => Promise<boolean>;
}) {
  useLocale();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const ok = setupRequired
      ? await onSetup(username, password)
      : await onLogin(username, password);
    if (ok) setPassword("");
  }

  return (
    <form
      onSubmit={(e) => void handleSubmit(e)}
      className="flex max-w-sm flex-col gap-3"
    >
      {setupRequired && (
        <div>
          <h2>{t("Create initial administrator")}</h2>
          <p>
            {t(
              "No administrator account exists yet. Create one to finish setup.",
            )}
          </p>
        </div>
      )}
      <Input
        aria-label={t("Username")}
        placeholder={t("Username")}
        value={username}
        onChange={(e) => setUsername(e.target.value)}
      />
      <Input
        type="password"
        aria-label={t("Password")}
        placeholder={t("Password")}
        value={password}
        onChange={(e) => setPassword(e.target.value)}
      />
      <Button type="submit">
        {setupRequired ? t("Create admin account") : t("Sign in")}
      </Button>
    </form>
  );
}
