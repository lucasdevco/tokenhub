import { useMemo, useState } from "react";
import { t, useLocale } from "@/lib/i18n";
import { Button } from "@/components/ui/button";

export type Expansion = "default" | "all" | "none";
export type JsonRow = {
  path: string;
  key: string | null;
  value: unknown;
  depth: number;
  container: boolean;
  open: boolean;
  closing: boolean;
  count: number;
};

type ValueTask = {
  kind: "value";
  path: string;
  key: string | null;
  value: unknown;
  depth: number;
};
type ChildrenTask = {
  kind: "children";
  path: string;
  value: Record<string, unknown> | unknown[];
  depth: number;
  keys: string[] | null;
  index: number;
  count: number;
};

// Project only visible rows. Traversal is iterative and bounded even for deep JSON.
export function jsonRows(
  value: unknown,
  mode: Expansion,
  overrides: ReadonlyMap<string, boolean>,
  limit = 500,
) {
  const rows: JsonRow[] = [];
  const tasks: (ValueTask | ChildrenTask)[] = [
    { kind: "value", path: "$", key: null, value, depth: 0 },
  ];
  while (tasks.length && rows.length < limit) {
    const task = tasks.pop()!;
    if (task.kind === "children") {
      if (task.index === task.count) {
        rows.push({
          path: task.path + ":end",
          key: null,
          value: task.value,
          depth: task.depth,
          container: true,
          open: true,
          closing: true,
          count: task.count,
        });
        continue;
      }
      const key = task.keys ? task.keys[task.index] : String(task.index);
      tasks.push({ ...task, index: task.index + 1 });
      tasks.push({
        kind: "value",
        path: task.path + "[" + JSON.stringify(key) + "]",
        key,
        value: (task.value as Record<string, unknown>)[key],
        depth: task.depth + 1,
      });
      continue;
    }
    const container = typeof task.value === "object" && task.value !== null;
    const keys =
      container && !Array.isArray(task.value)
        ? Object.keys(task.value as object)
        : null;
    const count = container
      ? Array.isArray(task.value)
        ? task.value.length
        : keys!.length
      : 0;
    const open =
      container &&
      (overrides.get(task.path) ??
        (mode === "all" || (mode === "default" && task.depth === 0)));
    rows.push({ ...task, container, open, closing: false, count });
    if (open && count)
      tasks.push({
        kind: "children",
        path: task.path,
        value: task.value as Record<string, unknown>,
        depth: task.depth,
        keys,
        index: 0,
        count,
      });
  }
  return { rows, truncated: tasks.length > 0 };
}

function JsonTree({ value }: { value: unknown }) {
  useLocale();
  const [mode, setMode] = useState<Expansion>("default");
  const [overrides, setOverrides] = useState(new Map<string, boolean>());
  const [limit, setLimit] = useState(500);
  const [copyStatus, setCopyStatus] = useState("");
  const { rows, truncated } = useMemo(
    () => jsonRows(value, mode, overrides, limit),
    [value, mode, overrides, limit],
  );
  function expand(next: Expansion) {
    setMode(next);
    setOverrides(new Map());
    setLimit(500);
  }
  return (
    <div className="json-view">
      <div className="json-toolbar">
        <span>JSON</span>
        <div>
          <Button variant="outline" size="sm" onClick={() => expand("all")}>
            {t("Expand all")}
          </Button>
          <Button variant="outline" size="sm" onClick={() => expand("none")}>
            {t("Collapse all")}
          </Button>
          <Button
            variant="outline"
            size="sm"
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(
                  JSON.stringify(value, null, 2),
                );
                setCopyStatus(t("Copied"));
                setTimeout(() => setCopyStatus(""), 2000);
              } catch {
                setCopyStatus(t("Could not copy. Please try again."));
              }
            }}
          >
            {copyStatus || t("Copy JSON")}
          </Button>
        </div>
      </div>
      <div className="json-rows">
        {rows.map((row) => {
          const bracket = Array.isArray(row.value) ? ["[", "]"] : ["{", "}"];
          return (
            <div className="json-row" key={row.path}>
              <span className="json-indents" aria-hidden="true">
                {Array.from({ length: Math.min(row.depth, 24) }, (_, index) => (
                  <span key={index} />
                ))}
              </span>
              {row.container && !row.closing ? (
                <Button
                  variant="ghost"
                  size="sm"
                  className="json-toggle"
                  aria-expanded={row.open}
                  aria-label={
                    (row.open ? t("Collapse") : t("Expand")) +
                    " " +
                    (row.key || "JSON")
                  }
                  onClick={() => {
                    const next = new Map(overrides);
                    next.set(row.path, !row.open);
                    setOverrides(next);
                  }}
                >
                  <svg viewBox="0 0 16 16" aria-hidden="true">
                    <path d={row.open ? "m4 6 4 4 4-4" : "m6 4 4 4-4 4"} />
                  </svg>
                </Button>
              ) : (
                <span className="json-toggle-spacer" />
              )}
              {row.key !== null && (
                <span className="json-key">{JSON.stringify(row.key)}: </span>
              )}
              {row.container ? (
                <span className="json-summary">
                  {row.closing
                    ? bracket[1]
                    : row.open && row.count
                      ? bracket[0]
                      : `${bracket[0]} ${row.count} ${Array.isArray(row.value) ? t("items") : t("fields")} ${bracket[1]}`}
                </span>
              ) : (
                <JsonValue value={row.value} />
              )}
            </div>
          );
        })}
      </div>
      {truncated && (
        <Button
          variant="outline"
          size="sm"
          className="json-more"
          onClick={() => setLimit((value) => value + 500)}
        >
          {t("Show 500 more rows")}
        </Button>
      )}
    </div>
  );
}

function JsonValue({ value }: { value: unknown }) {
  useLocale();
  const [expanded, setExpanded] = useState(false);
  const text = JSON.stringify(value) ?? "null";
  const long = text.length > 240;
  return (
    <span
      className={`json-value json-${value === null ? "null" : typeof value}`}
    >
      {long && !expanded ? text.slice(0, 240) + "…" : text}
      {long && (
        <Button
          variant="ghost"
          size="sm"
          className="json-string-toggle"
          aria-expanded={expanded}
          onClick={() => setExpanded((value) => !value)}
        >
          {expanded ? t("Collapse") : t("Expand full content")}
        </Button>
      )}
    </span>
  );
}

export default function JsonContent({ text }: { text: string }) {
  useLocale();
  const parsed = useMemo(() => {
    try {
      return { valid: true, value: JSON.parse(text) };
    } catch {
      return { valid: false, value: null };
    }
  }, [text]);
  return parsed.valid ? <JsonTree value={parsed.value} /> : <pre>{text}</pre>;
}
