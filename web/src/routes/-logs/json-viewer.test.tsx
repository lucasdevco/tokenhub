// @vitest-environment jsdom
import { beforeEach as beforeEachLocale } from "vitest";
import { setLocale } from "@/lib/i18n";
beforeEachLocale(() => setLocale("zh-CN"));
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, assert, expect, test } from "vitest";
import JsonContent, { jsonRows } from "./json-viewer";

afterEach(cleanup);

test("JSON supports per-path overrides, full collapse and large-array pagination", () => {
  const value = {
    messages: [{ role: "user", content: "hello" }],
    model: "example",
  };
  const initial = jsonRows(value, "default", new Map());
  assert.strictEqual(
    initial.rows.find((row) => row.key === "messages")?.open,
    false,
  );
  const expanded = jsonRows(value, "all", new Map());
  assert.ok(expanded.rows.some((row) => row.key === "content"));
  const collapsed = jsonRows(value, "none", new Map());
  assert.strictEqual(collapsed.rows.length, 1);
  const override = jsonRows(value, "all", new Map([['$["messages"]', false]]));
  assert.ok(!override.rows.some((row) => row.key === "content"));
  const large = jsonRows(
    Array.from({ length: 10000 }, (_, index) => index),
    "all",
    new Map(),
  );
  assert.strictEqual(large.rows.length, 500);
  assert.strictEqual(large.truncated, true);
});

test("deep JSON traversal is bounded and does not recurse through the JS stack", () => {
  let value: unknown = 0;
  for (let depth = 0; depth < 10000; depth++) value = { child: value };
  const result = jsonRows(value, "all", new Map(), 500);
  assert.strictEqual(result.rows.length, 500);
  assert.strictEqual(result.truncated, true);
});

test("JSON containers can expand, collapse and reveal a long string", () => {
  const text = "a".repeat(300);
  render(
    <JsonContent text={JSON.stringify({ messages: [{ content: text }] })} />,
  );
  expect(screen.queryByText('"content":')).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "全部展开" }));
  expect(screen.getByText('"content":')).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "展开完整内容" }));
  expect(screen.getByText(JSON.stringify(text))).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "全部收起" }));
  expect(screen.queryByText('"content":')).toBeNull();
});

test("invalid JSON and captured markup render as inert text", () => {
  const text = '<script>window.secret = "exposed"</script>';
  const { container } = render(<JsonContent text={text} />);
  expect(container.querySelector("pre")?.textContent).toBe(text);
  expect(container.querySelector("script")).toBeNull();
});
