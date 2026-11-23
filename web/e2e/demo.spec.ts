import { test, expect } from "@playwright/test";
import { execFileSync, spawn } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const script = resolve(web, "../deploy/demo/demo.sh");

test.describe.configure({ mode: "serial" });

type Change = { id: string; title: string; state: string; landedCommit?: string; review: { pr: number } | null; status: { blockers: string[]; overlaps: { change: string; paths: string[] }[] } };
type Check = { name: string; status: string; annotations: { path: string; startLine: number; level: string; title: string }[] };

test("the local demo comes up in the foreground with its story seeded, and Ctrl-C's signal takes it all away", async ({ browser }) => {
  test.skip(!process.env.UNBOTTLE_DEMO_TEST, "runs locally with: cd web && bun run test:demo");
  test.setTimeout(240_000);
  const scratch = mkdtempSync(join(tmpdir(), "unbottle-demo-test-"));
  const dir = join(scratch, "the demo's data");
  const envFile = join(dir, "env.sh");
  const env = { ...process.env, UNBOTTLE_DEMO_DIR: dir, UNBOTTLE_DEMO_BIN: process.env.UNBOTTLE_E2E_BIN, UNBOTTLE_DEMO_WEB: join(web, "dist") };
  const demo = spawn(script, ["up"], { env, stdio: ["ignore", "pipe", "pipe"] });
  let printed = "";
  demo.stdout.on("data", (chunk) => (printed += chunk));
  demo.stderr.on("data", (chunk) => (printed += chunk));
  const exited = new Promise<number | null>((done) => demo.once("exit", (code) => done(code)));
  try {
    await expect.poll(() => existsSync(envFile) || demo.exitCode !== null, { timeout: 180_000, message: "env.sh appears" }).toBe(true);
    expect(demo.exitCode, printed).toBeNull();
    const [url, token, publicPage, publicGit, repoId, identity, github] = execFileSync(
      "bash",
      ["-c", '. "$1" && printf "%s\\n" "$UNBOTTLE_URL" "$UNBOTTLE_TOKEN" "$DEMO_PUBLIC_PAGE" "$DEMO_PUBLIC_GIT" "$DEMO_REPO_ID" "$DEMO_IDENTITY_URL" "$DEMO_GITHUB_URL"', "sh", envFile],
      { encoding: "utf8" },
    ).trim().split("\n");
    await expect.poll(() => printed).toContain(`Unbottle demo is running at ${url} (loopback only)`);
    expect(printed).toContain("fake identity provider made for this demo");
    expect(printed).toContain(`load the CLI as Bob with: . '${envFile.replace(/'/g, "'\\''")}'`);
    expect(printed).toContain("Outside that directory a first run creates web/node_modules");
    for (const address of [url, identity, github]) expect(new URL(address).hostname).toBe("127.0.0.1");

    const second = (() => {
      try {
        execFileSync(script, ["up"], { env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
        return "";
      } catch (e) {
        return String((e as { stderr?: string }).stderr);
      }
    })();
    expect(second).toContain(`${dir} already exists. A demo may be running there`);

    const asBob = async <T>(path: string) => {
      const res = await fetch(`${url}${path}`, { headers: { Authorization: `Bearer ${token}` } });
      expect(res.status, path).toBe(200);
      return (await res.json()) as T;
    };
    const all = (await asBob<{ changes: Change[] }>("/api/repos/atlas/changes")).changes;
    const open = all.filter((c) => c.state === "open");
    expect(open).toHaveLength(12);
    const overlapping = open.filter((c) => c.status.overlaps.length > 0);
    expect(overlapping.map((c) => c.title).sort()).toEqual(["Add spring tides to the tide model", "Give tide ranges in metres"]);
    const [a, b] = overlapping;
    expect(a.status.overlaps.map((o) => [o.change, o.paths])).toEqual([[b.id, ["src/tides.ts"]]]);
    expect(b.status.overlaps.map((o) => [o.change, o.paths])).toEqual([[a.id, ["src/tides.ts"]]]);
    expect(a.status.blockers).toEqual(["checks_required"]);
    const ready = open.filter((c) => c.status.blockers.length === 0);
    expect(ready.map((c) => c.title)).toEqual(["Measure every river in kilometres"]);
    const rules = await asBob<{ pattern: string; requiredChecks?: string[] }[] | { protections: { pattern: string; requiredChecks?: string[] }[] }>("/api/repos/atlas/protections");
    expect((Array.isArray(rules) ? rules : rules.protections).map((r) => [r.pattern, r.requiredChecks])).toEqual([["main", ["tests"]]]);

    const pr = ready[0].review!.pr;
    const checks = await asBob<{ revisions: { current: boolean; checks: Check[] }[] }>(`/api/prs/${pr}/checks`);
    const current = checks.revisions.find((r) => r.current)!.checks;
    expect(current.map((c) => [c.name, c.status]).sort()).toEqual([["survey-lint", "failed"], ["tests", "passed"]]);
    expect(current.find((c) => c.name === "survey-lint")!.annotations.map((x) => [x.path, x.startLine, x.level, x.title])).toEqual([["src/rivers.ts", 4, "failure", "Unchecked length"]]);

    const landed = (await asBob<{ changes: Change[] }>("/api/repos/atlas/changes?state=landed")).changes;
    expect(landed.map((c) => c.title)).toEqual(["Add the survey contacts"]);
    const publicRefs = (await (await fetch(`${url}/api/public/repos/${repoId}/refs`)).json()) as { branches: { name: string; revision: { id: string } }[] };
    expect(publicRefs.branches.map((r) => [r.name, r.revision.id])).toEqual([["main", landed[0].landedCommit]]);
    expect((await fetch(`${url}/api/public/repos/${repoId}/tree?revision=main`)).status).toBe(200);
    expect((await fetch(`${url}/api/public/repos/${repoId}/tree?revision=field-notes`)).status).toBe(404);
    const copy = join(scratch, "public-copy");
    const git = (...args: string[]) => execFileSync("git", args, { env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_TERMINAL_PROMPT: "0", GIT_ASKPASS: "/bin/false" }, encoding: "utf8" }).trim();
    git("clone", "-q", publicGit, copy);
    expect(git("-C", copy, "log", "-1", "--format=%B")).toContain(`Unbottle-Change: ${landed[0].id}`);
    expect(git("-C", copy, "branch", "-r").split("\n").map((s) => s.trim()).filter((s) => !s.includes("->"))).toEqual(["origin/main"]);
    expect(((await (await fetch(`${url}/api/public/repos/${repoId}`)).json()) as { clone: { http: string } }).clone.http).toBe(publicGit);
    const bobsClone = execFileSync(
      "bash",
      ["-c", '. "$1" && cd "$2" && unbottle repo clone atlas atlas-full >/dev/null 2>&1 && git -C atlas-full branch -r', "sh", envFile, scratch],
      { env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0", GIT_ASKPASS: "/bin/false" }, encoding: "utf8" },
    );
    expect(bobsClone.split("\n").map((s) => s.trim()).filter((s) => s && !s.includes("->")).sort()).toContain("origin/field-notes");

    const viaEnv = execFileSync("bash", ["-c", '. "$1" && cd "$DEMO_WORK" && unbottle secrets list atlas', "sh", envFile], { encoding: "utf8" });
    expect(viaEnv).toContain("config/.env");
    expect((await fetch(`${url}/api/repos/atlas/secret-file?path=config/.env`, { headers: { Authorization: `Bearer ${token}` } })).status).toBe(200);

    const bob = await (await browser.newContext()).newPage();
    await bob.goto(url);
    await bob.getByRole("link", { name: "Sign in to Unbottle" }).click();
    await bob.getByRole("button", { name: "bob@acme.example" }).click();
    await expect(bob.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    const listed = (await (await bob.request.get(`${url}/api/repos/atlas/secret-files`)).json()) as { files: { path: string }[] };
    expect(listed.files.map((f) => f.path)).toEqual(["config/.env"]);
    const bySession = await bob.request.get(`${url}/api/repos/atlas/secret-file?path=config/.env`);
    expect(bySession.status()).toBe(403);
    expect((await bySession.json()).reason).toBe("token_required");
    await bob.goto(`${url}/repos/atlas/changes`);
    await expect(bob.getByText("overlaps 1 change")).toHaveCount(2);
    await bob.goto(`${url}/prs/${pr}`);
    await expect(bob.getByText("Unchecked length:")).toBeVisible();
    await expect(bob.getByText("1/2 checks · 1 failing")).toBeVisible();
    const visitor = await (await browser.newContext()).newPage();
    await visitor.goto(publicPage);
    await expect(visitor.getByRole("heading", { name: "atlas", level: 1 })).toBeVisible();
    await expect(visitor.getByLabel("Branch or tag").locator('optgroup[label="Branches"] option')).toHaveText(["main (default)"]);

    demo.kill("SIGTERM");
    expect(await exited).toBe(0);
    expect(printed).toContain(`Stopped the demo and removed ${dir}.`);
    expect(existsSync(dir)).toBe(false);
    for (const service of [`${url}/readyz`, `${identity}/sso/jwks/client_demo`, `${github}/api/v3/user`]) await expect(fetch(service), service).rejects.toThrow();
  } finally {
    if (demo.exitCode === null) {
      demo.kill("SIGTERM");
      await exited;
    }
    rmSync(scratch, { recursive: true, force: true });
  }
});

test("a server that can't start makes the demo stop at once, say why, and leave nothing behind", async () => {
  test.skip(!process.env.UNBOTTLE_DEMO_TEST, "runs locally with: cd web && bun run test:demo");
  test.setTimeout(120_000);
  const scratch = mkdtempSync(join(tmpdir(), "unbottle-demo-test-"));
  const bin = join(scratch, "bin");
  const dir = join(scratch, "demo");
  mkdirSync(bin);
  for (const name of ["unbottle-server", "unbottle-fakeworkos"]) symlinkSync(join(process.env.UNBOTTLE_E2E_BIN!, name), join(bin, name));
  for (const name of ["unbottle-fakegh", "unbottle"]) {
    writeFileSync(join(bin, name), "not a program\n");
    chmodSync(join(bin, name), 0o644);
  }
  try {
    const started = Date.now();
    const result = await new Promise<{ code: number | null; output: string }>((done) => {
      const child = spawn(script, ["up"], { env: { ...process.env, UNBOTTLE_DEMO_DIR: dir, UNBOTTLE_DEMO_BIN: bin, UNBOTTLE_DEMO_WEB: join(web, "dist") }, stdio: ["ignore", "pipe", "pipe"] });
      let output = "";
      child.stdout.on("data", (c) => (output += c));
      child.stderr.on("data", (c) => (output += c));
      child.once("exit", (code) => done({ code, output }));
    });
    expect(result.code, result.output).toBe(1);
    expect(result.output).toContain(`demo: ${join(bin, "unbottle-fakegh")} could not start:`);
    expect(result.output).toContain(`Stopped the demo and removed ${dir}.`);
    expect(existsSync(dir)).toBe(false);
    expect(Date.now() - started).toBeLessThan(20_000);
    const missingParent = join(scratch, "absent", "demo");
    let refusal = "";
    try {
      execFileSync(script, ["up"], { env: { ...process.env, UNBOTTLE_DEMO_DIR: missingParent }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
    } catch (e) {
      refusal = String((e as { stderr?: string }).stderr);
    }
    expect(refusal).toContain(`${join(scratch, "absent")} doesn't exist`);
    expect(existsSync(join(scratch, "absent"))).toBe(false);
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
});

test("a server that stops while the next is becoming ready ends the demo with nothing of it still running", async () => {
  test.skip(!process.env.UNBOTTLE_DEMO_TEST, "runs locally with: cd web && bun run test:demo");
  test.setTimeout(120_000);
  const scratch = mkdtempSync(join(tmpdir(), "unbottle-demo-test-"));
  const bin = join(scratch, "bin");
  const dir = join(scratch, "demo");
  const real = process.env.UNBOTTLE_E2E_BIN!;
  const marker = join(scratch, "server-started");
  mkdirSync(bin);
  const script$ = (name: string, body: string) => {
    writeFileSync(join(bin, name), `#!/bin/bash\n${body}\n`);
    chmodSync(join(bin, name), 0o755);
  };
  script$("unbottle-fakegh", `"${real}/unbottle-fakegh" "$@" & child=$!\nsleep 1.5\nkill "$child"\nwait "$child"\nexit 3`);
  script$("unbottle-fakeworkos", `args=("$@")\ntrap 'sleep 0.6; "${real}/unbottle-fakeworkos" "\${args[@]}" & child=$!; sleep 2; kill "$child"; wait "$child"; exit 0' TERM\nsleep 30 & wait $!`);
  script$("unbottle-server", `touch "${marker}"\nexec "${real}/unbottle-server" "$@"`);
  script$("unbottle", "exit 1");
  try {
    const result = await new Promise<{ code: number | null; output: string }>((done) => {
      const child = spawn(script, ["up"], { env: { ...process.env, UNBOTTLE_DEMO_DIR: dir, UNBOTTLE_DEMO_BIN: bin, UNBOTTLE_DEMO_WEB: join(web, "dist") }, stdio: ["ignore", "pipe", "pipe"] });
      let output = "";
      child.stdout.on("data", (c) => (output += c));
      child.stderr.on("data", (c) => (output += c));
      child.once("exit", (code) => done({ code, output }));
    });
    expect(result.code, result.output).toBe(1);
    expect(result.output).toContain(`demo: ${join(bin, "unbottle-fakegh")} stopped (exit 3)`);
    expect(existsSync(dir)).toBe(false);
    expect(existsSync(marker), "the app server was never started once the demo was stopping").toBe(false);
    const alive = (() => {
      try {
        return execFileSync("pgrep", ["-af", real], { encoding: "utf8" }).split("\n").filter((l) => l.includes(`${real}/unbottle-fake`));
      } catch {
        return [];
      }
    })();
    expect(alive, "no fake server the demo started is still running").toEqual([]);
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
});
