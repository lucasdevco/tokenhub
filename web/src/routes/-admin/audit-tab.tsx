import { t, useLocale } from "@/lib/i18n";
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
import type { AuditRow } from "./api";

export function AuditTab({
  audits,
  actionFilter,
  onActionFilterChange,
}: {
  audits: AuditRow[];
  actionFilter: string;
  onActionFilterChange: (value: string) => void;
}) {
  useLocale();
  return (
    <div>
      <div className="mb-3 max-w-xs">
        <Input
          aria-label={t("Filter by action")}
          placeholder={t("Filter by action")}
          value={actionFilter}
          onChange={(e) => onActionFilterChange(e.target.value)}
        />
      </div>
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>{t("Action")}</TableHead>
            <TableHead>{t("Resource")}</TableHead>
            <TableHead>{t("Actor")}</TableHead>
            <TableHead>{t("Result")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {audits.map((a) => (
            <TableRow key={a.audit_id}>
              <TableCell>{a.action}</TableCell>
              <TableCell>
                {a.resource_type}:{a.resource_id}
              </TableCell>
              <TableCell>{a.actor_id}</TableCell>
              <TableCell>
                <Badge
                  variant={a.result === "success" ? "default" : "secondary"}
                >
                  {a.result}
                </Badge>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}
