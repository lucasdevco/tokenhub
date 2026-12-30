import { useEffect, useState, type FormEvent } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { adminFetch, type AdminTabContext, type WalletView } from "./api";

export function WalletsTab({
  token,
  setError,
  setNotice,
  reload,
}: AdminTabContext) {
  useLocale();
  const [walletTenant, setWalletTenant] = useState("default");
  const [wallet, setWallet] = useState<WalletView | null>(null);
  const [deltaUnits, setDeltaUnits] = useState("1000000000");
  const [adjustReason, setAdjustReason] = useState("");
  const [needReauth, setNeedReauth] = useState(false);
  const [reauthPassword, setReauthPassword] = useState("");

  async function loadWallet(tenant: string) {
    setError("");
    const res = await adminFetch(
      `/api/admin/wallets/${encodeURIComponent(tenant.trim() || "default")}`,
      token,
    );
    if (!res.ok) {
      setError(t("Could not load wallet."));
      return;
    }
    setWallet(await res.json());
  }

  useEffect(() => {
    let cancelled = false;
    async function loadInitial() {
      const res = await adminFetch("/api/admin/wallets/default", token);
      if (cancelled) return;
      if (!res.ok) {
        setError(t("Could not load wallet."));
        return;
      }
      setWallet(await res.json());
    }
    void loadInitial();
    return () => {
      cancelled = true;
    };
  }, [token, setError]);

  async function handleAdjustWallet(e: FormEvent) {
    e.preventDefault();
    setError("");
    setNotice("");
    const res = await adminFetch(
      `/api/admin/wallets/${encodeURIComponent(walletTenant.trim() || "default")}/adjust`,
      token,
      {
        body: {
          delta_units: Number(deltaUnits),
          reason: adjustReason.trim(),
        },
      },
    );
    if (res.status === 428) {
      setNeedReauth(true);
      setError(t("Please confirm your password to adjust wallet balance."));
      return;
    }
    if (!res.ok) {
      setError(t("Could not adjust wallet."));
      return;
    }
    setWallet(await res.json());
    setAdjustReason("");
    setNotice(t("Wallet balance updated."));
    await reload();
  }

  async function handleConfirmReauth(e: FormEvent) {
    e.preventDefault();
    setError("");
    const res = await adminFetch("/api/auth/reauth", token, {
      body: { password: reauthPassword },
    });
    if (!res.ok) {
      setError(t("Re-authentication failed."));
      return;
    }
    setNeedReauth(false);
    setReauthPassword("");
    setNotice(t("Re-authentication confirmed. You can retry the action."));
  }

  return (
    <div>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          void loadWallet(walletTenant);
        }}
        className="mb-4 flex gap-2"
      >
        <Input
          aria-label={t("Tenant")}
          placeholder={t("Tenant")}
          value={walletTenant}
          onChange={(e) => setWalletTenant(e.target.value)}
        />
        <Button type="submit" variant="outline">
          {t("Load wallet")}
        </Button>
      </form>
      {wallet && (
        <p className="mb-4">
          {t("Balance units")}: <strong>{wallet.balance_units}</strong> ·{" "}
          {t("Reserved units")}: <strong>{wallet.reserved_units}</strong>
        </p>
      )}
      <form
        onSubmit={(e) => void handleAdjustWallet(e)}
        className="mb-4 flex flex-wrap gap-2"
      >
        <Input
          aria-label={t("Delta units")}
          placeholder={t("Delta units")}
          value={deltaUnits}
          onChange={(e) => setDeltaUnits(e.target.value)}
        />
        <Input
          aria-label={t("Reason")}
          placeholder={t("Reason")}
          value={adjustReason}
          onChange={(e) => setAdjustReason(e.target.value)}
        />
        <Button type="submit">{t("Adjust balance")}</Button>
      </form>
      {needReauth && (
        <form
          onSubmit={(e) => void handleConfirmReauth(e)}
          className="mb-4 flex gap-2"
        >
          <Input
            type="password"
            aria-label={t("Confirm password")}
            placeholder={t("Confirm password")}
            value={reauthPassword}
            onChange={(e) => setReauthPassword(e.target.value)}
          />
          <Button type="submit">{t("Confirm")}</Button>
        </form>
      )}
    </div>
  );
}
