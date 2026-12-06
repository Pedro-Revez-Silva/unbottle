import { test as plain, expect, type Browser, type Locator, type Page, type Route, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop, test as linked } from "./fixtures";

type Reporter = (body: Record<string, unknown>) => Promise<{ status: number; body: any }>;

async function hosted(info: TestInfo, browser: Browser) {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  const work = resolve(dir, "work");
  mkdirSync(work, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_)/.test(key)));
  Object.assign(env, {
    GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0",
    GIT_AUTHOR_NAME: "Alice Example", GIT_AUTHOR_EMAIL: "alice@acme.example", GIT_COMMITTER_NAME: "Alice Example", GIT_COMMITTER_EMAIL: "alice@acme.example",
  });
  const github = `http://127.0.0.1:${await port()}`;
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    UNBOTTLE_AUTH_MODE: "workos",
    UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
    UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01",
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github, GITHUB_TOKEN: "tok-fixture",
    UNBOTTLE_CHANGES: "on",
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const s = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(s.child);
    return s;
  };
  const close = async () => {
    for (const child of children.reverse()) await stop(child);
  };
  try {
    await launch("unbottle-fakegh", ["-addr", github.slice(7)], "github.log").ready(`${github}/api/v3/user`);
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
      "-member", "user_alice=alice@acme.example:org_acme01:member:Alice Example"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);
    const errors: string[] = [];
    const page = await (await browser.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
    page.on("pageerror", (e) => errors.push(e.message));
    await page.goto(url);
    await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
    await page.getByRole("button", { name: "alice@acme.example" }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    const session = async (method: string, path: string, data?: unknown) => {
      const me = await (await page.request.get(`${url}/api/me`)).json();
      const res = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
      if (!res.ok()) throw new Error(`${method} ${path}: ${res.status()} ${await res.text()}`);
      return res.json();
    };
    await session("POST", "/api/repos/native", { name: "atlas" });
    const { token } = await session("POST", "/api/tokens", { name: "qa-agent" }) as { token: string };
    const call = async (method: string, path: string, body?: unknown) => {
      const res = await fetch(`${url}${path}`, {
        method, headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { "Content-Type": "application/json" }) },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      return { status: res.status, body: await res.json().catch(() => ({})) };
    };
    const report: Reporter = (body) => call("POST", "/api/repos/atlas/checks", body);
    const git = (...args: string[]) => execFileSync("git", ["-C", work, "-c", "credential.helper=", "-c", 'credential.helper=!f() { echo username=unbottle; echo "password=$FIXTURE_TOKEN"; }; f', ...args], {
      env: { ...env, FIXTURE_TOKEN: token }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
    }).trim();
    const repoInfo = await session("GET", "/api/repos/atlas") as { clone: { http: string } };
    git("init", "-q", "-b", "main");
    git("remote", "add", "unbottle", repoInfo.clone.http);
    const push = (files: Record<string, string>, message: string, branch = "main") => {
      for (const [p, content] of Object.entries(files)) {
        mkdirSync(dirname(resolve(work, p)), { recursive: true });
        writeFileSync(resolve(work, p), content);
      }
      git("add", "-A");
      git("-c", "commit.gpgsign=false", "commit", "-qm", message);
      git("push", "-q", "unbottle", `HEAD:${branch}`);
      return git("rev-parse", "HEAD");
    };
    push({ "src/app.ts": "export const version = 1;\nexport const name = \"atlas\";\n", "README.md": "# Atlas\n" }, "Initial atlas");
    return { url, page, errors, session, call, report, push, git, close };
  } catch (e) {
    await close();
    throw e;
  }
}

const lineAbove = async (ann: Locator) => ann.evaluate((el) => {
  const index = Number(el.closest("[data-index]")?.getAttribute("data-index"));
  const above = el.closest(".vrow")?.parentElement?.querySelector(`[data-index="${index - 1}"]`);
  return [...(above?.querySelectorAll(".line") ?? [])].pop()?.textContent ?? "";
});

const marker = (page: Page) => page.evaluate(() => ((window as any).__noReload = "kept"));
const kept = (page: Page) => page.evaluate(() => (window as any).__noReload);

const failing = (commit: string) => ({
  commit, name: "tests", status: "failed", summary: "2 of 14 tests failed", agent: "qa-bot",
  details: "Ran `bun test`.\n\n- **version** expected 2\n- **limits** unchecked",
  annotations: [
    { path: "src/app.ts", startLine: 1, level: "failure", title: "Version", message: "The bumped version has no test" },
    { path: "src/app.ts", startLine: 3, endLine: 4, level: "warning", title: "Limits", message: "These limits are never checked" },
  ],
});

