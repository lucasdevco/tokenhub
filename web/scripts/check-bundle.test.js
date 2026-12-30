import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { checkBundles } from "./check-bundle.mjs";

const tempDirs = [];

function createTempDistPair({ localJS, serverJS }) {
  const root = mkdtempSync(path.join(os.tmpdir(), "tokenhub-bundle-check-"));
  tempDirs.push(root);
  const localDir = path.join(root, "localdist/dist");
  const serverDir = path.join(root, "serverdist/dist");
  mkdirSync(path.join(localDir, "assets"), { recursive: true });
  mkdirSync(path.join(serverDir, "assets"), { recursive: true });
  writeFileSync(path.join(localDir, "index.html"), "<!doctype html>");
  writeFileSync(path.join(serverDir, "index.html"), "<!doctype html>");
  writeFileSync(path.join(localDir, "assets/app.js"), localJS);
  writeFileSync(path.join(serverDir, "assets/app.js"), serverJS);
  return { localDir, serverDir };
}

afterEach(() => {
  while (tempDirs.length) {
    rmSync(tempDirs.pop(), { recursive: true, force: true });
  }
});

describe("checkBundles", () => {
  it("passes when local bundle has zero server markers and server bundle retains admin endpoints", () => {
    const dirs = createTempDistPair({
      localJS: 'fetch("/api/requests");',
      serverJS: 'fetch("/api/admin/channels");',
    });
    expect(checkBundles(dirs)).toEqual([]);
  });

  it("rejects server-only admin/commerce markers leaked into localdist", () => {
    const dirs = createTempDistPair({
      localJS: 'fetch("/api/admin/channels");',
      serverJS: 'fetch("/api/admin/channels");',
    });
    const errors = checkBundles(dirs);
    expect(errors.some((e) => e.includes('"/api/admin"'))).toBe(true);
  });

  it("rejects oversized JS chunks exceeding budget", () => {
    const dirs = createTempDistPair({
      localJS: "x".repeat(2048),
      serverJS: 'fetch("/api/admin/channels");',
    });
    const errors = checkBundles({ ...dirs, maxChunkBytes: 1024 });
    expect(errors.some((e) => e.includes("exceeds 1024 bytes budget"))).toBe(
      true,
    );
  });
});
