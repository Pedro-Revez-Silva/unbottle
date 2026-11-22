import { test, expect, type Browser, type BrowserContextOptions, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

const phone = { viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true };
const scale = Number(process.env.UNBOTTLE_CHANGES_SCALE || 1000);
const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `changes-${name}.png`), fullPage: true });
};

type Change = { id: string; head: string; base: string; state: string; landedCommit?: string; status?: { blockers: string[]; landable: boolean; conflicts: string[] } };
type Agent = { token: string; call: <T = Change>(method: string, path: string, body?: unknown) => Promise<T>; raw: (method: string, path: string, body?: unknown) => Promise<{ status: number; body: any }> };

async function server(info: TestInfo, { changes = true } = {}) {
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
    ...(changes ? { UNBOTTLE_CHANGES: "on" } : {}),
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const s = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(s.child);
    return s;
  };
  await launch("unbottle-fakegh", ["-addr", github.slice(7)], "github.log").ready(`${github}/api/v3/user`);
  await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
    "-member", "user_alice=alice@acme.example:org_acme01:member:Alice Example",
    "-member", "user_bob=bob@acme.example:org_acme01:member:Bob Example",
    "-member", "user_dave=dave@acme.example:org_acme01:member:Dave Example",
    "-member", "user_erin=erin@acme.example:org_acme01:member:Erin Example"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
  await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);
  const errors: string[] = [];
  const session = async (page: Page, method: string, path: string, data?: unknown) => {
    const me = await (await page.request.get(`${url}/api/me`)).json();
    const res = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
    if (!res.ok()) throw new Error(`${method} ${path}: ${res.status()} ${await res.text()}`);
    return res.status() === 204 ? undefined : res.json();
  };
  const agent = (token: string): Agent => {
    const raw = async (method: string, path: string, body?: unknown) => {
      const res = await fetch(`${url}${path}`, {
        method, headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : { "Content-Type": "application/json" }) },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const text = await res.text();
      let parsed: any = {};
      try { parsed = JSON.parse(text); } catch { parsed = { text }; }
      return { status: res.status, body: parsed };
    };
    return {
      token, raw,
      async call(method, path, body) {
        const r = await raw(method, path, body);
        if (r.status >= 400) throw new Error(`${method} ${path}: ${r.status} ${JSON.stringify(r.body)}`);
        return r.body;
      },
    };
  };
  return {
    url, work, errors,
    async open(b: Browser, email: string, context: BrowserContextOptions = {}) {
      const page = await (await b.newContext({ viewport: { width: 1440, height: 900 }, ...context })).newPage();
      page.on("pageerror", (e) => errors.push(e.message));
      await page.goto(url);
      await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
      await page.getByRole("button", { name: email }).click();
      await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
      return page;
    },
    session,
    async agent(page: Page) {
      const t = await session(page, "POST", "/api/tokens", { name: `agent-${randomBytes(3).toString("hex")}` }) as { token: string };
      return agent(t.token);
    },
    git(token: string, ...args: string[]) {
      return execFileSync("git", ["-C", work, "-c", "credential.helper=", "-c", 'credential.helper=!f() { echo username=unbottle; echo "password=$FIXTURE_TOKEN"; }; f', ...args], {
        env: { ...env, FIXTURE_TOKEN: token }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
      }).trim();
    },
    async close() {
      for (const child of children.reverse()) await stop(child);
    },
  };
}
type Server = Awaited<ReturnType<typeof server>>;

type World = { S: Server; alice: Page; bob: Page; dave: Page; erin: Page; a: Agent; b: Agent; base: string; push: (files: Record<string, string>, message: string, branch?: string) => string };

async function world(S: Server, browser: Browser, context: BrowserContextOptions = {}): Promise<World> {
  const bob = await S.open(browser, "bob@acme.example");
  const dave = await S.open(browser, "dave@acme.example");
  const erin = await S.open(browser, "erin@acme.example");
  const alice = await S.open(browser, "alice@acme.example", context);
  await S.session(alice, "POST", "/api/repos/native", { name: "atlas" });
  const access = await S.session(alice, "GET", "/api/repos/atlas/access") as { members: { userId: number; email?: string }[] };
  const id = (email: string) => access.members.find((m) => m.email === email)!.userId;
  await S.session(alice, "PUT", `/api/repos/atlas/access/grants/${id("bob@acme.example")}`, { permission: "write" });
  await S.session(alice, "PUT", `/api/repos/atlas/access/grants/${id("dave@acme.example")}`, { permission: "read" });
  const a = await S.agent(alice);
  const b = await S.agent(bob);
  const info = await S.session(alice, "GET", "/api/repos/atlas") as { clone: { http: string } };
  S.git(a.token, "init", "-q", "-b", "main");
  S.git(a.token, "remote", "add", "unbottle", info.clone.http);
  const push = (files: Record<string, string>, message: string, branch = "main") => {
    for (const [p, content] of Object.entries(files)) {
      mkdirSync(dirname(resolve(S.work, p)), { recursive: true });
      writeFileSync(resolve(S.work, p), content);
    }
    S.git(a.token, "add", "-A");
    S.git(a.token, "-c", "commit.gpgsign=false", "commit", "-qm", message);
    S.git(a.token, "push", "-q", "unbottle", `HEAD:${branch}`);
    return S.git(a.token, "rev-parse", "HEAD");
  };
  const base = push({
    "README.md": "# Atlas\n\nMaps for the team.\n",
    "src/app.ts": "export const version = 1;\nexport const name = \"atlas\";\n",
    "src/old.ts": "export const legacy = true;\n",
    "docs/guide.md": Array.from({ length: 40 }, (_, i) => `Guide line ${i + 1}`).join("\n") + "\n",
  }, "Initial atlas");
  return { S, alice, bob, dave, erin, a, b, base, push };
}

