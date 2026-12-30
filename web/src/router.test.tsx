// @vitest-environment jsdom
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { RouterProvider, createMemoryHistory } from "@tanstack/react-router";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { setLocale } from "@/lib/i18n";
import { createAppRouter } from "./router";

beforeEach(() => {
  setLocale("en");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      disconnect() {}
    },
  );
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  vi.stubGlobal(
    "EventSource",
    class {
      close = vi.fn();
      addEventListener() {}
    },
  );
});

afterEach(() => {
  cleanup();
  setLocale("en");
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

test("root path / renders the request logs route", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const path = String(input);
      if (path === "/api/capabilities")
        return Response.json({ settings: true });
      if (path === "/api/session") return Response.json({ token: "session" });
      if (path === "/api/config")
        return Response.json({ toml: "[providers]\n", version: "v1" });
      if (path === "/api/status")
        return Response.json({ state: "running", pending: false });
      if (path.startsWith("/api/requests?"))
        return Response.json({
          items: [],
          total: 0,
          all: 0,
          unfinished: 0,
          errors: 0,
          histogram: { buckets: [], interval_seconds: 1800, total: 0 },
        });
      throw Error(`Unexpected request: ${path}`);
    }),
  );

  const router = createAppRouter(
    createMemoryHistory({ initialEntries: ["/"] }),
  );
  render(<RouterProvider router={router} />);

  expect(
    await screen.findByRole("heading", { name: "Request logs" }),
  ).toBeTruthy();
});

test("unknown route renders localized notFoundComponent", async () => {
  const router = createAppRouter(
    createMemoryHistory({ initialEntries: ["/does-not-exist"] }),
  );
  render(<RouterProvider router={router} />);

  expect(await screen.findByText("Page not found.")).toBeTruthy();

  act(() => setLocale("zh-CN"));
  await waitFor(() => {
    expect(screen.getByText("页面不存在。")).toBeTruthy();
  });
});

test("/settings/providers renders ProviderSettings without the Settings savebar layout", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const path = String(input);
      if (path === "/api/session") return Response.json({ token: "session" });
      if (path === "/api/providers") {
        return Response.json({
          services: [
            {
              id: "router",
              name: "OpenRouter",
              address: "https://openrouter.ai/api",
              kind: "openrouter",
              active: "personal",
              header: "Authorization",
              template: "Bearer {}",
              logging: true,
              proxy_enabled: true,
              accounts: [
                { id: "personal", name: "Personal", key: "sk-test-personal" },
              ],
            },
          ],
          active: "router",
          version: "catalog-v1",
          status: {
            state: "running",
            pending: false,
            address: "127.0.0.1:5601",
          },
        });
      }
      throw Error(`Unexpected request: ${path}`);
    }),
  );

  const router = createAppRouter(
    createMemoryHistory({ initialEntries: ["/settings/providers"] }),
  );
  render(<RouterProvider router={router} />);

  expect(await screen.findByRole("heading", { name: "Provider" })).toBeTruthy();
  expect(
    screen.queryByRole("button", { name: "Save configuration" }),
  ).toBeNull();
});
