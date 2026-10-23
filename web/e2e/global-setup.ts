import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

export default function globalSetup() {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const cache = resolve(web, ".cache");
  mkdirSync(cache, { recursive: true });
  const bin = mkdtempSync(resolve(cache, "e2e-"));
  const cleanup = () => rmSync(bin, { recursive: true, force: true });
  try {
    execFileSync("bun", ["run", "build"], { cwd: web, stdio: "inherit" });
    for (const [name, pkg] of [
      ["unbottle-server", "./server/cmd/unbottle"],
      ["unbottle-fakegh", "./server/cmd/unbottle-fakegh"],
      ["unbottle-fakeworkos", "./server/cmd/unbottle-fakeworkos"],
    ] as const) {
      execFileSync("go", ["build", "-o", resolve(bin, name), pkg], {
        cwd: resolve(web, ".."),
        stdio: "inherit",
        env: { ...process.env, TMPDIR: process.env.TMPDIR || bin },
      });
    }
    process.env.UNBOTTLE_E2E_BIN = bin;
    return cleanup;
  } catch (err) {
    cleanup();
    throw err;
  }
}
