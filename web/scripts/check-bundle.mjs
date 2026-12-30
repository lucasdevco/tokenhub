import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const FORBIDDEN_LOCAL_MARKERS = [
  "/api/admin",
  "/api/commerce",
  "/api/auth/setup",
  "/api/auth/oauth",
  "/api/auth/passkey",
  "tokenhub.admin.session",
];

export const REQUIRED_SERVER_MARKERS = ["/api/admin/channels"];

// Per-chunk raw JS size ceiling (600 KiB) to catch accidental unsplit bundle bloat.
export const MAX_JS_CHUNK_BYTES = 600 * 1024;

function walkFiles(dir) {
  if (!existsSync(dir)) return [];
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const full = path.join(dir, entry.name);
    return entry.isDirectory() ? walkFiles(full) : [full];
  });
}

export function checkBundles({
  localDir,
  serverDir,
  maxChunkBytes = MAX_JS_CHUNK_BYTES,
}) {
  const errors = [];

  for (const [label, dir] of [
    ["localdist/dist", localDir],
    ["serverdist/dist", serverDir],
  ]) {
    if (!existsSync(path.join(dir, "index.html"))) {
      errors.push(`${label}: missing index.html (run pnpm build first)`);
    }
  }
  if (errors.length) return errors;

  const localFiles = walkFiles(localDir).filter((f) =>
    /\.(?:js|html)$/.test(f),
  );
  for (const file of localFiles) {
    const rel = path.relative(localDir, file);
    if (file.endsWith(".js")) {
      const size = statSync(file).size;
      if (size > maxChunkBytes) {
        errors.push(
          `localdist/dist/${rel}: JS chunk size ${size} bytes exceeds ${maxChunkBytes} bytes budget; split heavy routes/dependencies`,
        );
      }
    }
    const content = readFileSync(file, "utf8");
    for (const marker of FORBIDDEN_LOCAL_MARKERS) {
      if (content.includes(marker)) {
        errors.push(
          `localdist/dist/${rel}: leaked server-only marker ${JSON.stringify(marker)}; guard server-only code behind __TOKENHUB_EDITION__ === "server"`,
        );
      }
    }
  }

  const serverFiles = walkFiles(serverDir).filter((f) =>
    /\.(?:js|html)$/.test(f),
  );
  let combinedServerJS = "";
  for (const file of serverFiles) {
    const rel = path.relative(serverDir, file);
    if (file.endsWith(".js")) {
      const size = statSync(file).size;
      if (size > maxChunkBytes) {
        errors.push(
          `serverdist/dist/${rel}: JS chunk size ${size} bytes exceeds ${maxChunkBytes} bytes budget; split heavy routes/dependencies`,
        );
      }
    }
    combinedServerJS += readFileSync(file, "utf8") + "\n";
  }
  for (const marker of REQUIRED_SERVER_MARKERS) {
    if (!combinedServerJS.includes(marker)) {
      errors.push(
        `serverdist/dist: missing expected server admin marker ${JSON.stringify(marker)}`,
      );
    }
  }

  return errors;
}

function main() {
  const webRoot = fileURLToPath(new URL("../", import.meta.url));
  const errors = checkBundles({
    localDir: path.join(webRoot, "localdist/dist"),
    serverDir: path.join(webRoot, "serverdist/dist"),
  });
  if (errors.length) {
    console.error("BUNDLE ISOLATION VIOLATION:\n" + errors.join("\n"));
    process.exitCode = 1;
  } else {
    console.log(
      "Bundle isolation & chunk size checks passed (localdist vs serverdist).",
    );
  }
}

if (
  process.argv[1] &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
) {
  main();
}
