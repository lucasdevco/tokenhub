import { useState } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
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
  type ObsLogDetail,
  type ObsLogRow,
} from "./api";

export function GatewayLogsTab({
  token,
  obsLogs,
  setError,
  setNotice,
  reload,
}: AdminTabContext & { obsLogs: ObsLogRow[] }) {
  useLocale();
  const [selectedLog, setSelectedLog] = useState<ObsLogDetail | null>(null);

  async function handleViewObsLog(requestId: string) {
    setError("");
    const res = await adminFetch(
      `/api/admin/logs/${encodeURIComponent(requestId)}`,
      token,
    );
    if (!res.ok) {
      setError(t("Could not load log details."));
      return;
    }
    setSelectedLog(await res.json());
  }

  async function handleArchiveObsLogs() {
    setError("");
    setNotice("");
    const res = await adminFetch("/api/admin/logs/archive", token, {
      body: { batch_size: 200 },
    });
    if (!res.ok) {
      setError(t("Could not archive request logs."));
      return;
    }
    const rep = await res.json();
    setNotice(`${t("Archived payloads")}: ${rep.archived ?? 0}`);
    await reload();
  }

  return (
    <div>
      <div className="mb-3 flex gap-2">
        <Button variant="outline" onClick={() => void handleArchiveObsLogs()}>
          {t("Archive payloads")}
        </Button>
      </div>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Model")}</TableHead>
            <TableHead>{t("Status")}</TableHead>
            <TableHead>{t("Tokens")}</TableHead>
            <TableHead>{t("Payload")}</TableHead>
            <TableHead>{t("Actions")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {obsLogs.map((log) => (
            <TableRow key={log.request_id}>
              <TableCell>{log.model}</TableCell>
              <TableCell>{log.status_code}</TableCell>
              <TableCell>
                {log.input_tokens} / {log.output_tokens}
              </TableCell>
              <TableCell>
                <Badge
                  variant={
                    log.payload_state === "archived" ? "secondary" : "default"
                  }
                >
                  {log.payload_state}
                </Badge>
              </TableCell>
              <TableCell>
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() => void handleViewObsLog(log.request_id)}
                >
                  {t("View")}
                </Button>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
      {selectedLog && (
        <div className="mt-4">
          <p className="mb-2">
            <strong>{selectedLog.request_id}</strong> · {t("Payload source")}:{" "}
            <Badge variant="secondary">{selectedLog.payload_source}</Badge>
            {selectedLog.archive_key ? (
              <>
                {" "}
                · <code>{selectedLog.archive_key}</code>
              </>
            ) : null}
          </p>
          {selectedLog.payload && (
            <div className="grid gap-2">
              <pre className="overflow-x-auto text-xs">
                {selectedLog.payload.request_body}
              </pre>
              <pre className="overflow-x-auto text-xs">
                {selectedLog.payload.response_body}
              </pre>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
