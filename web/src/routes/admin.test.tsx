// @vitest-environment jsdom
import { describe, expect, it, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { RouterProvider, createMemoryHistory } from "@tanstack/react-router";
import { createAppRouter } from "@/router";

describe("AdminConsole", () => {
  beforeEach(() => {
    window.sessionStorage.clear();
  });

  it("signs in, creates an API token with one-time reveal, and views audit log", async () => {
    const tokensState: Array<{
      id: string;
      tenant_id: string;
      name: string;
      token_prefix: string;
      group_id: string;
      revoked_at: number;
    }> = [];

    const fetchMock = vi.fn(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url.endsWith("/api/auth/login")) {
          return new Response(JSON.stringify({ token: "synthetic-jwt" }), {
            status: 200,
          });
        }
        if (url.endsWith("/api/admin/channels") && method === "GET") {
          return new Response(
            JSON.stringify({
              channels: [
                {
                  id: "ch-1",
                  name: "primary-openai",
                  format: "openai_chat",
                  base_url: "https://upstream.test",
                  enabled: true,
                },
              ],
            }),
            { status: 200 },
          );
        }
        if (url.endsWith("/api/admin/pricing")) {
          return new Response(JSON.stringify({ prices: [] }), { status: 200 });
        }
        if (url.endsWith("/api/admin/tokens") && method === "POST") {
          tokensState.push({
            id: "tok_1",
            tenant_id: "default",
            name: "ci-runner",
            token_prefix: "th_live_abcd12",
            group_id: "default",
            revoked_at: 0,
          });
          return new Response(
            JSON.stringify({
              token: tokensState[0],
              plaintext: "th_live_synthetic_once_plaintext",
            }),
            { status: 201 },
          );
        }
        if (url.endsWith("/api/admin/tokens") && method === "GET") {
          return new Response(JSON.stringify({ tokens: tokensState }), {
            status: 200,
          });
        }
        if (url.includes("/api/admin/audit")) {
          return new Response(
            JSON.stringify({
              records: [
                {
                  audit_id: "aud_1",
                  occurred_at: 1,
                  actor_id: "usr_1",
                  action: "channel.upsert",
                  resource_type: "channel",
                  resource_id: "ch-1",
                  result: "success",
                },
              ],
            }),
            { status: 200 },
          );
        }
        return new Response("{}", { status: 200 });
      },
    );
    vi.stubGlobal("fetch", fetchMock);

    const router = createAppRouter(
      createMemoryHistory({ initialEntries: ["/admin"] }),
    );
    render(<RouterProvider router={router} />);

    fireEvent.change(await screen.findByLabelText("Username"), {
      target: { value: "admin" },
    });
    fireEvent.change(screen.getByLabelText("Password"), {
      target: { value: "synthetic-pass" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    await waitFor(() => {
      expect(screen.getByText("primary-openai")).toBeTruthy();
    });

    fireEvent.click(screen.getByRole("button", { name: "API tokens" }));
    fireEvent.change(screen.getByLabelText("Token name"), {
      target: { value: "ci-runner" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Create token" }));
    await waitFor(() => {
      expect(screen.getByText("th_live_synthetic_once_plaintext")).toBeTruthy();
    });

    fireEvent.click(screen.getByRole("button", { name: "Audit log" }));
    await waitFor(() => {
      expect(screen.getByText("channel.upsert")).toBeTruthy();
    });
  });

  it("shows first-run admin setup when uninitialized and saves channel with API key", async () => {
    let initialized = false;
    const savedKeyCalls: Array<{ url: string; body: Record<string, unknown> }> =
      [];

    const fetchMock = vi.fn(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url.endsWith("/api/auth/setup") && method === "GET") {
          return new Response(JSON.stringify({ initialized }), { status: 200 });
        }
        if (url.endsWith("/api/auth/setup") && method === "POST") {
          initialized = true;
          return new Response(JSON.stringify({ token: "synthetic-init-jwt" }), {
            status: 201,
          });
        }
        if (url.endsWith("/api/admin/channels") && method === "POST") {
          return new Response(JSON.stringify({ id: "openai-1" }), {
            status: 200,
          });
        }
        if (url.endsWith("/api/admin/channels/openai-1/keys")) {
          savedKeyCalls.push({
            url,
            body: JSON.parse(String(init?.body ?? "{}")),
          });
          return new Response(
            JSON.stringify({
              id: "openai-1-default",
              channel_id: "openai-1",
              name: "default",
              api_key: "sk-s****key",
              enabled: true,
            }),
            { status: 200 },
          );
        }
        if (url.endsWith("/api/admin/channels") && method === "GET") {
          return new Response(
            JSON.stringify({
              channels:
                savedKeyCalls.length > 0
                  ? [
                      {
                        id: "openai-1",
                        name: "OpenAI",
                        format: "openai_chat",
                        base_url: "https://api.openai.com",
                        enabled: true,
                      },
                    ]
                  : [],
              keys:
                savedKeyCalls.length > 0
                  ? [
                      {
                        id: "openai-1-default",
                        channel_id: "openai-1",
                        name: "default",
                        api_key: "sk-s****key",
                        enabled: true,
                      },
                    ]
                  : [],
            }),
            { status: 200 },
          );
        }
        return new Response(
          JSON.stringify({ prices: [], tokens: [], records: [] }),
          { status: 200 },
        );
      },
    );
    vi.stubGlobal("fetch", fetchMock);

    const router = createAppRouter(
      createMemoryHistory({ initialEntries: ["/admin"] }),
    );
    render(<RouterProvider router={router} />);

    expect(
      await screen.findByText("Create initial administrator"),
    ).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Username"), {
      target: { value: "admin" },
    });
    fireEvent.change(screen.getByLabelText("Password"), {
      target: { value: "synthetic-pass" },
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Create admin account" }),
    );

    await waitFor(() => {
      expect(screen.getByLabelText("Channel ID")).toBeTruthy();
    });

    fireEvent.change(screen.getByLabelText("Channel ID"), {
      target: { value: "openai-1" },
    });
    fireEvent.change(screen.getByLabelText("Name"), {
      target: { value: "OpenAI" },
    });
    fireEvent.change(screen.getByLabelText("Service URL"), {
      target: { value: "https://api.openai.com" },
    });
    fireEvent.change(screen.getByLabelText("API Key"), {
      target: { value: "sk-synthetic-key" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save channel" }));

    await waitFor(() => {
      expect(savedKeyCalls).toHaveLength(1);
      expect(savedKeyCalls[0].body.api_key).toBe("sk-synthetic-key");
      expect(screen.getByText("sk-s****key")).toBeTruthy();
    });
  });
});
