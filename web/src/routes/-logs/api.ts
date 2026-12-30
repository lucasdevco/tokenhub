import { getLocale, t } from "@/lib/i18n";

export type Metadata = {
  id?: string;
  provider?: string;
  user_agent?: string;
  method?: string;
  target_url?: string;
  source_url?: string;
  response_status_code?: number;
  model?: string;
  input_tokens?: number;
  output_tokens?: number;
  routing_overhead_ms?: number;
  time_to_first_token_ms?: number;
  tokens_per_second?: number;
  finish_reason?: string;
};

export type Transaction = {
  key: string;
  metadata: Metadata;
  started: string;
  state: string;
  capture_state?: string;
  capture_wait_ms?: number;
  request_file?: string;
  response_file?: string;
  request_bytes: number;
  response_bytes: number;
  duration_ms: number;
  metadata_files?: string[];
  problems?: string[];
  events?: unknown[];
};

export type CaptureFile = {
  name: string;
  size: number;
  modified: string;
  problem?: string;
};

export type RequestHistogram = {
  buckets: { started: string; count: number }[];
  interval_seconds: number;
  total: number;
};

export type RequestPage = {
  histogram: RequestHistogram;
  items: Transaction[];
  total: number;
  all: number;
  unfinished: number;
  errors: number;
  problem?: string;
  next_cursor?: string;
  indexing?: boolean;
};

export type FilePage = {
  items: CaptureFile[];
  total: number;
  problem?: string;
  next_cursor?: string;
  indexing?: boolean;
};

export type RawPage = {
  data: string;
  offset: number;
  next: number;
  size: number;
};

export async function get<T>(path: string, signal?: AbortSignal): Promise<T> {
  const response = await fetch(path, { signal });
  if (!response.ok) throw Error(await response.text());
  return response.json();
}

export const downloadURL = (name: string) =>
  `/api/file?name=${encodeURIComponent(name)}&download=1`;

export const bytes = (value: number) =>
  value < 1024
    ? `${value} B`
    : value < 1048576
      ? `${(value / 1024).toFixed(1)} KiB`
      : `${(value / 1048576).toFixed(1)} MiB`;

export const timestamp = (value: string) => {
  const date = new Date(value);
  return Number.isNaN(date.getTime())
    ? "—"
    : date.toLocaleString(getLocale(), {
        month: "short",
        day: "numeric",
        hour: "2-digit",
        minute: "2-digit",
        second: "2-digit",
      });
};

export function relativeTime(value: string, now = Date.now()) {
  const seconds = (new Date(value).getTime() - now) / 1000;
  if (!Number.isFinite(seconds)) return "—";
  if (Math.abs(seconds) < 10) return t("Just now");
  for (const [unit, size] of [
    ["day", 86400],
    ["hour", 3600],
    ["minute", 60],
    ["second", 1],
  ] as const) {
    if (Math.abs(seconds) >= size)
      return new Intl.RelativeTimeFormat(getLocale(), {
        numeric: "always",
      }).format(Math.trunc(seconds / size), unit);
  }
  return t("Just now");
}

export function callerLabel(userAgent?: string) {
  const product = userAgent?.trim().split(/[\s/]/, 1)[0];
  switch (product?.toLowerCase()) {
    case "claude-cli":
      return "Claude CLI";
    case "deepseek-harness":
      return "DeepSeek Harness";
    default:
      return product || "—";
  }
}

export function listStateLabel(state: string, captureState?: string) {
  if (state === "error") return t("Transfer interrupted");
  if (captureState === "failed") return t("Capture failed");
  if (captureState === "incomplete") return t("Capture incomplete");
  return stateLabel(state);
}

export function stateLabel(state: string, captureState?: string) {
  const result =
    state === "completed"
      ? t("Completed")
      : state === "unfinished"
        ? t("unfinished")
        : t("Request error");
  if (captureState === "failed") return t("{0} · Capture failed", [result]);
  if (captureState === "incomplete")
    return t("{0} · Capture incomplete", [result]);
  return result;
}