const CH = "/api/repos/atlas/changes";
let keys = 0;

async function create(ag: Agent, title: string, extra: Record<string, unknown> = {}) {
  return ag.call<Change>("POST", CH, { title, ...extra });
}
async function save(ag: Agent, c: Change, ops: Record<string, unknown>[]) {
  const r = await ag.call<{ change: Change }>("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: `k${++keys}-${randomBytes(4).toString("hex")}`, operations: ops });
  return r.change;
}
const put = (path: string, content: string) => ({ op: "put", path, content });
const del = (path: string) => ({ op: "delete", path });
async function land(ag: Agent, c: Change) {
  return ag.call<{ change: Change; commit: string }>("POST", `${CH}/${c.id}/land`, { expectedHead: c.head });
}

async function noPageOverflow(page: Page) {
  const [inner, scroll] = await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth]);
  expect(scroll, "the page itself never scrolls sideways").toBeLessThanOrEqual(inner);
}

const row = (page: Page, title: string) => page.getByRole("listitem").filter({ has: page.locator(".ch-title", { hasText: new RegExp(`^${title}$`) }) });

async function seedStates(w: World) {
  const ready = await save(w.b, await create(w.b, "Add the ready doc"), [put("docs/ready.md", "ready\n")]);
  const conflicting = await save(w.b, await create(w.b, "Rename the product"), [put("README.md", "# Atlas Pro\n")]);
  const first = (await land(w.a, await save(w.a, await create(w.a, "Retitle the readme"), [put("README.md", "# The Atlas\n")]))).change;
  const empty = await create(w.b, "Nothing here yet");
  const left = await save(w.b, await create(w.b, "Share the map loader"), [put("src/map.ts", "export const map = 1;\n")]);
  const right = await save(w.a, await create(w.a, "Tune the map loader"), [put("src/map.ts", "export const map = 2;\n")]);
  w.push({ "docs/release.md": "release\n" }, "Release branch", "release");
  await w.S.session(w.alice, "POST", "/api/repos/atlas/protections", { pattern: "release", requiredApprovals: 1 });
  const protectedChange = await save(w.b, await create(w.b, "Patch the release", { target: "release" }), [put("docs/patch.md", "patch\n")]);
  return { ready, conflicting, first, empty, left, right, protectedChange };
}

