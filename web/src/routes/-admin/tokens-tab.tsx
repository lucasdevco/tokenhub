import { useState, type FormEvent } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Badge } from "@/components/ui/badge";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { adminFetch, type AdminTabContext, type TokenRow } from "./api";

export function TokensTab({
  token,
  tokens,
  setError,
  setNotice,
  reload,
}: AdminTabContext & { tokens: TokenRow[] }) {
  useLocale();
  const [tokTenant, setTokTenant] = useState("default");
  const [tokName, setTokName] = useState("");
  const [createdSecret, setCreatedSecret] = useState("");

  async function handleCreateToken(e: FormEvent) {
    e.preventDefault();
    setError("");
    setNotice("");
    setCreatedSecret("");
    const res = await adminFetch("/api/admin/tokens", token, {
      body: {
        tenant_id: tokTenant.trim() || "default",
        name: tokName.trim(),
      },
    });
    if (!res.ok) {
      setError(t("Could not create API token."));
      return;
    }
    const data = await res.json();
    if (typeof data.plaintext === "string") {
      setCreatedSecret(data.plaintext);
    }
    setTokName("");
    await reload();
  }

  async function handleRevokeToken(id: string) {
    setError("");
    const res = await adminFetch(
      `/api/admin/tokens/${encodeURIComponent(id)}`,
      token,
      { method: "DELETE" },
    );
    if (!res.ok) {
      setError(t("Could not revoke API token."));
      return;
    }
    await reload();
  }

  return (
    <div>
      <form
        onSubmit={(e) => void handleCreateToken(e)}
        className="mb-4 flex flex-wrap gap-2"
      >
        <Input
          aria-label={t("Tenant")}
          placeholder={t("Tenant")}
          value={tokTenant}
          onChange={(e) => setTokTenant(e.target.value)}
        />
        <Input
          aria-label={t("Token name")}
          placeholder={t("Token name")}
          value={tokName}
          onChange={(e) => setTokName(e.target.value)}
        />
        <Button type="submit">{t("Create token")}</Button>
      </form>
      {createdSecret && (
        <Alert className="mb-4">
          <AlertDescription>
            {t("Copy this token now. It will not be shown again:")}{" "}
            <code>{createdSecret}</code>
          </AlertDescription>
        </Alert>
      )}
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Name")}</TableHead>
            <TableHead>{t("Prefix")}</TableHead>
            <TableHead>{t("Tenant")}</TableHead>
            <TableHead>{t("Status")}</TableHead>
            <TableHead>{t("Actions")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {tokens.map((tok) => (
            <TableRow key={tok.id}>
              <TableCell>{tok.name}</TableCell>
              <TableCell>{tok.token_prefix}</TableCell>
              <TableCell>{tok.tenant_id}</TableCell>
              <TableCell>
                <Badge variant={tok.revoked_at ? "secondary" : "default"}>
                  {tok.revoked_at ? t("Revoked") : t("Active")}
                </Badge>
              </TableCell>
              <TableCell>
                {!tok.revoked_at && (
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => void handleRevokeToken(tok.id)}
                  >
                    {t("Revoke")}
                  </Button>
                )}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}
