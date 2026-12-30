import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const webDir = fileURLToPath(new URL("../", import.meta.url));
const i18nDir = fileURLToPath(
  new URL("../../internal/infra/i18n", import.meta.url),
);

function walk(dir, baseDir) {
  const entries = readdirSync(dir, { withFileTypes: true });
  const files = [];
  for (const entry of entries) {
    const fullPath = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...walk(fullPath, baseDir));
    } else if (entry.isFile()) {
      files.push({
        fullPath,
        relPath: path.relative(baseDir, fullPath).split(path.sep).join("/"),
      });
    }
  }
  return files;
}

function hashI18nDirectory(dir) {
  const hash = createHash("sha256");
  const files = walk(dir, dir).sort((a, b) =>
    a.relPath.localeCompare(b.relPath),
  );
  for (const file of files) {
    hash.update(file.relPath);
    hash.update("\0");
    hash.update(readFileSync(file.fullPath));
    hash.update("\0");
  }
  return hash.digest("hex");
}

const binName = process.platform === "win32" ? "turbo.cmd" : "turbo";
const localTurbo = path.join(webDir, "node_modules", ".bin", binName);
const turboBin = existsSync(localTurbo) ? localTurbo : binName;

const result = spawnSync(turboBin, process.argv.slice(2), {
  cwd: webDir,
  stdio: "inherit",
  env: {
    ...process.env,
    TOKENHUB_I18N_HASH: hashI18nDirectory(i18nDir),
  },
});

if (result.error) {
  console.error(result.error);
  process.exit(1);
}
if (result.signal) {
  process.kill(process.pid, result.signal);
}
process.exit(result.status ?? 1);