test("changes view: states in words, overlaps on both rows and by file, target picker, filters", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const s = await seedStates(w);
    const index = await w.a.call<any>("GET", `${CH}?view=index&target=main`);
    const blockers = Object.fromEntries(index.changes.map((c: any) => [c.title, c.status.blockers.join(",")]));
    expect(blockers).toEqual({
      "Add the ready doc": "", "Rename the product": "conflict", "Nothing here yet": "nothing_to_land",
      "Share the map loader": "", "Tune the map loader": "",
    });

    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas`);
    await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Changes" }).click();
    await expect(page).toHaveURL(/\/repos\/atlas\/changes$/);
    const summary = page.getByLabel("Summary");
    await expect(summary).toContainText("5 open on main");
    await expect(summary).toContainText("2 cannot land right now");
    await expect(summary).toContainText("1 landed in the last hour");
    await expect(summary).toContainText("Live");
    await expect(row(page, "Add the ready doc")).toContainText("Ready to land");
    await expect(row(page, "Rename the product")).toContainText("Conflicts with main");
    await expect(row(page, "Nothing here yet")).toContainText("Nothing to land yet");
    await expect(row(page, "Add the ready doc")).toContainText("1 file");
    await expect(row(page, "Add the ready doc")).toContainText("no overlaps");
    await expect(row(page, "Add the ready doc")).toContainText("Bob Example");
    for (const t of ["Share the map loader", "Tune the map loader"]) await expect(row(page, t)).toContainText("overlaps 1 change");
    await shot(page, "desktop-list");
    const titles = await page.locator(".ch-title").allTextContents();
    expect(titles[0], "the most recently saved change is first").toBe("Tune the map loader");
    await expect(page.getByLabel("Recently landed changes")).toContainText("Retitle the readme");
    const commitLink = page.getByLabel("Recently landed changes").getByRole("link", { name: `Commit ${s.first.landedCommit!.slice(0, 7)} in history` });
    expect(await commitLink.getAttribute("href")).toBe(`/repos/atlas/history?rev=${s.first.landedCommit}`);

    await page.getByRole("button", { name: /^By file/ }).click();
    const files = page.getByLabel("Files touched by more than one change");
    await expect(files.locator(".ch-file")).toHaveCount(1);
    await expect(files).toContainText("src/map.ts");
    await expect(files).toContainText("2 changes");
    await expect(files.getByRole("link", { name: /Share the map loader/ })).toBeVisible();
    await expect(files.getByRole("link", { name: /Tune the map loader/ })).toBeVisible();
    await shot(page, "desktop-by-file");
    await page.getByRole("button", { name: /^Changes/ }).click();

    await page.getByLabel("Target branch").selectOption("release");
    await expect(row(page, "Patch the release")).toContainText("Blocked by branch protection");
    await expect(summary).toContainText("1 open on release");
    await expect(page.locator(".ch-title")).toHaveText(["Patch the release"]);
    await page.getByLabel("Target branch").selectOption("main");
    await expect(summary).toContainText("5 open on main");

    const group = page.getByRole("group", { name: "Show" });
    await group.getByRole("button", { name: /^Mine/ }).click();
    await expect(page.locator(".ch-title")).toHaveText(["Tune the map loader"]);
    await group.getByRole("button", { name: /^Cannot land/ }).click();
    await expect(page.locator(".ch-title")).toHaveText(["Nothing here yet", "Rename the product"]);
    await group.getByRole("button", { name: /^Overlapping/ }).click();
    await expect(page.locator(".ch-title")).toHaveText(["Tune the map loader", "Share the map loader"]);
    await group.getByRole("button", { name: /^All/ }).click();
    await page.getByLabel("Filter by title or path").fill("docs/ready");
    await expect(page.locator(".ch-title")).toHaveText(["Add the ready doc"]);
    await page.getByLabel("Filter by title or path").fill("MAP LOADER");
    await expect(page.locator(".ch-title")).toHaveText(["Tune the map loader", "Share the map loader"]);
    await page.getByLabel("Filter by title or path").fill("no such thing");
    await expect(page.getByText("No open changes match")).toBeVisible();
    await page.getByRole("button", { name: "Clear filters" }).click();
    await expect(page.locator(".ch-title")).toHaveCount(5);

    const many = Array.from({ length: 51 }, (_, i) => put(`docs/atlas/sheet-${String(i).padStart(2, "0")}.md`, `sheet ${i}\n`));
    await save(w.b, await create(w.b, "Draw every sheet"), many);
    await expect(page.locator(".ch-title")).toHaveCount(6, { timeout: 12_000 });
    await page.getByLabel("Filter by title or path").fill("sheet-50");
    await expect(page.locator(".ch-title"), "a path past the ones the index lists is still found").toHaveText(["Draw every sheet"]);
    await page.getByLabel("Filter by title or path").fill("");
    await save(w.b, await create(w.b, "Back up the map loader"), [put("src/map.ts.backup", "export const map = 0;\n")]);
    await expect(page.locator(".ch-title")).toHaveCount(7, { timeout: 12_000 });
    await page.getByRole("button", { name: /^By file/ }).click();
    await page.getByLabel("Filter by path").fill("map.ts");
    await expect(page.getByLabel("Files touched by more than one change").locator(".ch-path")).toHaveText(["src/map.ts"]);
    await page.getByLabel("Files touched by more than one change").getByRole("button", { name: "List all 2" }).click();
    await expect(page.getByLabel("Filter by title or path")).toHaveValue("");
    await expect(page.getByRole("status").filter({ hasText: "Changes touching" })).toContainText("Changes touching src/map.ts · 2");
    await expect(page.locator(".ch-title"), "exactly the changes touching that path, not src/map.ts.backup").toHaveText(["Tune the map loader", "Share the map loader"]);
    await page.getByRole("button", { name: "Show all" }).click();
    await expect(page.locator(".ch-title")).toHaveCount(7);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("By file reaches every shared path, past the first page and through ties and long names", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const long = `docs/${"W".repeat(200)}.md`;
    const ops = [put("a", "x\n"), put(long, "x\n"), ...Array.from({ length: 200 }, (_, i) => put(`${String(i).padStart(3, "0")}-a`, "x\n"))];
    await save(w.b, await create(w.b, "Touch them all"), ops);
    await save(w.a, await create(w.a, "Touch them too"), ops);
    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas/changes?by=file`);
    const list = page.getByLabel("Files touched by more than one change");
    await expect(list.locator(".ch-file")).toHaveCount(200);
    await expect(list.getByText("a", { exact: true })).toHaveCount(0);
    await page.getByRole("button", { name: "Show more paths" }).scrollIntoViewIfNeeded();
    await expect(list.locator(".ch-file")).toHaveCount(202);
    await expect(list.locator(".ch-path").nth(200)).toHaveText("a");
    await expect(list.locator(".ch-path").nth(201)).toHaveText(long);
    await expect(page.getByRole("button", { name: "Show more paths" })).toHaveCount(0);
    await page.goto(`${S.url}/repos/atlas/changes?by=file`);
    await page.getByLabel("Filter by path").fill("a");
    await expect(list.locator(".ch-file")).toHaveCount(200);
    await page.getByRole("button", { name: "Show more paths" }).click();
    await expect(list.locator(".ch-path").last(), "the one-letter path tied with 200 longer ones is reachable through its search").toHaveText("a");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

async function setHidden(page: Page, hidden: boolean) {
  await page.evaluate((h) => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => (h ? "hidden" : "visible") });
    Object.defineProperty(document, "hidden", { configurable: true, get: () => h });
    document.dispatchEvent(new Event("visibilitychange"));
  }, hidden);
}

