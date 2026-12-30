import { beforeEach as beforeEachLocale } from "vitest";
import { setLocale } from "./i18n";
beforeEachLocale(() => setLocale("zh-CN"));
import { assert, test } from "vitest";
import { readDraft, updateCredential } from "./config.ts";

test("invalid TOML syntax remains a recoverable editor error", () => {
  const invalid = readDraft("[server\nport = 5601");
  assert.strictEqual(invalid.config, null);
  assert.ok(invalid.error.length > 0);
  const valid = readDraft("[server]\nport = 5601\n");
  assert.strictEqual(valid.error, "");
  assert.strictEqual(valid.config?.server?.port, 5601);
});

test("clearing final credential removes authorization while keeping unrelated fields", () => {
  const original =
    'custom = "preserved"\n\n[providers.local.authorization]\nheader = "Authorization"\nbackend_key = "backend-secret"\nclient_key = "client-secret"\n';
  const first = updateCredential(original, "local", "backend_key", "");
  assert.strictEqual(
    readDraft(first).config?.providers?.local.authorization?.client_key,
    "client-secret",
  );
  const final = updateCredential(first, "local", "client_key", "");
  assert.strictEqual(
    readDraft(final).config?.providers?.local.authorization,
    undefined,
  );
  assert.strictEqual(readDraft(final).config?.custom, "preserved");
});
