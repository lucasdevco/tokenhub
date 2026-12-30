import { getLocale, t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import {
  Table,
  TableHeader,
  TableBody,
  TableRow,
  TableHead,
  TableCell,
} from "@/components/ui/table";
import {
  bytes,
  callerLabel,
  downloadURL,
  listStateLabel,
  relativeTime,
  stateLabel,
  timestamp,
  type CaptureFile,
  type Transaction,
} from "./api";

const metric = (value: number | undefined, digits = 0) =>
  value === undefined || !Number.isFinite(value)
    ? "—"
    : value.toLocaleString(getLocale(), { maximumFractionDigits: digits });

function destination(item: Transaction) {
  const target =
    item.metadata.target_url ||
    item.metadata.source_url ||
    item.metadata_files?.[0] ||
    t("Unknown request");
  try {
    const url = new URL(target);
    return { full: target, path: url.pathname + url.search, host: url.host };
  } catch {
    return {
      full: target,
      path: target,
      host: item.metadata.id || t("Metadata unavailable"),
    };
  }
}

export function RequestsTable({
  items,
  selectedKey,
  onSelect,
}: {
  items: Transaction[];
  selectedKey?: string;
  onSelect: (item: Transaction) => void;
}) {
  useLocale();
  const columnHints: Record<string, string> = {
    [t("Input tokens")]: t(
      "Total input tokens, including cache reads and writes reported by the upstream. Blank when unreported.",
    ),
    [t("Output tokens")]: t(
      "Output tokens reported by the upstream. Blank when unreported.",
    ),
    [t("Cost")]: t("Model pricing is not configured"),
    [t("Usage type")]: t("Usage categories are not defined"),
    [t("Generation speed (tokens/s)")]: t(
      "Output tokens divided by seconds from the first content delta to generation end. Completed streaming responses only.",
    ),
    [t("Routing time (ms)")]: t(
      "Time from local request handling to the upstream HTTP request, excluding network and upstream wait time.",
    ),
    [t("Time to first token (ms)")]: t(
      "Time from request start to the first upstream content, reasoning, or tool call delta. Blank when compressed streams prevent reliable measurement.",
    ),
    [t("Total time (s)")]: t(
      "Time from request receipt to response completion, including streaming. Blank while pending. Shows actual duration for interrupted requests.",
    ),
    [t("Finish reason")]: t(
      "Upstream finish_reason / stop_reason. Responses API uses the final status or incomplete_details.reason.",
    ),
  };

  return (
    <Table>
      <TableHeader>
        <TableRow>
          {[
            t("Time"),
            t("Request"),
            t("Status"),
            t("Model"),
            t("Provider"),
            t("Caller"),
            t("Input tokens"),
            t("Output tokens"),
            t("Total time (s)"),
            t("Generation speed (tokens/s)"),
            t("Routing time (ms)"),
            t("Time to first token (ms)"),
            t("Cost"),
            t("Usage type"),
            t("Finish reason"),
          ].map((title) => (
            <TableHead key={title} title={columnHints[title]}>
              {title}
            </TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {items.map((item) => {
          const target = destination(item);
          const failed =
            item.state === "error" ||
            item.capture_state === "failed" ||
            item.capture_state === "incomplete" ||
            (item.metadata.response_status_code || 0) >= 400;
          return (
            <TableRow
              key={item.key}
              className={selectedKey === item.key ? "current" : ""}
              onClick={() => onSelect(item)}
            >
              <TableCell className="capture-absolute-time">
                <time
                  dateTime={item.started}
                  title={relativeTime(item.started)}
                >
                  {timestamp(item.started)}
                </time>
              </TableCell>
              <TableCell>
                <Button
                  variant="ghost"
                  size="sm"
                  className="capture-link"
                  title={`${item.metadata.method || "—"} ${target.full}`}
                  aria-label={`${item.metadata.method || "—"} ${target.full}`}
                  aria-haspopup="dialog"
                  onClick={(event) => {
                    event.stopPropagation();
                    onSelect(item);
                  }}
                >
                  <strong>
                    <span className="method">
                      {item.metadata.method || "—"}
                    </span>{" "}
                    {target.path}
                  </strong>
                </Button>
              </TableCell>
              <TableCell
                className={`capture-state ${failed ? "failed" : item.state === "unfinished" ? "pending" : ""}`}
                title={`${item.metadata.response_status_code || "—"} · ${stateLabel(item.state, item.capture_state)}`}
              >
                <Badge variant="secondary" className="http-status">
                  {item.metadata.response_status_code || "—"}
                </Badge>
                <small>
                  {" "}
                  · {listStateLabel(item.state, item.capture_state)}
                </small>
              </TableCell>
              <TableCell className="capture-model" title={item.metadata.model}>
                {item.metadata.model || "—"}
              </TableCell>
              <TableCell
                className="capture-provider"
                title={item.metadata.provider}
              >
                {item.metadata.provider || "—"}
              </TableCell>
              <TableCell
                className="capture-caller"
                title={item.metadata.user_agent}
              >
                {callerLabel(item.metadata.user_agent)}
              </TableCell>
              <TableCell className="capture-number">
                {metric(item.metadata.input_tokens)}
              </TableCell>
              <TableCell className="capture-number">
                {metric(item.metadata.output_tokens)}
              </TableCell>
              <TableCell className="capture-number">
                {metric(
                  item.state === "unfinished"
                    ? undefined
                    : item.duration_ms / 1000,
                  2,
                )}
              </TableCell>
              <TableCell className="capture-number">
                {metric(item.metadata.tokens_per_second, 1)}
              </TableCell>
              <TableCell className="capture-number">
                {metric(item.metadata.routing_overhead_ms, 2)}
              </TableCell>
              <TableCell className="capture-number">
                {metric(item.metadata.time_to_first_token_ms, 1)}
              </TableCell>
              <TableCell className="capture-number">—</TableCell>
              <TableCell>—</TableCell>
              <TableCell
                className={`capture-finish ${failed ? "failed" : item.state === "unfinished" ? "pending" : ""}`}
                title={`${item.metadata.response_status_code || "—"} · ${stateLabel(item.state, item.capture_state)}`}
              >
                {item.metadata.finish_reason || "—"}
              </TableCell>
            </TableRow>
          );
        })}
      </TableBody>
    </Table>
  );
}

export function FilesTable({
  items,
  selectedFileName,
  onSelect,
}: {
  items: CaptureFile[];
  selectedFileName?: string;
  onSelect: (item: CaptureFile) => void;
}) {
  useLocale();
  return (
    <Table>
      <TableHeader>
        <TableRow>
          {[t("Size"), t("File"), t("Download")].map((title) => (
            <TableHead key={title}>{title}</TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>
        {items.map((item) => (
          <TableRow
            key={item.name}
            className={selectedFileName === item.name ? "current" : ""}
          >
            <TableCell>{bytes(item.size)}</TableCell>
            <TableCell>
              <Button
                variant="ghost"
                size="sm"
                className="capture-link"
                onClick={() => onSelect(item)}
              >
                <strong>{item.name}</strong>
                <small>{item.problem || timestamp(item.modified)}</small>
              </Button>
            </TableCell>
            <TableCell>
              <a href={downloadURL(item.name)} download={item.name}>
                {t("Download")}
              </a>
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}