test("a refresh that starts visible and finishes hidden asks nothing more until the tab is shown: list, By file and an exact path", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await save(w.b, await create(w.b, "Share the map loader"), [put("src/map.ts", "export const map = 1;\n")]);
    await save(w.a, await create(w.a, "Tune the map loader"), [put("src/map.ts", "export const map = 2;\n")]);
    const page = w.alice;
    const isIndex = (u: URL) => u.pathname.endsWith("/changes") && u.searchParams.get("view") === "index";
    const views = [
      { name: "list", path: "/repos/atlas/changes", ready: () => expect(row(page, "Tune the map loader")).toBeVisible(), follow: (u: URL) => u.searchParams.get("limit") === "5000" },
      { name: "By file", path: "/repos/atlas/changes?by=file", ready: () => expect(page.getByLabel("Files touched by more than one change")).toContainText("src/map.ts"), follow: (u: URL) => u.searchParams.get("limit") === "1" },
      { name: "exact path", path: "/repos/atlas/changes?path=src%2Fmap.ts", ready: () => expect(page.getByRole("status").filter({ hasText: "Changes touching" })).toContainText("· 2"), follow: (u: URL) => u.searchParams.get("path") === "src/map.ts" },
    ];
    for (const v of views) {
      await setHidden(page, false);
      await page.goto(`${S.url}${v.path}`);
      await v.ready();
      let release = () => {};
      const held = new Promise<void>((resolve) => (release = resolve));
      let caught = false;
      const full = (u: URL) => isIndex(u) && u.searchParams.get("limit") === "5000";
      await page.route(full, async (route) => {
        if (caught) return route.continue();
        caught = true;
        await held;
        await route.continue();
      });
      await expect.poll(() => caught, { message: `${v.name}: a scheduled refresh starts while visible`, timeout: 12_000 }).toBe(true);
      await setHidden(page, true);
      const sent: string[] = [];
      const listen = (r: { url: () => string }) => {
        const u = new URL(r.url());
        if (isIndex(u)) sent.push(u.search);
      };
      const answered = page.waitForResponse((r) => full(new URL(r.url())));
      page.on("request", listen);
      release();
      await answered;
      await page.waitForTimeout(7_000);
      expect(sent, `${v.name}: nothing is asked while hidden after the refresh finished`).toEqual([]);
      await setHidden(page, false);
      await expect.poll(() => sent.some((q) => v.follow(new URL(`http://x/c${q}`))), { message: `${v.name}: the skipped read goes once shown`, timeout: 12_000 }).toBe(true);
      page.off("request", listen);
      await page.unroute(full);
    }
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("changes view is live: a create, a save, a land and an abandon appear without a reload, and nothing polls while hidden", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const one = await create(w.b, "First live change");
    await page.goto(`${S.url}/repos/atlas/changes`);
    await expect(row(page, "First live change")).toContainText("Nothing to land yet");
    await page.evaluate(() => ((window as any).__sameDocument = true));
    const requests: string[] = [];
    const times: number[] = [];
    page.on("request", (r) => {
      if (!r.url().includes("/changes?view=index")) return;
      requests.push(r.url());
      if (new URL(r.url()).searchParams.get("limit") === "5000") times.push(Date.now());
    });

    await page.waitForResponse((r) => r.url().includes("/changes?view=index"));
    const sent = Date.now();
    const two = await create(w.b, "Second live change");
    for (let i = 0; i < 5; i++) await create(w.b, `Burst ${i}`).then((c) => w.b.call("POST", `${CH}/${c.id}/abandon`));
    await expect(row(page, "Second live change")).toBeVisible({ timeout: 7_000 });
    expect(Date.now() - sent, "a create shows within one refresh interval").toBeLessThan(7_000);
    const saved = await save(w.b, one, [put("docs/live.md", "live\n")]);
    await expect(row(page, "First live change")).toContainText("Ready to land", { timeout: 12_000 });
    await expect(row(page, "First live change")).toContainText("1 file");
    await expect(page.locator(".ch-title").first()).toHaveText("First live change");
    const landed = await land(w.b, saved);
    await expect(row(page, "First live change")).toHaveCount(0, { timeout: 7_000 });
    await expect(page.getByLabel("Recently landed changes")).toContainText("First live change");
    await expect(page.getByLabel("Recently landed changes").getByRole("link", { name: `Commit ${landed.commit.slice(0, 7)} in history` })).toBeVisible();
    await expect(page.getByLabel("Summary")).toContainText("1 landed in the last hour");
    await w.b.call("POST", `${CH}/${two.id}/abandon`);
    await expect(row(page, "Second live change")).toHaveCount(0);
    await expect(page.getByText("No open changes on main")).toBeVisible();
    expect(await page.evaluate(() => (window as any).__sameDocument), "no reload happened").toBe(true);
    expect(requests.length).toBeGreaterThan(1);
    expect(requests.some((u) => new URL(u).searchParams.has("since")), "every refresh asks for the whole index").toBe(false);
    const gaps = times.slice(1).map((t, i) => t - times[i]);
    expect(Math.min(...gaps), "refreshes stay 5 s apart at this size, even with a burst of events").toBeGreaterThan(4_800);

    await page.evaluate(() => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
      Object.defineProperty(document, "hidden", { configurable: true, get: () => true });
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await page.waitForTimeout(500);
    const before = requests.length;
    await create(w.b, "Made while hidden");
    await page.context().setOffline(true);
    await page.waitForTimeout(500);
    await page.context().setOffline(false);
    await page.waitForTimeout(8_000);
    expect(requests.length, "no index request while the tab is hidden, despite an event, a reconnect and a poll interval").toBe(before);
    await page.evaluate(() => {
      Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "visible" });
      Object.defineProperty(document, "hidden", { configurable: true, get: () => false });
      document.dispatchEvent(new Event("visibilitychange"));
    });
    await expect(row(page, "Made while hidden")).toBeVisible();
    expect(requests.length).toBeGreaterThan(before);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("change page: where it stands in each state, description, diff, overlaps, landed commit, and it follows saves without losing the diff's scroll", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const s = await seedStates(w);
    const page = w.alice;
    const sentence = page.getByTestId("standing");
    const open = async (c: Change) => {
      await page.goto(`${S.url}/repos/atlas/changes/${c.id}`);
      await expect(page.locator(".ch-page-title")).toBeVisible();
    };
    const short = (sha: string) => sha.slice(0, 7);
    const tip = w.S.git(w.a.token, "ls-remote", "unbottle", "refs/heads/main").split("\t")[0];

    await open(s.ready);
    await expect(page.locator(".ch-head")).toContainText("Ready to land");
    await expect(sentence).toHaveText(`Based on main at ${short(w.base)}; main has moved since (now ${short(tip)}); merges cleanly.`);
    await open(s.conflicting);
    await expect(page.locator(".ch-head")).toContainText("Conflicts with main");
    await expect(sentence).toHaveText(`Based on main at ${short(w.base)}; main has moved since (now ${short(tip)}); conflicts with main in 1 file.`);
    await expect(page.getByLabel("Conflicting paths")).toHaveText("README.md");
    await shot(page, "desktop-conflict");
    await open(s.empty);
    await expect(sentence).toHaveText(`Based on main at ${short(tip)}, its tip; merges cleanly, but it has nothing main doesn't already have.`);
    await expect(page.getByText("It changes no files yet.")).toBeVisible();
    await open(s.protectedChange);
    await expect(page.locator(".ch-head")).toContainText("Blocked by branch protection");
    await expect(sentence).toContainText("release's protection rule requires a pull request or approvals, so it can't land yet.");
    await open(s.first);
    await expect(sentence).toContainText(`Landed on main as ${short(s.first.landedCommit!)}`);
    expect(await sentence.getByRole("link", { name: short(s.first.landedCommit!) }).getAttribute("href")).toBe(`/repos/atlas/history?rev=${s.first.landedCommit}`);
    await sentence.getByRole("link", { name: short(s.first.landedCommit!) }).click();
    await expect(page).toHaveURL(new RegExp(`/repos/atlas/history\\?rev=${s.first.landedCommit}`));
    await expect(page.getByLabel("Commits").locator("li").first()).toContainText("Retitle the readme");

    await open(s.left);
    const overlaps = page.getByLabel("Changes touching the same files");
    await expect(overlaps).toContainText("Tune the map loader");
    await expect(overlaps).toContainText("src/map.ts");
    await overlaps.getByRole("link", { name: "Tune the map loader" }).click();
    await expect(page).toHaveURL(new RegExp(`/changes/${s.right.id}$`));
    await expect(page.getByLabel("Changes touching the same files")).toContainText("Share the map loader");

    const guide = Array.from({ length: 40 }, (_, i) => `Guide line ${i + 1}${i === 0 ? " (revised)" : ""}`).join("\n") + "\n";
    const page2 = Array.from({ length: 40 }, (_, i) => `New page line ${i + 1}`).join("\n") + "\n";
    let reshape = await create(w.b, "Reshape the docs", { description: "Moves the **guide** forward.\n\n- adds a page\n- drops `old.ts`\n\n<img src=x onerror=\"window.__pwned=1\">" });
    reshape = await save(w.b, reshape, [put("docs/new.md", page2), put("docs/guide.md", guide), del("src/old.ts")]);
    await open(reshape);
    await expect(page.locator(".ch-desc strong")).toHaveText("guide");
    await expect(page.locator(".ch-desc li")).toHaveText(["adds a page", "drops old.ts"]);
    expect(await page.evaluate(() => (window as any).__pwned)).toBeUndefined();
    const diff = page.getByLabel("Diff");
    await expect(diff.locator(".diff-stats")).toContainText("3 files");
    await shot(page, "desktop-change");
    const scroller = diff.locator(".diff-scroll");
    await expect(diff.locator(".file-row", { hasText: "docs/guide.md" }).locator(".file-status")).toHaveText("M");
    await expect(diff.locator(".line.del", { hasText: /^1\s*-Guide line 1$/ })).toBeVisible();
    await expect(diff.locator(".line.add", { hasText: "Guide line 1 (revised)" })).toBeVisible();
    await expect(diff.locator(".file-row", { hasText: "docs/new.md" }).locator(".file-status")).toHaveText("A");
    await expect(diff.locator(".line.add", { hasText: "New page line 1" }).first()).toBeVisible();
    await scroller.evaluate((el) => (el.scrollTop = el.scrollHeight));
    await expect(diff.locator(".file-row", { hasText: "src/old.ts" }).locator(".file-status")).toHaveText("D");
    await expect(diff.locator(".line.del", { hasText: "export const legacy = true;" })).toBeVisible();
    await expect(diff.getByText("Viewed")).toHaveCount(0);
    await expect(diff.getByText("Show viewed")).toHaveCount(0);
    await expect(diff.getByRole("button", { name: "Show 20 more lines above" })).toHaveCount(0);
    await expect(diff.locator(".add-comment")).toHaveCount(0);

    await page.evaluate(() => ((window as any).__sameDocument = true));
    await scroller.evaluate((el) => (el.scrollTop = 600));
    const topLine = () =>
      scroller.evaluate((el) => {
        const top = el.getBoundingClientRect().top + 40;
        const line = [...el.querySelectorAll<HTMLElement>(".line")].find((l) => l.getBoundingClientRect().bottom > top);
        return line ? `${line.textContent}@${Math.round(line.getBoundingClientRect().top - el.getBoundingClientRect().top)}` : "";
      });
    await expect.poll(topLine).toMatch(/New page line/);
    const reading = await topLine();
    reshape = await save(w.b, reshape, [put("docs/extra.md", "one more\n")]);
    await expect(diff.locator(".diff-stats")).toContainText("4 files", { timeout: 12_000 });
    expect(await topLine(), "a file added above the reader doesn't move what they are reading").toBe(reading);
    const readingLine = reading.split("@")[0];
    reshape = await save(w.b, reshape, [put("docs/new.md", page2.replace("New page line 30\n", "New page line 30, revised\n")), put("docs/aaa.md", "first\n")]);
    await expect(diff.locator(".diff-stats")).toContainText("5 files", { timeout: 12_000 });
    expect((await topLine()).split("@")[0], "when the hunk being read changes, the reader stays in the same file at the same place").toBe(readingLine);
    await land(w.b, reshape);
    await expect(sentence).toContainText("Landed on main as", { timeout: 12_000 });
    expect((await topLine()).split("@")[0]).toBe(readingLine);
    expect(await page.evaluate(() => (window as any).__sameDocument)).toBe(true);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("land and abandon from the change page: the branch moves, a conflicting land leaves it alone, abandon closes the change", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const tipOf = () => S.git(w.a.token, "ls-remote", "unbottle", "refs/heads/main").split("\t")[0];
    const good = await save(w.b, await create(w.b, "Ship the legend"), [put("docs/legend.md", "legend\n")]);
    const before = tipOf();
    await page.goto(`${S.url}/repos/atlas/changes/${good.id}`);
    await page.getByRole("button", { name: "Land…" }).click();
    const panel = page.getByRole("form", { name: "Land this change" });
    await expect(panel).toContainText("Land Ship the legend on main?");
    await panel.getByRole("button", { name: "Land on main" }).click();
    const outcome = page.getByRole("status");
    await expect(outcome).toContainText("Landed on main as");
    const after = tipOf();
    expect(after).not.toBe(before);
    S.git(w.a.token, "fetch", "-q", "unbottle", "main");
    expect(S.git(w.a.token, "rev-parse", "FETCH_HEAD^"), "the landed commit's parent is the tip it landed on").toBe(before);
    await expect(outcome.getByRole("link", { name: after.slice(0, 7) })).toHaveAttribute("href", `/repos/atlas/history?rev=${after}`);
    await expect(page.locator(".ch-head")).toContainText("Landed");
    expect((await w.a.call<Change>("GET", `${CH}/${good.id}`)).landedCommit).toBe(after);

    let moving = await save(w.b, await create(w.b, "Keep the shown version"), [put("docs/shown.md", "one\n")]);
    let release = () => {};
    const held = new Promise<void>((resolve) => (release = resolve));
    await page.route("**/diff?*", async (route) => {
      await held;
      await route.continue();
    });
    await page.goto(`${S.url}/repos/atlas/changes/${moving.id}`);
    await expect(page.locator(".ch-head")).toContainText("Ready to land");
    await expect(page.getByRole("button", { name: "Land…" }), "nothing can be landed before its diff is on screen").toBeDisabled();
    release();
    await expect(page.getByLabel("Diff")).toContainText("docs/shown.md");
    await page.unroute("**/diff?*");
    await expect(page.getByRole("button", { name: "Land…" })).toBeEnabled();
    await page.getByRole("button", { name: "Land…" }).click();
    await expect(page.getByRole("form", { name: "Land this change" })).toContainText(moving.head.slice(0, 7));
    const beforeShown = tipOf();
    moving = await save(w.b, moving, [put("docs/unseen.md", "two\n")]);
    await page.getByRole("form", { name: "Land this change" }).getByRole("button", { name: "Land on main" }).click();
    await expect(page.getByRole("alert")).toContainText("It was saved again after you opened this.");
    expect(tipOf(), "a version the reader did not see is not landed").toBe(beforeShown);
    await page.getByRole("button", { name: "Close" }).click();
    await expect(page.getByLabel("Diff")).toContainText("docs/unseen.md", { timeout: 12_000 });

    const big = await save(w.b, moving, [put("docs/huge.txt", "\n".repeat(300_001))]);
    const failed = page.getByRole("alert").filter({ hasText: "can't be shown here" });
    await expect(failed).toContainText(`The diff of the current version ${big.head.slice(0, 7)} can't be shown here`, { timeout: 12_000 });
    await expect(failed).toContainText(`The diff below is of an older version, ${moving.head.slice(0, 7)}`);
    await expect(page.getByLabel("Diff"), "the older diff stays on screen").toContainText("docs/unseen.md");
    await page.getByRole("button", { name: "Land…" }).click();
    const blindPanel = page.getByRole("form", { name: "Land this change" });
    await expect(blindPanel).toContainText(`This page can't show the diff of ${big.head.slice(0, 7)}`);
    const blindLand = blindPanel.getByRole("button", { name: "Land on main" });
    await expect(blindLand, "a version the reader can't see needs an explicit acknowledgement").toBeDisabled();
    await blindPanel.getByLabel(`Land ${big.head.slice(0, 7)} without seeing its diff here`).check();
    await blindLand.click();
    await expect(page.getByRole("status")).toContainText("Landed on main as");
    expect((await w.a.call<Change>("GET", `${CH}/${moving.id}`)).landedCommit).toBe(tipOf());

    const loser = await save(w.b, await create(w.b, "Rename the map"), [put("README.md", "# Map\n")]);
    await page.goto(`${S.url}/repos/atlas/changes/${loser.id}`);
    await expect(page.locator(".ch-head")).toContainText("Ready to land");
    await page.getByRole("button", { name: "Land…" }).click();
    const winner = await save(w.a, await create(w.a, "Rename the atlas"), [put("README.md", "# Atlas 2\n")]);
    await land(w.a, winner);
    const moved = tipOf();
    await page.getByRole("form", { name: "Land this change" }).getByRole("button", { name: "Land on main" }).click();
    await expect(page.getByRole("alert")).toHaveText("Not landed. It conflicts with main in README.md; the agent has to sync it first. main was not changed.");
    expect(tipOf(), "a refused land leaves the branch alone").toBe(moved);
    expect((await w.a.call<Change>("GET", `${CH}/${loser.id}`)).state).toBe("open");
    await expect(page.locator(".ch-head")).toContainText("Conflicts with main", { timeout: 12_000 });
    await page.getByRole("button", { name: "Close" }).click();

    await page.getByRole("button", { name: "Abandon…" }).click();
    await page.getByRole("form", { name: "Abandon this change" }).getByRole("button", { name: "Abandon change" }).click();
    await expect(page.getByTestId("standing")).toContainText("Abandoned");
    await expect(page.getByRole("button", { name: "Land…" })).toHaveCount(0);
    expect((await w.a.call<Change>("GET", `${CH}/${loser.id}`)).state).toBe("abandoned");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("access: a reader sees no actions, a member without a grant gets not found, the owner may abandon but a reader may not", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const c = await save(w.b, await create(w.b, "Readers can look"), [put("docs/look.md", "look\n")]);
    await w.dave.goto(`${S.url}/repos/atlas/changes`);
    await expect(row(w.dave, "Readers can look")).toContainText("Ready to land");
    await row(w.dave, "Readers can look").getByRole("link").click();
    await expect(w.dave.locator(".ch-head")).toContainText("Ready to land");
    await expect(w.dave.getByLabel("Diff")).toContainText("docs/look.md");
    await expect(w.dave.getByRole("button", { name: "Land…" })).toHaveCount(0);
    await expect(w.dave.getByRole("button", { name: "Abandon…" })).toHaveCount(0);

    await w.bob.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(w.bob.getByRole("button", { name: "Land…" })).toBeVisible();
    await expect(w.bob.getByRole("button", { name: "Abandon…" })).toBeVisible();
    const other = await create(w.a, "Alice's own");
    await w.bob.goto(`${S.url}/repos/atlas/changes/${other.id}`);
    await expect(w.bob.getByRole("button", { name: "Land…" })).toBeVisible();
    await expect(w.bob.getByRole("button", { name: "Abandon…" }), "a writer can't abandon someone else's change").toHaveCount(0);
    await w.alice.goto(`${S.url}/repos/atlas/changes/${c.id}`);
    await expect(w.alice.getByRole("button", { name: "Abandon…" }), "an administrator can abandon any change").toBeVisible();

    for (const path of ["/repos/atlas/changes", `/repos/atlas/changes/${c.id}`]) {
      await w.erin.goto(`${S.url}${path}`);
      await expect(w.erin.getByRole("alert")).toContainText("Not found");
      await expect(w.erin.getByText("Readers can look")).toHaveCount(0);
    }
    const missing = await (await S.agent(w.erin)).raw("GET", `${CH}/${c.id}`);
    expect(missing.status).toBe(404);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("with changes off there is no Changes entry and its pages are the same not-found as any unknown page", async ({ browser }, info) => {
  test.setTimeout(90_000);
  const S = await server(info, { changes: false });
  try {
    const alice = await S.open(browser, "alice@acme.example");
    await S.session(alice, "POST", "/api/repos/native", { name: "atlas" });
    await alice.goto(`${S.url}/repos/atlas`);
    const nav = alice.getByRole("navigation", { name: "Repository" });
    await expect(nav.getByRole("link", { name: "Branches" })).toBeVisible();
    await expect(nav.getByRole("link", { name: "Changes" })).toHaveCount(0);
    await alice.goto(`${S.url}/no/such/page`);
    const unknown = await alice.locator(".signed-in").innerHTML();
    expect(unknown).toContain("Not Found");
    for (const path of ["/repos/atlas/changes", "/repos/atlas/changes/ch_whatever"]) {
      await alice.goto(`${S.url}${path}`);
      await expect(alice.getByText("Not Found", { exact: true })).toBeVisible();
      expect(await alice.locator(".signed-in").innerHTML()).toBe(unknown);
    }
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test(`scale: ${scale.toLocaleString()} open changes become interactive within budget and keep the DOM bounded`, async ({ browser }, info) => {
  test.setTimeout(600_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const agents = [w.a, w.b];
    let next = 0;
    const worker = async () => {
      while (next < scale) {
        const i = next++;
        const ag = agents[i % 2];
        const c = await create(ag, `Agent ${i} edits module ${i % 97}`);
        if (i % 4 !== 3) await save(ag, c, [put(i % 20 === 0 ? `shared/hot-${i % 3}.ts` : `src/agents/agent-${i}.ts`, `export const agent = ${i};\n`)]);
      }
    };
    await Promise.all(Array.from({ length: 24 }, worker));
    const page = w.alice;
    const started = Date.now();
    await page.goto(`${S.url}/repos/atlas/changes`);
    await expect(page.getByLabel("Summary")).toContainText(`${scale.toLocaleString()} open on main`, { timeout: 60_000 });
    await expect(page.locator(".ch-row .ch-title").first()).toBeVisible();
    const interactive = Date.now() - started;
    const firstClick = Date.now();
    await page.getByRole("group", { name: "Show" }).getByRole("button", { name: /^Cannot land/ }).click();
    await expect(page.locator(".ch-row .ch-title").first()).toContainText(/Agent \d+/);
    const filterMs = Date.now() - firstClick;
    await page.getByRole("group", { name: "Show" }).getByRole("button", { name: /^All/ }).click();
    const rows = await page.locator(".ch-row").count();
    const frames = await page.evaluate(async () => {
      const deltas: number[] = [];
      let last = performance.now();
      const end = document.documentElement.scrollHeight;
      for (let y = 0; y < end; y += 900) {
        window.scrollTo(0, y);
        await new Promise((r) => requestAnimationFrame(r));
        const now = performance.now();
        deltas.push(now - last);
        last = now;
      }
      deltas.sort((a, b) => a - b);
      return { frames: deltas.length, p50: deltas[Math.floor(deltas.length / 2)], p95: deltas[Math.floor(deltas.length * 0.95)], max: deltas[deltas.length - 1] };
    });
    const rowsAtEnd = await page.locator(".ch-row").count();
    expect(rowsAtEnd).toBeGreaterThan(0);
    const t0 = Date.now();
    await page.getByLabel("Filter by title or path").fill("shared/hot-1");
    const hot = Array.from({ length: scale }, (_, i) => i).filter((i) => i % 20 === 0 && i % 3 === 1).length;
    await expect(page.getByText(`${hot.toLocaleString()} shown`)).toBeVisible();
    await expect(page.locator(".ch-row .ch-title").first()).toBeVisible();
    const textMs = Date.now() - t0;
    const index = await w.a.raw("GET", `${CH}?view=index&target=main`);
    const t1 = Date.now();
    await w.a.raw("GET", `${CH}?view=index&target=main`);
    const indexMs = Date.now() - t1;
    const landable = (index.body.changes as { id: string; head: string; isOwner: boolean; status: { landable: boolean } }[]).find((c) => c.status.landable && c.isOwner)!;
    await w.a.call("POST", `${CH}/${landable.id}/land`, { expectedHead: landable.head });
    const t2 = Date.now();
    await w.a.raw("GET", `${CH}?view=index&target=main`);
    const indexAfterLandMs = Date.now() - t2;
    const result = { scale, interactiveMs: interactive, cannotLandFilterMs: filterMs, textFilterMs: textMs, rowsInDom: rows, rowsInDomAtEnd: rowsAtEnd, scroll: frames, indexMs, indexAfterLandMs, indexBytes: JSON.stringify(index.body).length };
    info.annotations.push({ type: "measurement", description: JSON.stringify(result) });
    console.log(`changes scale ${JSON.stringify(result)}`);
    expect(interactive, "the view is interactive within 10 s of navigating").toBeLessThan(10_000);
    expect(rows, "only the rows on screen are in the DOM").toBeLessThan(60);
    expect(rowsAtEnd).toBeLessThan(60);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("phone width: the list and the change page never scroll sideways; the diff scrolls inside itself", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser, phone);
    const s = await seedStates(w);
    const longLine = `export const route = (from: string, to: string, via: string[] = [], options: { avoidTolls?: boolean; preferScenic?: boolean; maxDetourKm?: number } = {}) => [from, ...via, to].join(" -> ");\n`;
    const wide = await save(w.b, await create(w.b, "A very long title for a change that keeps going well past the width of a phone screen"), [put("src/a/really/deeply/nested/folder/with/a/long/path/route.ts", longLine)]);
    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas/changes`);
    await expect(row(page, "Add the ready doc")).toContainText("Ready to land");
    await expect(row(page, "Rename the product")).toContainText("Conflicts with main");
    await noPageOverflow(page);
    await shot(page, "phone-list");
    await page.getByRole("button", { name: /^By file/ }).click();
    await expect(page.getByLabel("Files touched by more than one change")).toContainText("src/map.ts");
    await noPageOverflow(page);
    await page.goto(`${S.url}/repos/atlas/changes/${wide.id}`);
    const diff = page.getByLabel("Diff");
    await expect(diff.locator(".line.add").first()).toBeVisible();
    await noPageOverflow(page);
    await shot(page, "phone-change");
    const box = await diff.boundingBox();
    expect(box!.x + box!.width).toBeLessThanOrEqual(390);
    await diff.getByRole("button", { name: "Show all of line 1" }).click();
    await expect(diff.locator(".line.open")).toContainText('[from, ...via, to].join(" -> ")');
    await noPageOverflow(page);
    await page.goto(`${S.url}/repos/atlas/changes/${s.conflicting.id}`);
    await expect(page.getByLabel("Conflicting paths")).toBeVisible();
    await noPageOverflow(page);
    const longPath = `docs/${"W".repeat(200)}.md`;
    await save(w.b, await create(w.b, "One side of a long path"), [put(longPath, "b\n")]);
    await save(w.a, await create(w.a, `${"A very long title without spaces ".repeat(2)}${"Z".repeat(120)}`), [put(longPath, "a\n")]);
    await page.goto(`${S.url}/repos/atlas/changes?by=file`);
    await page.getByLabel("Files touched by more than one change").locator(".ch-file", { hasText: "WWWW" }).getByRole("button", { name: "List all 2" }).click();
    await expect(page.getByRole("status").filter({ hasText: "Changes touching" })).toContainText(longPath);
    await noPageOverflow(page);
    const longBranch = "W".repeat(100);
    w.push({ "docs/long.md": "long\n" }, "Long branch", longBranch);
    const onLong = await save(w.b, await create(w.b, "Land on a long branch", { target: longBranch }), [put("docs/longer.md", "x\n")]);
    await page.goto(`${S.url}/repos/atlas/changes/${onLong.id}`);
    await page.getByRole("button", { name: "Land…" }).click();
    await expect(page.getByRole("form", { name: "Land this change" })).toBeVisible();
    await noPageOverflow(page);
    await page.goto(`${S.url}/repos/atlas/changes?target=${longBranch}`);
    await expect(page.getByLabel("Summary")).toContainText(longBranch);
    await noPageOverflow(page);
    await w.b.call("POST", `${CH}/${onLong.id}/abandon`);
    await page.reload();
    await expect(page.getByText(`No open changes on ${longBranch}`)).toBeVisible();
    await noPageOverflow(page);
    await page.goto(`${S.url}/repos/atlas/changes`);
    await expect(page.locator(".ch-title", { hasText: "ZZZZ" })).toBeVisible();
    await noPageOverflow(page);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});
