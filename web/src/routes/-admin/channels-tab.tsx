import { useState, type FormEvent } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  adminFetch,
  type AdminTabContext,
  type ChannelKeyRow,
  type ChannelRow,
} from "./api";

export function ChannelsTab({
  token,
  channels,
  channelKeys,
  setError,
  setNotice,
  reload,
}: AdminTabContext & {
  channels: ChannelRow[];
  channelKeys: ChannelKeyRow[];
}) {
  useLocale();
  const [chId, setChId] = useState("");
  const [chName, setChName] = useState("");
  const [chFormat, setChFormat] = useState("openai_chat");
  const [chBaseUrl, setChBaseUrl] = useState("");
  const [chApiKey, setChApiKey] = useState("");
  const [chModels, setChModels] = useState("gpt-4o");

  async function handleSaveChannel(e: FormEvent) {
    e.preventDefault();
    setError("");
    setNotice("");
    const id = chId.trim();
    const models = chModels
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    const res = await adminFetch("/api/admin/channels", token, {
      body: {
        id,
        name: chName.trim() || id,
        format: chFormat.trim() || "openai_chat",
        base_url: chBaseUrl.trim(),
        models,
        enabled: true,
      },
    });
    if (!res.ok) {
      setError(t("Could not save channel."));
      return;
    }
    const apiKey = chApiKey.trim();
    if (apiKey) {
      const keyRes = await adminFetch(
        `/api/admin/channels/${encodeURIComponent(id)}/keys`,
        token,
        {
          body: {
            id: `${id}-default`,
            name: "default",
            api_key: apiKey,
            weight: 100,
            enabled: true,
          },
        },
      );
      if (!keyRes.ok) {
        setError(t("Could not save channel API key."));
        return;
      }
    }
    setChId("");
    setChName("");
    setChBaseUrl("");
    setChApiKey("");
    setNotice(t("Channel saved."));
    await reload();
  }

  async function handleDeleteChannel(id: string) {
    setError("");
    const res = await adminFetch(
      `/api/admin/channels/${encodeURIComponent(id)}`,
      token,
      { method: "DELETE" },
    );
    if (!res.ok) {
      setError(t("Could not delete channel."));
      return;
    }
    await reload();
  }

  return (
    <div>
      <form
        onSubmit={(e) => void handleSaveChannel(e)}
        className="mb-4 flex flex-wrap gap-2"
      >
        <Input
          aria-label={t("Channel ID")}
          placeholder={t("Channel ID")}
          value={chId}
          onChange={(e) => setChId(e.target.value)}
        />
        <Input
          aria-label={t("Name")}
          placeholder={t("Name")}
          value={chName}
          onChange={(e) => setChName(e.target.value)}
        />
        <Input
          aria-label={t("Format")}
          placeholder={t("Format")}
          value={chFormat}
          onChange={(e) => setChFormat(e.target.value)}
        />
        <Input
          aria-label={t("Service URL")}
          placeholder={t("Service URL")}
          value={chBaseUrl}
          onChange={(e) => setChBaseUrl(e.target.value)}
        />
        <Input
          type="password"
          aria-label={t("API Key")}
          placeholder={t("API Key")}
          value={chApiKey}
          onChange={(e) => setChApiKey(e.target.value)}
        />
        <Input
          aria-label={t("Models")}
          placeholder={t("Models")}
          value={chModels}
          onChange={(e) => setChModels(e.target.value)}
        />
        <Button type="submit">{t("Save channel")}</Button>
      </form>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Name")}</TableHead>
            <TableHead>{t("Format")}</TableHead>
            <TableHead>{t("Service URL")}</TableHead>
            <TableHead>{t("Keys")}</TableHead>
            <TableHead>{t("Status")}</TableHead>
            <TableHead>{t("Actions")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {channels.map((ch) => {
            const keysForChannel = channelKeys.filter(
              (k) => k.channel_id === ch.id,
            );
            return (
              <TableRow key={ch.id}>
                <TableCell>{ch.name}</TableCell>
                <TableCell>{ch.format}</TableCell>
                <TableCell>{ch.base_url}</TableCell>
                <TableCell>
                  {keysForChannel.length > 0
                    ? keysForChannel.map((k) => k.api_key).join(", ")
                    : t("None")}
                </TableCell>
                <TableCell>
                  <Badge variant={ch.enabled ? "default" : "secondary"}>
                    {ch.enabled ? t("Enabled") : t("Disabled")}
                  </Badge>
                </TableCell>
                <TableCell>
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => void handleDeleteChannel(ch.id)}
                  >
                    {t("Delete")}
                  </Button>
                </TableCell>
              </TableRow>
            );
          })}
        </TableBody>
      </Table>
    </div>
  );
}