plain("review page of a hosted repository: checks arrive live, findings sit at their lines, a new revision marks them earlier", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    H.git("checkout", "-qb", "feature/limits");
    const head = H.push({ "src/app.ts": "export const version = 2;\nexport const name = \"atlas\";\nexport const maxMaps = 10;\nexport const maxLayers = 5;\n" }, "Add limits", "feature/limits");
    const pr = await H.session("POST", "/api/prs", { repo: "atlas", title: "Add map limits", headRef: "feature/limits", baseRef: "main" }) as { id: number };
    await page.goto(`${H.url}/prs/${pr.id}`);
    await expect(page.getByText("export const maxLayers = 5;")).toBeVisible();
    await expect(page.locator(".checks-pill"), "a PR with no reports shows no checks").toHaveCount(0);
    await marker(page);

    expect((await H.report({ commit: head, name: "tests", status: "running", summary: "Running the suite", agent: "qa-bot" })).status).toBe(201);
    const pill = page.locator(".checks-pill");
    await expect(pill).toContainText("0/1 checks · 1 running");
    expect((await H.report(failing(head))).status).toBe(201);
    await expect(pill).toContainText("0/1 checks · 1 failing");
    await expect(page.locator(".annotation")).toHaveCount(2);
    const version = page.locator(".annotation.level-failure");
    await expect(version).toContainText("Version: The bumped version has no test");
    const limits = page.locator(".annotation.level-warning");
    await expect(limits).toContainText("Limits: These limits are never checked");
    expect(await lineAbove(version), "the failure is drawn under line 1").toContain("export const version = 2;");
    expect(await lineAbove(limits), "a range is drawn under its last line").toContain("export const maxLayers = 5;");
    expect(await kept(page), "the report arrived without a reload").toBe("kept");

    await pill.click();
    const pop = page.getByRole("dialog", { name: "Checks" });
    await expect(pop).toContainText("tests");
    await expect(pop).toContainText("failed");
    await expect(pop).toContainText("2 of 14 tests failed");
    await expect(pop).toContainText("2 in diff");
    await expect(pop).toContainText("by Alice Example · qa-bot");
    await pop.getByText("2 findings").click();
    await expect(pop.locator(".check-findings li")).toHaveText([/src\/app\.ts:1 Version: The bumped version has no test/, /src\/app\.ts:3–4 Limits: These limits are never checked/]);
    await expect(pop.locator(".markdown strong").first()).toHaveText("version");
    await pill.click();

    const next = H.push({ "src/app.ts": "export const version = 2;\nexport const name = \"atlas\";\nexport const maxMaps = 10;\nexport const maxLayers = 6;\n" }, "Raise the layer limit", "feature/limits");
    await expect(page.getByText("export const maxLayers = 6;")).toBeVisible({ timeout: 15_000 });
    await expect(pill).toContainText("no checks on this revision · 1 earlier");
    await expect(page.locator(".annotation"), "findings for an earlier revision are not drawn on this one").toHaveCount(0);
    await pill.click();
    await expect(pop).toContainText("No checks on this revision yet.");
    await expect(pop).toContainText("Earlier revisions, not this one:");
    await expect(pop.locator(".check-row.earlier")).toContainText(`on ${head.slice(0, 7)}, 1 revision ago · 2 findings there`);
    await pill.click();

    expect((await H.report({ commit: next, name: "tests", status: "passed", summary: "14 tests passed", agent: "qa-bot" })).status).toBe(201);
    await expect(pill).toContainText("1/1 checks");
    await expect(pill).not.toContainText("earlier");
    expect(await kept(page)).toBe("kept");

    expect((await H.report({ commit: next, name: "review", status: "neutral", summary: "One note on a removed line",
      annotations: [{ path: "src/app.ts", startLine: 1, side: "left", level: "notice", title: "Removed", message: "The old version constant is gone" }] })).status).toBe(201);
    const removed = page.locator(".annotation.level-notice");
    await expect(removed).toContainText("Removed: The old version constant is gone");
    expect(await lineAbove(removed), "a left-side finding sits under the deleted line").toContain("export const version = 1;");

    const perRevision = await H.call("GET", `/api/prs/${pr.id}/checks`);
    expect(perRevision.body.revisions.map((r: any) => [r.commit, r.current, r.ago, r.checks.map((c: any) => c.status)])).toEqual([[next, true, 0, ["neutral", "passed"]], [head, false, 1, ["failed"]]]);
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("a head that moves while the review page loads: lines, findings and comments stay with the diff on screen", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    const base = Array.from({ length: 40 }, (_, i) => `export const line${i + 1} = ${i + 1};`);
    H.push({ "src/long.ts": base.join("\n") + "\n" }, "Add the long file");
    H.git("checkout", "-qb", "feature/moving");
    const atA = [...base];
    atA[19] = "export const line20 = 'changed';";
    const headA = H.push({ "src/long.ts": atA.join("\n") + "\n" }, "Change line 20", "feature/moving");
    const pr = await H.session("POST", "/api/prs", { repo: "atlas", title: "Moves under the page", headRef: "feature/moving", baseRef: "main" }) as { id: number };
    const comments = async () => (await H.call("GET", `/api/prs/${pr.id}/comments`)).body as { body: string; line: number; side: string; commitSha: string; filePath: string }[];

    let details = 0;
    let holding = true;
    const heldDetails: Route[] = [];
    await page.route(`**/api/prs/${pr.id}`, (route) => (details++ === 0 || !holding ? route.continue() : void heldDetails.push(route)));
    let releaseDiff = () => {};
    const diffReleased = new Promise<void>((done) => (releaseDiff = done));
    let diffRequested = () => {};
    const diffSeen = new Promise<void>((done) => (diffRequested = done));
    for (const held of ["diff", "walkthrough"]) {
      await page.route(`**/api/prs/${pr.id}/${held}*`, async (route) => {
        if (held === "diff") diffRequested();
        await diffReleased;
        await route.continue();
      });
    }
    const release = async () => {
      holding = false;
      releaseDiff();
      for (const route of heldDetails.splice(0)) await route.continue().catch(() => {});
    };
    try {
      await page.goto(`${H.url}/prs/${pr.id}`);
      await diffSeen;
      const atB = [atA[0], "export const inserted = true;", ...atA.slice(1)];
      const headB = H.push({ "src/long.ts": atB.join("\n") + "\n" }, "Insert a line near the top", "feature/moving");
      await expect.poll(async () => (await H.call("GET", `/api/prs/${pr.id}`)).body.headSha, { timeout: 15_000 }).toBe(headB);
      const statusOfB = page.waitForResponse(async (r) => {
        if (!r.url().endsWith(`/api/prs/${pr.id}/status`)) return false;
        const st = await r.json().catch(() => ({}));
        return st.headSha === headB && (st.checks ?? []).some((c: { name: string }) => c.name === "tests");
      });
      expect((await H.report({ commit: headB, name: "tests", status: "failed",
        annotations: [{ path: "src/long.ts", startLine: 21, level: "failure", message: "The changed line at the new head" }] })).status).toBe(201);
      releaseDiff();

      const changed = page.locator(".line.add").filter({ hasText: "export const line20 = 'changed';" });
      await expect(changed.locator(".ln").last(), "the page still shows the head it has, with that head's line numbers").toHaveText(/^20\D*$/);
      await expect(page.locator(".line.add").filter({ hasText: "export const inserted = true;" })).toHaveCount(0);
      await expect.poll(() => details, "the page asked for the PR again and is still waiting").toBeGreaterThan(1);
      await statusOfB;
      await expect(page.locator(".annotation"), "a finding for another head is not drawn on this one").toHaveCount(0);
      await expect(page.locator(".checks-pill"), "nor counted in its review bar").toHaveCount(0);

      await changed.locator(".ln").last().click();
      const composer = page.locator(".diff-scroll .composer");
      await composer.getByRole("textbox", { name: "Comment" }).fill("Written on the old version");
      await composer.getByRole("button", { name: "Comment now" }).click();
      await expect(composer, "the comment is refused, with the reason").toContainText("after the version you commented on");
      expect((await comments()).some((c) => c.body === "Written on the old version"), "nothing is saved against another head").toBe(false);
      await composer.getByRole("button", { name: "Cancel" }).click();

      await release();
      await expect(changed.locator(".ln").last(), "once the page has the new head, its numbers are the new head's").toHaveText(/^21\D*$/, { timeout: 15_000 });
      await expect(page.locator(".line.add").filter({ hasText: "export const inserted = true;" })).toBeVisible();
      const finding = page.locator(".annotation.level-failure");
      await expect(finding).toContainText("The changed line at the new head");
      expect(await lineAbove(finding), "the finding sits under the line it was reported on").toContain("export const line20 = 'changed';");

      await changed.locator(".ln").last().click();
      await composer.getByRole("textbox", { name: "Comment" }).fill("Why a string here?");
      await composer.getByRole("button", { name: "Comment now" }).click();
      await expect.poll(async () => {
        const c = (await comments()).find((x) => x.body === "Why a string here?");
        return c && [c.filePath, c.line, c.side, c.commitSha];
      }, { message: "the comment is saved on the line it was written under, at the head on screen" }).toEqual(["src/long.ts", 21, "RIGHT", headB]);
      expect(headA).not.toBe(headB);
    } finally {
      await release();
    }
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("change page: checks for the current head, findings in its diff, a save marks them earlier", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    const CH = "/api/repos/atlas/changes";
    let c = (await H.call("POST", CH, { title: "Add map limits" })).body;
    const saveOps = async (content: string) => {
      const r = await H.call("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: randomBytes(6).toString("hex"), operations: [{ op: "put", path: "src/app.ts", content }] });
      expect(r.status).toBeLessThan(300);
      c = r.body.change;
      return c.head as string;
    };
    const first = await saveOps("export const version = 2;\nexport const name = \"atlas\";\nexport const maxMaps = 10;\nexport const maxLayers = 5;\n");
    await page.goto(`${H.url}/repos/atlas/changes/${c.id}`);
    const section = page.getByRole("region", { name: "Checks" });
    await expect(section).toContainText("No checks on this head yet.");
    await marker(page);

    expect((await H.report(failing(first))).status).toBe(201);
    await expect(section).toContainText("tests");
    await expect(section).toContainText("failed");
    await expect(section).toContainText("2 in diff");
    await expect(page.locator(".annotation")).toHaveCount(2);
    await expect(page.locator(".annotation.level-failure")).toContainText("The bumped version has no test");
    expect(await kept(page), "the report arrived without a reload").toBe("kept");

    await saveOps("export const version = 2;\nexport const name = \"atlas\";\nexport const maxMaps = 10;\nexport const maxLayers = 6;\n");
    await page.reload();
    await expect(page.getByText("export const maxLayers = 6;")).toBeVisible();
    await expect(section).toContainText("No checks on this head yet.");
    await expect(section).toContainText("Earlier heads, not this one:");
    await expect(section.locator(".check-row.earlier")).toContainText(`on ${first.slice(0, 7)}, 1 head ago · 2 findings there`);
    await expect(page.locator(".annotation")).toHaveCount(0);
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("branch protection: an administrator requires checks, the merge dialog names the missing ones and a passing report makes Merge available live", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    await page.goto(`${H.url}/repos/atlas/branches`);
    const mainRow = page.getByRole("list", { name: "Branches" }).getByRole("listitem").filter({ has: page.getByRole("link", { name: "main", exact: true }) });
    await mainRow.getByRole("button", { name: "Protect…" }).click();
    const form = page.getByRole("form", { name: "New protection rule" });
    await form.getByLabel("Required approvals").fill("0");
    await form.getByLabel("Required checks").fill("tests, lint");
    await form.getByRole("button", { name: "Protect" }).click();
    await expect(page.getByRole("list", { name: "Protection rules" })).toContainText("checks tests, lint passed");
    const rules = (await H.session("GET", "/api/repos/atlas/protections")) as { requiredChecks: string[] }[];
    expect(rules.map((r) => r.requiredChecks)).toEqual([["tests", "lint"]]);

    H.git("checkout", "-qb", "feature/checked");
    const head = H.push({ "src/app.ts": "export const version = 2;\nexport const name = \"atlas\";\n" }, "Bump the version", "feature/checked");
    const pr = (await H.session("POST", "/api/prs", { repo: "atlas", title: "Bump the version", headRef: "feature/checked", baseRef: "main" })) as { id: number };
    await page.goto(`${H.url}/prs/${pr.id}`);
    await marker(page);
    await page.locator(".review-bar").getByRole("button", { name: /^Merge/ }).click();
    const dialog = page.getByRole("dialog", { name: "Merge into main" });
    const required = dialog.getByRole("list", { name: "Required checks", exact: true });
    await expect(dialog).toContainText("main's protection rule requires 2 checks; as last reported, 2 of 2 not passed:");
    await expect(required.getByRole("listitem")).toHaveText(["tests no result reported", "lint no result reported"]);
    const merge = dialog.getByRole("button", { name: "Merge", exact: true });
    await expect(merge).toBeDisabled();
    await expect(required.getByRole("listitem")).toHaveText(["tests no result reported", "lint no result reported"]);

    expect((await H.report({ commit: head, name: "tests", status: "failed" })).status).toBe(201);
    await expect(required.getByRole("listitem")).toHaveText([`tests failed (${head.slice(0, 7)})`, "lint no result reported"]);
    expect((await H.report({ commit: head, name: "tests", status: "passed" })).status).toBe(201);
    expect((await H.report({ commit: head, name: "lint", status: "passed" })).status).toBe(201);
    await expect(dialog).toContainText("main's protection rule requires 2 checks; as last reported, each passed:");
    await expect(required.getByRole("listitem")).toHaveText([`tests passed (${head.slice(0, 7)})`, `lint passed (${head.slice(0, 7)})`]);
    await expect(merge).toBeEnabled();
    expect(await kept(page), "the reports arrived without a reload").toBe("kept");
    await page.keyboard.press("Escape");
    await page.locator(".review-bar .checks-pill").click();
    await expect(page.getByRole("dialog", { name: "Checks" }).locator(".check-line"), "a pull request without a change marks no row required or optional").toHaveText([/^lint\s*passed$/, /^tests\s*passed$/]);
    await page.keyboard.press("Escape");
    await page.locator(".review-bar").getByRole("button", { name: /^Merge/ }).click();
    await merge.click();
    await expect.poll(async () => ((await H.session("GET", `/api/prs/${pr.id}`)) as { state: string }).state).toBe("merged");
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("change page and land dialog: a change waits for its required checks, and a passing report makes it ready to land live", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    await H.session("POST", "/api/repos/atlas/protections", { pattern: "main", requirePullRequest: false, requiredApprovals: 0, requiredChecks: ["tests"] });
    const CH = "/api/repos/atlas/changes";
    let c = (await H.call("POST", CH, { title: "Bump the version" })).body;
    const saved = await H.call("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: randomBytes(6).toString("hex"), operations: [{ op: "put", path: "src/app.ts", content: "export const version = 3;\n" }] });
    c = saved.body.change;
    await page.goto(`${H.url}/repos/atlas/changes/${c.id}`);
    await marker(page);
    await expect(page.locator("[data-standing]")).toHaveText(/Waiting for required checks/);
    await expect(page.getByTestId("standing")).toContainText("main's protection rule requires checks that haven't passed on this version");
    const standing = page.locator(".ch-standing").getByRole("list", { name: "Required checks", exact: true });
    await expect(standing.getByRole("listitem")).toHaveText(["tests no result reported"]);

    await expect(page.getByRole("button", { name: "Land…" }), "the land action looks the same whatever was reported").not.toHaveClass(/primary/);
    await page.getByRole("button", { name: "Land…" }).click();
    const panel = page.getByRole("form", { name: "Land this change" });
    await expect(panel).toContainText("The last status read reported blockers for this version; Unbottle checks again when you land and refuses while any remain.");
    await expect(panel.getByRole("list", { name: "Required checks", exact: true }).getByRole("listitem")).toHaveText(["tests no result reported"]);
    await panel.getByRole("button", { name: "Land on main" }).click();
    await expect(panel.getByRole("alert")).toHaveText("Not landed. Its protection rule requires checks that haven't passed on this version (listed below). main was not changed.");
    await expect(panel.getByRole("list", { name: "Required checks not passed" }).getByRole("listitem")).toHaveText(["tests no result reported"]);

    expect((await H.report({ commit: c.head, name: "tests", status: "running" })).status).toBe(201);
    await expect(standing.getByRole("listitem")).toHaveText([`tests still running (${String(c.head).slice(0, 7)})`]);
    expect((await H.report({ commit: c.head, name: "tests", status: "passed" })).status).toBe(201);
    await expect(page.locator("[data-standing]")).toHaveText(/No blockers reported/);
    await expect(page.locator("[data-standing]"), "a report of no blockers is not shown as a clearance").toHaveCSS("background-color", "rgba(0, 0, 0, 0)");
    await expect(page.locator(".ch-standing")).toContainText("main's protection rule requires 1 check; as last reported, it passed:");
    await expect(standing.getByRole("listitem")).toHaveText([`tests passed (${String(c.head).slice(0, 7)})`]);
    expect(await kept(page), "the reports arrived without a reload").toBe("kept");
    await panel.getByRole("button", { name: "Close" }).click();
    await expect(page.getByRole("button", { name: "Land…" })).not.toHaveClass(/primary/);
    await page.getByRole("button", { name: "Land…" }).click();
    await expect(panel).toContainText("The last status read reported no blockers for this version; Unbottle checks again when you land.");
    await expect(panel.getByRole("list", { name: "Required checks", exact: true })).toHaveCount(0);
    await expect(panel.getByRole("button", { name: "Land on main" }), "the confirmation looks the same whatever was reported").not.toHaveClass(/primary/);
    const landing = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith(`/changes/${c.id}/land`));
    await panel.getByRole("button", { name: "Land on main" }).click();
    expect((await landing).postDataJSON(), "the land is bound to the version the page showed").toEqual({ expectedHead: c.head });
    await expect(page.getByRole("status").filter({ hasText: "Landed on main" })).toBeVisible();
    await expect(page.locator(".ch-head .ch-state"), "green is kept for the landed outcome").toHaveCSS("background-color", "rgba(46, 160, 67, 0.12)");
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("change page: conflicting files and required checks each sit under their own heading, and either one alone shows as it did", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    const CH = "/api/repos/atlas/changes";
    const make = async (title: string, path: string, content: string) => {
      const c = (await H.call("POST", CH, { title })).body;
      return (await H.call("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: randomBytes(6).toString("hex"), operations: [{ op: "put", path, content }] })).body.change as { id: string; head: string };
    };
    const standingParts = () => page.locator(".ch-standing > *").evaluateAll((els) => els.map((e) => e.className));
    const conflicting = await make("Bump the version to 3", "src/app.ts", "export const version = 3;\n");
    H.push({ "src/app.ts": "export const version = 4;\nexport const name = \"atlas\";\n" }, "Bump the version to 4");

    await page.goto(`${H.url}/repos/atlas/changes/${conflicting.id}`);
    await expect(page.locator("[data-standing]")).toHaveText(/Conflicts with main/);
    await expect(page.getByTestId("standing")).toContainText("conflicts with main in 1 file.");
    expect(await standingParts(), "a conflict alone: the sentence, then its files").toEqual(["ch-sentence", "ch-conflicts"]);
    await expect(page.getByLabel("Conflicting paths").getByRole("listitem")).toHaveText(["src/app.ts"]);
    await expect(page.locator(".ch-standing")).not.toContainText("Conflicts with main in");

    await H.session("POST", "/api/repos/atlas/protections", { pattern: "main", requirePullRequest: false, requiredApprovals: 0, requiredChecks: ["tests"] });
    await page.reload();
    await expect(page.getByTestId("standing")).toContainText("conflicts with main in 1 file, but main's protection rule requires checks that haven't passed on this version.");
    expect(await standingParts(), "both: the conflicting files under their heading, then the required checks under theirs").toEqual(["ch-sentence", "ch-conflict-group", "required-checks"]);
    const conflictGroup = page.locator(".ch-conflict-group");
    await expect(conflictGroup.locator("p")).toHaveText("Conflicts with main in 1 file:");
    await expect(conflictGroup.getByRole("listitem")).toHaveText(["src/app.ts"]);
    const checksGroup = page.locator(".ch-standing .required-checks");
    await expect(checksGroup.locator("p")).toHaveText("main's protection rule requires 1 check; as last reported, 1 of 1 not passed:");
    await expect(checksGroup.getByRole("listitem")).toHaveText(["tests no result reported"]);
    await expect(page.locator(".ch-standing").getByRole("listitem")).toHaveCount(2);

    expect((await H.report({ commit: conflicting.head, name: "tests", status: "passed" })).status).toBe(201);
    await page.reload();
    await expect(page.getByTestId("standing")).toContainText("conflicts with main in 1 file.");
    await expect(page.locator(".ch-standing .required-checks p")).toHaveText("main's protection rule requires 1 check; as last reported, it passed:");
    expect(await standingParts(), "a conflict alone, with every required check passed: as before, the checks then the files").toEqual(["ch-sentence", "required-checks", "ch-conflicts"]);
    await expect(page.locator(".ch-standing")).not.toContainText("Conflicts with main in");

    const clean = await make("Add a README line", "README.md", "# Atlas\n\nMaps.\n");
    await page.goto(`${H.url}/repos/atlas/changes/${clean.id}`);
    await expect(page.locator("[data-standing]")).toHaveText(/Waiting for required checks/);
    expect(await standingParts(), "checks alone: the sentence, then the required checks").toEqual(["ch-sentence", "required-checks"]);
    await expect(page.locator(".ch-standing .required-checks p")).toHaveText("main's protection rule requires 1 check; as last reported, 1 of 1 not passed:");
    await expect(page.getByLabel("Conflicting paths")).toHaveCount(0);
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("a reviewed change: the land dialog names its required checks, and a pass on the captured revision makes Land available live", async ({ browser }, info) => {
  plain.setTimeout(120_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    await H.session("POST", "/api/repos/atlas/protections", { pattern: "main", requiredApprovals: 0, requiredChecks: ["tests"] });
    const CH = "/api/repos/atlas/changes";
    let c = (await H.call("POST", CH, { title: "Reviewed bump" })).body;
    c = (await H.call("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: randomBytes(6).toString("hex"), operations: [{ op: "put", path: "src/app.ts", content: "export const version = 4;\n" }] })).body.change;
    const review = (await H.call("POST", `${CH}/${c.id}/review`, { expectedHead: c.head })).body as { pr: number; revision: { id: string } };
    await page.goto(`${H.url}/prs/${review.pr}`);
    await marker(page);
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const dialog = page.getByRole("dialog", { name: "Land on main" });
    const required = dialog.getByRole("list", { name: "Required checks", exact: true });
    await expect(required.getByRole("listitem")).toHaveText(["tests no result reported"]);
    const land = dialog.getByRole("button", { name: "Land on main" });
    await expect(land).toBeDisabled();
    expect((await H.report({ commit: c.head, name: "tests", status: "failed" })).status).toBe(201);
    await expect(required.getByRole("listitem")).toHaveText([`tests failed (${String(c.head).slice(0, 7)})`]);
    expect((await H.report({ commit: review.revision.id, name: "tests", status: "passed" })).status).toBe(201);
    await expect(required.getByRole("listitem")).toHaveText([`tests passed (${review.revision.id.slice(0, 7)})`]);
    await expect(dialog).toContainText("main's protection rule requires 1 check; as last reported, it passed:");
    await expect(land).toBeEnabled();
    expect(await kept(page), "the report arrived without a reload").toBe("kept");
    const prHead = ((await H.session("GET", `/api/prs/${review.pr}`)) as { headSha: string }).headSha;
    await expect(dialog).toContainText(`The status read for ${prHead.slice(0, 7)} reported no blockers; Unbottle checks again when you land.`);
    await expect(page.locator(".review-bar").getByRole("button", { name: "Land…" }), "Land stays neutral when nothing was reported blocking").not.toHaveClass(/merge-btn/);
    await expect(land, "the enabled confirmation is not styled as a clearance").not.toHaveClass(/primary/);

    expect((await H.report({ commit: review.revision.id, name: "lint", status: "failed" })).status).toBe(201);
    await page.keyboard.press("Escape");
    const pill = page.locator(".review-bar .checks-pill");
    await expect(pill).toContainText("1 failing");
    await pill.click();
    const checks = page.getByRole("dialog", { name: "Checks" });
    await expect(checks.locator(".check-line"), "the rule's names mark required and optional rows of the same status").toHaveText([/^lint\s*failed\s*optional$/, /^tests\s*passed\s*required$/]);
    await page.keyboard.press("Escape");
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    await expect(dialog).toContainText(`The status read for ${prHead.slice(0, 7)} reported no blockers`);
    const landing = page.waitForRequest((r) => r.method() === "POST" && r.url().endsWith(`/api/prs/${review.pr}/merge`));
    await land.click();
    expect((await landing).postDataJSON(), "the land is bound to the revision on screen").toEqual({ method: "land", expectedHeadSha: prHead });
    await expect.poll(async () => (await H.call("GET", `${CH}/${c.id}`)).body.state).toBe("landed");
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

plain("a merge or land refused for required checks lists each check and reads the status again, even when the dialog missed the report", async ({ browser }, info) => {
  plain.setTimeout(150_000);
  const H = await hosted(info, browser);
  try {
    const { page } = H;
    await H.session("POST", "/api/repos/atlas/protections", { pattern: "main", requiredApprovals: 0, requiredChecks: ["tests", "lint"] });
    await page.route("**/api/events", (route) => route.abort());

    H.git("checkout", "-qb", "feature/stale");
    const head = H.push({ "src/app.ts": "export const version = 5;\n" }, "Bump to five", "feature/stale");
    const pr = (await H.session("POST", "/api/prs", { repo: "atlas", title: "Bump to five", headRef: "feature/stale", baseRef: "main" })) as { id: number };
    for (const name of ["tests", "lint"]) expect((await H.report({ commit: head, name, status: "passed" })).status).toBe(201);
    await page.goto(`${H.url}/prs/${pr.id}`);
    await page.locator(".review-bar").getByRole("button", { name: /^Merge/ }).click();
    const dialog = page.getByRole("dialog", { name: "Merge into main" });
    const required = dialog.getByRole("list", { name: "Required checks", exact: true });
    await expect(required.getByRole("listitem")).toHaveText([`tests passed (${head.slice(0, 7)})`, `lint passed (${head.slice(0, 7)})`]);
    expect((await H.report({ commit: head, name: "tests", status: "failed" })).status).toBe(201);
    await expect(required.getByRole("listitem")).toHaveText([`tests passed (${head.slice(0, 7)})`, `lint passed (${head.slice(0, 7)})`]);
    await dialog.getByRole("button", { name: "Merge", exact: true }).click();
    await expect(dialog.getByRole("alert")).toHaveText("Nothing was merged: required checks are not met.");
    await expect(dialog.getByRole("list", { name: "Required checks not passed" }).getByRole("listitem")).toHaveText([`tests failed (${head.slice(0, 7)})`]);
    await expect(required.getByRole("listitem")).toHaveText([`tests failed (${head.slice(0, 7)})`, `lint passed (${head.slice(0, 7)})`]);
    await page.keyboard.press("Escape");

    const CH = "/api/repos/atlas/changes";
    let c = (await H.call("POST", CH, { title: "Reviewed and stale" })).body;
    c = (await H.call("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: randomBytes(6).toString("hex"), operations: [{ op: "put", path: "src/app.ts", content: "export const version = 6;\n" }] })).body.change;
    const review = (await H.call("POST", `${CH}/${c.id}/review`, { expectedHead: c.head })).body as { pr: number; revision: { id: string } };
    const rev = review.revision.id.slice(0, 7);
    for (const name of ["tests", "lint"]) expect((await H.report({ commit: review.revision.id, name, status: "passed" })).status).toBe(201);
    await page.goto(`${H.url}/prs/${review.pr}`);
    await page.locator(".review-bar").getByRole("button", { name: "Land…" }).click();
    const land = page.getByRole("dialog", { name: "Land on main" });
    const landList = land.getByRole("list", { name: "Required checks", exact: true });
    await expect(landList.getByRole("listitem")).toHaveText([`tests passed (${rev})`, `lint passed (${rev})`]);
    expect((await H.report({ commit: review.revision.id, name: "lint", status: "failed" })).status).toBe(201);
    await land.getByRole("button", { name: "Land on main" }).click();
    await expect(land.getByRole("alert")).toHaveText("Not landed. Its protection rule requires checks that haven't passed on this version (listed below). main was not changed.");
    await expect(land.getByRole("list", { name: "Required checks not passed" }).getByRole("listitem")).toHaveText([`lint failed (${rev})`]);
    await expect(landList.getByRole("listitem")).toHaveText([`tests passed (${rev})`, `lint failed (${rev})`]);
    expect(H.errors).toEqual([]);
  } finally {
    await H.close();
  }
});

linked("a GitHub-linked repository shows GitHub's checks and Unbottle's together, each labelled", async ({ app, page }) => {
  await app.signIn(page);
  const pr = await app.createPR(page);
  await app.api(page, "POST", "/api/repos/project/checks", { commit: app.head, name: "review/agent", status: "neutral", summary: "Read the greeting change", agent: "qa-bot" });
  await page.goto(`${app.url}/prs/${pr.id}`);
  await page.locator(".checks-pill").click();
  const pop = page.getByRole("dialog", { name: "Checks" });
  const ours = pop.locator(".check-row").filter({ hasText: "review/agent" });
  await expect(ours.locator(".tag").first()).toHaveText("Unbottle");
  const theirs = pop.locator(".check-row").filter({ hasNotText: "review/agent" });
  expect(await theirs.count()).toBeGreaterThan(0);
  for (const row of await theirs.all()) await expect(row.locator(".tag").first()).toHaveText("GitHub");
});

