import { test as base, expect, type Browser, type BrowserContextOptions, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { existsSync, mkdirSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop, test as appTest } from "./fixtures";

const test = base;
const phone = { viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true };
const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
const shot = async (page: Page, name: string) => {
  if (evidence) await page.screenshot({ path: resolve(evidence, `visibility-${name}.png`), fullPage: true });
};

async function server(info: TestInfo, { visibility = true, publicRepos = false, changes = false } = {}) {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  const work = resolve(dir, "work");
  mkdirSync(work, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_)/.test(key)));
  Object.assign(env, {
    GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0",
    GIT_AUTHOR_NAME: "Bob Example", GIT_AUTHOR_EMAIL: "bob@acme.example", GIT_COMMITTER_NAME: "Bob Example", GIT_COMMITTER_EMAIL: "bob@acme.example",
  });
  const github = `http://127.0.0.1:${await port()}`;
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    UNBOTTLE_AUTH_MODE: "workos",
    UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
    UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01,beta=org_beta01",
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github, GITHUB_TOKEN: "tok-fixture",
    UNBOTTLE_REPO_VISIBILITY: visibility ? "on" : "off",
    UNBOTTLE_PUBLIC_REPOS: publicRepos ? "on" : "off",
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
    "-member", "user_erin=erin@acme.example:org_acme01:member:Erin Example",
    "-member", "user_olga=olga@beta.example:org_beta01:member:Olga Other"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
  let app = launch("unbottle-server", [], "server.log");
  await app.ready(`${url}/readyz`);
  const errors: string[] = [];
  const session = async (page: Page, method: string, path: string, data?: unknown) => {
    const me = await (await page.request.get(`${url}/api/me`)).json();
    const res = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
    const text = await res.text();
    if (!res.ok()) throw new Error(`${method} ${path}: ${res.status()} ${text}`);
    return text ? JSON.parse(text) : undefined;
  };
  return {
    url, work, errors, data: resolve(dir, "data"),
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
    async token(page: Page) {
      return ((await session(page, "POST", "/api/tokens", { name: `git-${randomBytes(3).toString("hex")}` })) as { token: string }).token;
    },
    git(token: string, ...args: string[]) {
      return execFileSync("git", ["-C", work, "-c", "credential.helper=", "-c", 'credential.helper=!f() { echo username=unbottle; echo "password=$FIXTURE_TOKEN"; }; f', ...args], {
        env: { ...env, FIXTURE_TOKEN: token }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
      }).trim();
    },
    async restart(extra: Record<string, string>) {
      await stop(app.child);
      Object.assign(env, extra);
      app = launch("unbottle-server", [], `server-${children.length}.log`);
      await app.ready(`${url}/readyz`);
    },
    async close() {
      for (const child of children.reverse()) await stop(child);
    },
  };
}
type Server = Awaited<ReturnType<typeof server>>;

async function world(S: Server, browser: Browser, context: BrowserContextOptions = {}) {
  const bob = await S.open(browser, "bob@acme.example");
  const dave = await S.open(browser, "dave@acme.example");
  const erin = await S.open(browser, "erin@acme.example");
  const alice = await S.open(browser, "alice@acme.example", context);
  await S.session(alice, "POST", "/api/repos/native", { name: "atlas" });
  const access = (await S.session(alice, "GET", "/api/repos/atlas/access")) as { members: { userId: number; email?: string }[] };
  const id = (email: string) => access.members.find((m) => m.email === email)!.userId;
  await S.session(alice, "PUT", `/api/repos/atlas/access/grants/${id("bob@acme.example")}`, { permission: "write" });
  await S.session(alice, "PUT", `/api/repos/atlas/access/grants/${id("dave@acme.example")}`, { permission: "read" });
  const token = await S.token(bob);
  const info = (await S.session(alice, "GET", "/api/repos/atlas")) as { clone: { http: string } };
  S.git(token, "init", "-q", "-b", "main");
  S.git(token, "remote", "add", "unbottle", info.clone.http);
  const commit = (path: string, content: string, message: string) => {
    mkdirSync(dirname(resolve(S.work, path)), { recursive: true });
    writeFileSync(resolve(S.work, path), content);
    S.git(token, "add", "-A");
    S.git(token, "-c", "commit.gpgsign=false", "commit", "-qm", message);
    return S.git(token, "rev-parse", "HEAD");
  };
  const push = (branch: string) => S.git(token, "push", "-q", "-f", "unbottle", `HEAD:refs/heads/${branch}`);
  const checkout = (branch: string, from = "main") => S.git(token, "checkout", "-q", "-B", branch, from);
  const base = commit("README.md", "# Atlas\n", "Start the atlas");
  push("main");
  return { alice, bob, dave, erin, token, base, commit, push, checkout };
}
type World = Awaited<ReturnType<typeof world>>;

async function makeWorkspace(S: Server, w: World) {
  await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "workspace", confirm: "atlas" });
}

async function noPageOverflow(page: Page) {
  const [inner, scroll] = await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth]);
  expect(scroll, "the page itself never scrolls sideways").toBeLessThanOrEqual(inner);
}

const row = (page: Page, branch: string) => page.getByRole("list", { name: "Branches" }).locator("li").filter({ has: page.locator(".branch-name", { hasText: new RegExp(`^${branch.replace(/[/]/g, "\\/")}$`) }) });

async function refs(S: Server, page: Page) {
  return (await S.session(page, "GET", "/api/repos/atlas/refs")) as {
    branches: { name: string; revision: { id: string }; publication: { revision: { id: string }; moved: boolean } | null }[];
    publishedWithoutBranch: { name: string }[];
  };
}

function repoStore(data: string) {
  const found: string[] = [];
  const walk = (d: string, depth: number) => {
    if (depth > 4 || !existsSync(d)) return;
    for (const e of readdirSync(d, { withFileTypes: true })) {
      if (!e.isDirectory() || e.name === "published" || e.name === "change-stores") continue;
      const p = join(d, e.name);
      if (existsSync(join(p, "objects")) && existsSync(join(p, "refs")) && existsSync(join(p, "HEAD"))) found.push(p);
      else walk(p, depth + 1);
    }
  };
  walk(join(data, "mirrors"), 0);
  return found;
}

test("an administrator switches visibility with a typed confirmation; a writer sees the level only; badges name it", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas/access`);
    const section = page.getByRole("region", { name: "Who can read it" });
    await expect(section).toContainText("Private");
    await expect(section).toContainText("Only people with a grant on this repository can read it.");
    await expect(section.getByRole("button", { name: "Make public…" })).toBeDisabled();
    await expect(section).toContainText("Public repositories are turned off on this server.");
    await section.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await expect(section).toContainText(`main is published at ${w.base.slice(0, 7)}, with its whole history up to that commit`);
    await expect(section).toContainText("including the names and email addresses of its authors");
    await expect(section).toContainText("Unpublished branches and commits, pull requests, changes, comments and media stay invisible");
    const confirm = section.getByRole("button", { name: "Make readable by the workspace" });
    await expect(confirm).toBeDisabled();
    await section.getByLabel("Type atlas to confirm").fill("atlas");
    await shot(page, "access-confirm");
    await confirm.click();
    await expect(section).toContainText("Readable by the workspace");
    await expect(page.locator(".repo-head, h1").first()).toBeVisible();
    expect(((await S.session(page, "GET", "/api/repos/atlas")) as { visibility: string }).visibility).toBe("workspace");
    expect(((await S.session(w.erin, "GET", "/api/repos/atlas")) as { view: string }).view).toBe("published");
    await page.goto(`${S.url}/repos`);
    await expect(page.getByRole("list", { name: "Repositories" })).toContainText("Readable by the workspace");
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.locator(".repo-head")).toContainText("Readable by the workspace");

    await w.bob.goto(`${S.url}/repos/atlas/access`);
    const forBob = w.bob.getByRole("region", { name: "Who can read it" });
    await expect(forBob).toContainText("Readable by the workspace");
    await expect(forBob.getByRole("button")).toHaveCount(0);

    await page.goto(`${S.url}/repos/atlas/access`);
    await section.getByRole("button", { name: "Make private…" }).click();
    await expect(section).toContainText("Every publication (main) is removed; members of the workspace without a grant lose access from their next request.");
    await expect(section).toContainText("What they already cloned or downloaded can't be recalled.");
    await section.getByLabel("Type atlas to confirm").fill("atlas");
    await section.getByRole("button", { name: "Make private" }).click();
    await expect(section).toContainText("Only people with a grant on this repository can read it.");
    const res = await w.erin.request.get(`${S.url}/api/repos/atlas`);
    expect(res.status()).toBe(404);

    await S.session(page, "POST", "/api/repos/native", { name: "blank" });
    await page.route("**/api/events", (route) => route.abort());
    await page.goto(`${S.url}/repos/blank/access`);
    const blank = page.getByRole("region", { name: "Who can read it" });
    await blank.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await expect(blank).toContainText("No branch is published yet, because the default branch has no commits. Writers can publish branches once they are pushed.");
    const blankUrl = ((await S.session(page, "GET", "/api/repos/blank")) as { clone: { http: string } }).clone.http;
    S.git(await S.token(page), "push", "-q", blankUrl, "main:refs/heads/main");
    await blank.getByLabel("Type blank to confirm").fill("blank");
    await blank.getByRole("button", { name: "Make readable by the workspace", exact: true }).click();
    await expect(blank.getByRole("alert")).toContainText("Nothing changed: switching now would publish a different branch or commit than the confirmation named.");
    await expect(blank).toContainText(`main is published at ${w.base.slice(0, 7)}`);
    expect(((await S.session(page, "GET", "/api/repos/blank")) as { visibility: string }).visibility).toBe("private");
    await blank.getByRole("button", { name: "Make readable by the workspace", exact: true }).click();
    await expect(blank).toContainText("Every member of the workspace can list it");
    expect(((await S.session(page, "GET", "/api/repos/blank/refs")) as { branches: { name: string; publication: { revision: { id: string } } | null }[] }).branches[0].publication!.revision.id).toBe(w.base);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("with public repositories on, an administrator makes a repository public and back, each step stating its consequences", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info, { publicRepos: true });
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const id = ((await S.session(page, "GET", "/api/repos/atlas")) as { id: number }).id;
    const anonymous = async () => (await fetch(`${S.url}/api/public/repos/${id}/blob?revision=main&path=README.md`)).status;
    expect(await anonymous()).toBe(404);
    await page.goto(`${S.url}/repos/atlas/access`);
    const section = page.getByRole("region", { name: "Who can read it" });
    const confirm = async (label: string) => {
      await section.getByLabel("Type atlas to confirm").fill("atlas");
      await section.getByRole("button", { name: label, exact: true }).click();
    };

    await section.getByRole("button", { name: "Make public…" }).click();
    await expect(section).toContainText("Make atlas public? Anyone, with or without an account, can then read and clone its published branches, including the names and email addresses of the authors and committers of every published commit.");
    await expect(section).toContainText(`main is published at ${w.base.slice(0, 7)}`);
    await expect(section).toContainText("Nothing lists or searches public repositories.");
    await shot(page, "access-public");
    await confirm("Make public");
    await expect(section).toContainText("Anyone, also without an account, can read and clone its published branches");
    expect(((await S.session(page, "GET", "/api/repos/atlas")) as { visibility: string }).visibility).toBe("public");
    expect(await anonymous()).toBe(200);

    await section.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await expect(section).toContainText("Make atlas readable by the workspace only? Members of the workspace keep reading its published branches; nobody else can.");
    await expect(section).toContainText("People outside the workspace, with or without an account, lose access from their next request. The publications (main) stay as they are.");
    await confirm("Make readable by the workspace");
    await expect(section).toContainText("Every member of the workspace can list it");
    expect(await anonymous()).toBe(404);

    w.checkout("feature");
    const feature = w.commit("feature.md", "feature\n", "Feature work");
    w.push("feature");
    const writer = w.bob;
    await writer.route("**/api/events", (route) => route.abort());
    await writer.goto(`${S.url}/repos/atlas/branches`);
    await row(writer, "feature").getByRole("button", { name: "Publish…" }).click();
    const panel = writer.getByRole("form", { name: "Publish feature" });
    await expect(panel).toContainText("Every member of the workspace, including people without a grant, can then read and clone it");
    await expect(panel.getByTestId("as-of")).toContainText(`As of opening this dialog`);
    await expect(panel.getByTestId("as-of")).toContainText(`Only feature at ${feature.slice(0, 7)} is published; the rest is how things stood then.`);
    await S.session(page, "PUT", "/api/repos/atlas/access/visibility", { visibility: "public", confirm: "atlas" });
    const featureRead = async () => (await fetch(`${S.url}/api/public/repos/${id}/blob?revision=feature&path=feature.md`)).status;
    await panel.getByRole("button", { name: `Publish ${feature.slice(0, 7)}` }).click();
    await expect(row(writer, "feature")).toContainText(`published at ${feature.slice(0, 7)}`);
    expect(await featureRead(), "the audience was information as of opening: the named branch at the named commit is what was published").toBe(200);
    await row(writer, "feature").getByRole("button", { name: "Withdraw…" }).click();
    await writer.getByRole("form", { name: "Withdraw feature" }).getByRole("button", { name: "Withdraw" }).click();
    await expect(row(writer, "feature")).toContainText("not published");
    expect(await featureRead()).toBe(404);
    await S.session(page, "PUT", "/api/repos/atlas/access/visibility", { visibility: "workspace", confirm: "atlas" });

    await page.route("**/api/events", (route) => route.abort());
    await page.reload();
    await section.getByRole("button", { name: "Make public…" }).click();
    await expect(section).toContainText("The branches published now (main) become public as they are; nothing new is published.");
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "private", confirm: "atlas" });
    await confirm("Make public");
    await expect(section.getByRole("alert")).toContainText("Nothing changed: switching now would publish a different branch or commit than the confirmation named.");
    expect(await anonymous(), "a workspace-to-public confirmation didn't open a private repository").toBe(404);
    await expect(section).toContainText("main is published at");
    await confirm("Make public");
    await expect(section).toContainText("Anyone, also without an account");
    expect(await anonymous()).toBe(200);
    await section.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await confirm("Make readable by the workspace");
    await expect(section).toContainText("Every member of the workspace can list it");

    await section.getByRole("button", { name: "Make public…" }).click();
    await expect(section).toContainText("The branches published now (main) become public as they are; nothing new is published.");
    await confirm("Make public");
    await expect(section).toContainText("Anyone, also without an account");
    expect(await anonymous()).toBe(200);
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.locator(".repo-head")).toContainText("Public");

    await page.goto(`${S.url}/repos/atlas/access`);
    await section.getByRole("button", { name: "Make private…" }).click();
    await expect(section).toContainText("Every publication (main) is removed; people without a grant, inside the workspace or not, lose access from their next request.");
    await confirm("Make private");
    await expect(section).toContainText("Only people with a grant on this repository can read it.");
    expect(await anonymous()).toBe(404);
    expect(((await S.session(page, "GET", "/api/repos/atlas")) as { visibility: string }).visibility).toBe("private");

    await S.session(page, "PUT", "/api/repos/atlas/access/visibility", { visibility: "public", confirm: "atlas" });
    await S.restart({ UNBOTTLE_PUBLIC_REPOS: "off" });
    await page.goto(`${S.url}/repos/atlas/access`);
    await expect(section).toContainText("It is recorded as public; that takes effect again when public repositories are turned on on this server.");
    await section.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await expect(section).toContainText("Record atlas as readable by the workspace? It is recorded as public, but public repositories are turned off on this server");
    await expect(section).toContainText("Nobody loses access. The publications (main) stay as they are.");
    await expect(section).not.toContainText("lose access from their next request");
    await section.getByRole("button", { name: "Cancel" }).click();
    await section.getByRole("button", { name: "Make private…" }).click();
    await expect(section).toContainText("It is recorded as public, but this server doesn't allow that now, so only members of the workspace read its published branches today.");
    await expect(section).toContainText("Every publication (main) is removed; members of the workspace without a grant lose access from their next request.");
    await expect(section).not.toContainText("inside the workspace or not");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("the switch is shown disabled with its reason when the server has it turned off, and a recorded level that isn't in effect says so", async ({ browser }, info) => {
  test.setTimeout(90_000);
  const S = await server(info);
  try {
    const alice = await S.open(browser, "alice@acme.example");
    await S.session(alice, "POST", "/api/repos/native", { name: "atlas" });
    await S.session(alice, "POST", "/api/repos/native", { name: "plain" });
    await S.session(alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "workspace", confirm: "atlas" });
    await S.restart({ UNBOTTLE_REPO_VISIBILITY: "off" });
    await alice.goto(`${S.url}/repos/plain/access`);
    const section = alice.getByRole("region", { name: "Who can read it" });
    await expect(section.getByRole("button", { name: "Make readable by the workspace…" })).toBeDisabled();
    await expect(section).toContainText("Repository visibility is turned off on this server, so every repository is private.");
    await alice.goto(`${S.url}/repos/plain/branches`);
    await expect(alice.getByRole("button", { name: /^Publish/ })).toHaveCount(0);

    await alice.goto(`${S.url}/repos/atlas/access`);
    await expect(section).toContainText("Private");
    await expect(section).toContainText("Only people with a grant on this repository can read it.");
    await expect(section).toContainText("It is recorded as readable by the workspace; that takes effect again when repository visibility is turned on on this server.");
    await expect(section).not.toContainText("Every member of the workspace can list it");
    await expect(section.getByRole("button", { name: "Make private…" })).toBeDisabled();
    await alice.goto(`${S.url}/repos/atlas`);
    await expect(alice.locator(".repo-head")).toContainText("Private");
    await expect(alice.locator(".repo-head")).not.toContainText("Readable by the workspace");
    await alice.goto(`${S.url}/repos`);
    const listed = alice.getByRole("list", { name: "Repositories" }).getByRole("listitem").filter({ hasText: "atlas" });
    await expect(listed).toContainText("Private");
    await expect(listed).not.toContainText("Readable by the workspace");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

appTest.describe("GitHub-linked repository", () => {
  appTest.use({ serverEnv: { UNBOTTLE_REPO_VISIBILITY: "on" } });
  appTest("the switch is shown disabled with its reason on a repository Unbottle doesn't host", async ({ page, app }) => {
    expect((await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=author&perm=admin`, { method: "POST" })).ok).toBe(true);
    await app.signIn(page);
    await app.api(page, "PUT", "/api/repos/project/access/authority", { authority: "local", confirm: "project" });
    await page.goto(`${app.url}/repos/project/access`);
    const section = page.getByRole("region", { name: "Who can read it" });
    await expect(section).toContainText("Private");
    await expect(section.getByRole("button", { name: "Make readable by the workspace…" })).toBeDisabled();
    await expect(section).toContainText("Only repositories hosted by Unbottle with Unbottle permissions can be made readable by the workspace.");
  });
});

test("publish shows exactly what becomes readable, for a first publication and an advance; a branch that moved meanwhile isn't published", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    w.checkout("feature");
    const subjects = ["Draw the coastline", "Name the rivers", "Mark the capitals"];
    let tip = "";
    for (const [i, s] of subjects.entries()) tip = w.commit(`maps/${i}.md`, `${s}\n`, s);
    w.push("feature");
    const page = w.bob;
    await page.goto(`${S.url}/repos/atlas/branches`);
    await expect(row(page, "feature")).toContainText("not published");
    await row(page, "feature").getByRole("button", { name: "Publish…" }).click();
    const panel = page.getByRole("form", { name: "Publish feature" });
    await expect(panel).toContainText(`Publish feature at ${tip.slice(0, 7)}?`);
    await expect(panel).toContainText(`The whole history of feature at ${tip.slice(0, 7)} becomes readable: 4 commits, of which 3 are not readable yet.`);
    await expect(panel.getByLabel("Commits that become readable").locator(".pub-subject")).toHaveText([...subjects].reverse());
    await expect(panel).toContainText("The names and email addresses of the authors and committers of these commits become readable too.");
    await shot(page, "publish-first");
    await panel.getByRole("button", { name: `Publish ${tip.slice(0, 7)}` }).click();
    await expect(row(page, "feature")).toContainText(`published at ${tip.slice(0, 7)}`);
    const read = await w.erin.request.get(`${S.url}/api/repos/atlas/blob?revision=feature&path=maps/2.md`);
    expect(read.status()).toBe(200);
    expect(((await read.json()) as { text: string }).text).toBe("Mark the capitals\n");

    const more: string[] = [];
    for (let i = 0; i < 12; i++) more.push(w.commit(`more/${i}.md`, `${i}\n`, `Survey sheet ${i + 1}`));
    w.push("feature");
    await page.route("**/api/events", (route) => route.abort());
    await page.reload();
    await expect(row(page, "feature")).toContainText("branch moved since");
    await row(page, "feature").getByRole("button", { name: "Publish latest…" }).click();
    const latest = page.getByRole("form", { name: "Publish the latest feature" });
    await expect(latest).toContainText(`12 commits become readable since the published ${tip.slice(0, 7)}, from the newest to the oldest:`);
    await expect(latest.getByLabel("Commits that become readable").locator(".pub-subject")).toHaveText([
      ...Array.from({ length: 10 }, (_, i) => `Survey sheet ${12 - i}`),
      "Survey sheet 1",
    ]);
    await expect(latest).toContainText("… 1 more …");
    await expect(latest).not.toContainText("The whole history of");
    const unseen = w.commit("more/late.md", "late\n", "A late survey sheet");
    w.push("feature");
    await latest.getByRole("button", { name: `Publish ${more[11].slice(0, 7)}` }).click();
    await expect(latest.getByRole("alert")).toContainText(`Nothing was published: feature moved to ${unseen.slice(0, 7)} since you opened this.`);
    await expect(latest).toContainText("13 commits become readable");
    const after = await refs(S, w.alice);
    expect(after.branches.find((b) => b.name === "feature")!.publication!.revision.id, "the unseen commit wasn't published").toBe(tip);
    await latest.getByRole("button", { name: `Publish ${unseen.slice(0, 7)}` }).click();
    await expect(row(page, "feature")).toContainText(`published at ${unseen.slice(0, 7)}`);
    expect((await refs(S, w.alice)).branches.find((b) => b.name === "feature")!.publication!.revision.id).toBe(unseen);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a publish confirmation is a snapshot from its own preview: it names the branch and commit published, and the rest is information", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    w.checkout("a");
    const x = w.commit("a/x.md", "x\n", "Chart the bay");
    w.push("a");
    w.checkout("b", "a");
    const y = w.commit("b/y.md", "y\n", "Chart the inlet");
    w.push("b");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "a", expectedRevision: x });
    const page = w.bob;
    await page.goto(`${S.url}/repos/atlas/branches`);
    await row(page, "b").getByRole("button", { name: "Publish…" }).click();
    const panel = page.getByRole("form", { name: "Publish b" });
    await expect(panel.getByLabel("Commits that become readable").locator(".pub-subject")).toHaveText(["Chart the inlet"]);
    await S.session(w.alice, "DELETE", "/api/repos/atlas/published-branches/a");
    await page.waitForTimeout(3000);
    await expect(panel.getByLabel("Commits that become readable").locator(".pub-subject"), "the dialog keeps the snapshot it opened with").toHaveText(["Chart the inlet"]);
    await expect(panel.getByRole("alert")).toHaveCount(0);
    await panel.getByRole("button", { name: `Publish ${y.slice(0, 7)}` }).click();
    await expect(row(page, "b")).toContainText(`published at ${y.slice(0, 7)}`);
    expect((await refs(S, w.alice)).branches.find((r) => r.name === "b")!.publication!.revision.id, "exactly the named commit").toBe(y);

    w.checkout("c", "b");
    const c1 = w.commit("c/1.md", "1\n", "Survey one");
    w.push("c");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "c", expectedRevision: c1 });
    const c2 = w.commit("c/2.md", "2\n", "Survey two");
    w.push("c");
    await page.route("**/api/events", (route) => route.abort());
    await page.reload();
    await expect(row(page, "c")).toContainText(`published at ${c1.slice(0, 7)}`);
    await S.session(w.alice, "POST", "/api/repos/atlas/published-branches", { name: "c", expectedRevision: c2 });
    const c3 = w.commit("c/3.md", "3\n", "Survey three");
    w.push("c");
    await expect(row(page, "c"), "the cached row is stale").toContainText(`published at ${c1.slice(0, 7)}`);
    await row(page, "c").getByRole("button", { name: "Publish latest…" }).click();
    const stale = page.getByRole("form", { name: "Publish the latest c" });
    await expect(stale.getByLabel("What becomes readable")).toBeVisible();
    const preview = (await S.session(w.alice, "GET", "/api/repos/atlas/published-branches/preview?name=c")) as {
      revision: { id: string };
      publication: { revision: { id: string } };
      becomesReadable: { total: number; commits: { sha: string; subject: string }[] };
    };
    expect(preview.publication.revision.id).toBe(c2);
    const text = await stale.innerText();
    const shown = [...text.matchAll(/\b[0-9a-f]{7}\b/g)].map((m) => m[0]);
    const fromPreview = new Set([preview.revision.id, preview.publication.revision.id, ...preview.becomesReadable.commits.map((c) => c.sha)].map((sha) => sha.slice(0, 7)));
    expect(shown.length).toBeGreaterThan(0);
    for (const sha of shown) expect(fromPreview.has(sha), `${sha} in the dialog comes from its preview`).toBe(true);
    expect(text).not.toContain(c1.slice(0, 7));
    await expect(stale).toContainText(`${preview.becomesReadable.total} commit becomes readable since the published ${c2.slice(0, 7)}`);
    await expect(stale.getByLabel("Commits that become readable").locator(".pub-subject")).toHaveText(preview.becomesReadable.commits.map((c) => c.subject));
    await stale.getByRole("button", { name: `Publish ${c3.slice(0, 7)}` }).click();
    await expect(page.getByRole("status").filter({ hasText: `Published c at ${c3.slice(0, 7)}.` })).toBeVisible();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("each opening of the publish dialog shows only its own preview, names itself from it, and can't submit after a refusal until a fresh one loads", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    w.checkout("feature");
    const one = w.commit("f/1.md", "1\n", "First survey");
    w.push("feature");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "feature", expectedRevision: one });
    const two = w.commit("f/2.md", "2\n", "Second survey");
    w.push("feature");
    const page = w.bob;
    await page.route("**/api/events", (route) => route.abort());
    await page.goto(`${S.url}/repos/atlas/branches`);
    await expect(row(page, "feature")).toContainText("branch moved since");
    await S.session(w.alice, "DELETE", "/api/repos/atlas/published-branches/feature");
    await row(page, "feature").getByRole("button", { name: "Publish latest…" }).click();
    const named = page.getByRole("form", { name: "Publish feature", exact: true });
    await expect(named, "the dialog names itself from its preview, not the stale row").toContainText("The whole history of feature");
    await expect(page.getByRole("form", { name: "Publish the latest feature" })).toHaveCount(0);
    await named.getByRole("button", { name: "Cancel" }).click();

    let held = 0;
    await page.route("**/published-branches/preview?*", async (route) => {
      if (held++ === 0) await new Promise((done) => setTimeout(done, 4000));
      await route.continue().catch(() => undefined);
    });
    await row(page, "feature").getByRole("button", { name: /^Publish/ }).click();
    await page.getByRole("form", { name: /feature/ }).getByRole("button", { name: "Cancel" }).click();
    const three = w.commit("f/3.md", "3\n", "Third survey");
    w.push("feature");
    await row(page, "feature").getByRole("button", { name: /^Publish/ }).click();
    const reopened = page.getByRole("form", { name: /feature/ });
    await expect(reopened.getByRole("button", { name: `Publish ${three.slice(0, 7)}` })).toBeVisible();
    await page.waitForTimeout(4500);
    await expect(reopened.getByRole("button", { name: `Publish ${three.slice(0, 7)}` }), "a late answer for the earlier opening is discarded").toBeVisible();
    await expect(reopened).toContainText(`Publish feature at ${three.slice(0, 7)}?`);
    await expect(reopened).not.toContainText(`Publish feature at ${two.slice(0, 7)}?`);
    await page.unroute("**/published-branches/preview?*");

    const four = w.commit("f/4.md", "4\n", "Fourth survey");
    w.push("feature");
    await page.route("**/published-branches/preview?*", (route) => route.fulfill({ status: 503, contentType: "application/json", body: '{"error":"unavailable"}' }));
    await reopened.getByRole("button", { name: `Publish ${three.slice(0, 7)}` }).click();
    await expect(reopened.getByRole("alert").filter({ hasText: "Nothing was published: feature moved since you opened this." })).toBeVisible();
    await expect(reopened.getByRole("alert").filter({ hasText: "Couldn't load what publishing does now, so nothing can be published until it loads." })).toBeVisible();
    await expect(reopened.getByRole("button", { name: /^Publish [0-9a-f]{7}$/ })).toBeDisabled();
    await page.unroute("**/published-branches/preview?*");
    await reopened.getByRole("button", { name: "Try again" }).click();
    await expect(reopened.getByRole("alert").filter({ hasText: `Nothing was published: feature moved to ${four.slice(0, 7)} since you opened this.` })).toBeVisible();
    await reopened.getByRole("button", { name: `Publish ${four.slice(0, 7)}` }).click();
    await expect(page.getByRole("status").filter({ hasText: `Published feature at ${four.slice(0, 7)}.` })).toBeVisible();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("withdraw a branch, and a publication whose branch was deleted", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    w.checkout("feature");
    const tip = w.commit("maps/a.md", "a\n", "Feature work");
    w.push("feature");
    w.checkout("old");
    const old = w.commit("old/a.md", "old\n", "Old work");
    w.push("old");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "feature", expectedRevision: tip });
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "old", expectedRevision: old });
    S.git(w.token, "push", "-q", "unbottle", ":refs/heads/old");
    const page = w.bob;
    await page.goto(`${S.url}/repos/atlas/branches`);
    await row(page, "feature").getByRole("button", { name: "Withdraw…" }).click();
    const panel = page.getByRole("form", { name: "Withdraw feature" });
    await expect(panel).toContainText("People without a grant lose access to it from their next request. What they already cloned or downloaded can't be recalled.");
    await panel.getByRole("button", { name: "Withdraw" }).click();
    await expect(row(page, "feature")).toContainText("not published");
    expect((await w.erin.request.get(`${S.url}/api/repos/atlas/blob?revision=feature&path=maps/a.md`)).status()).toBe(404);

    const orphans = page.getByRole("list", { name: "Published branches that no longer exist" });
    await expect(orphans).toContainText("old");
    await expect(orphans).toContainText(`published at ${old.slice(0, 7)}`);
    await orphans.getByRole("button", { name: "Withdraw…" }).click();
    await page.getByRole("form", { name: "Withdraw old" }).getByRole("button", { name: "Withdraw" }).click();
    await expect(page.getByRole("status").filter({ hasText: "Withdrew old." })).toBeVisible();
    await expect(orphans).toHaveCount(0);
    expect((await refs(S, w.alice)).publishedWithoutBranch).toEqual([]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("every refusal the server gives has its own message and a way forward", async ({ browser }, info) => {
  test.setTimeout(180_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    const page = w.bob;

    w.checkout("team");
    const team = w.commit("team/a.md", "a\n", "Team work");
    w.push("team");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "team", expectedRevision: team });
    S.git(w.token, "push", "-q", "unbottle", ":refs/heads/team");
    S.git(w.token, "checkout", "-q", "main");
    S.git(w.token, "branch", "-q", "-D", "team");
    w.checkout("team/v2");
    w.commit("team/b.md", "b\n", "Team v2");
    w.push("team/v2");
    await page.goto(`${S.url}/repos/atlas/branches`);
    await row(page, "team/v2").getByRole("button", { name: "Publish…" }).click();
    const conflict = page.getByRole("form", { name: "Publish team/v2" });
    await expect(conflict.getByRole("button", { name: /^Publish / })).toBeDisabled();
    await expect(conflict.getByRole("alert")).toContainText("Git can't hold both team and team/v2 as published branches, because one name is a folder of the other. Withdraw team first, then publish team/v2.");

    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/team");
    const lost = w.commit("lost/a.md", "lost\n", "Soon pruned");
    w.push("lost");
    w.checkout("lost2");
    const lost2 = w.commit("lost/b.md", "lost2\n", "Also pruned");
    w.push("lost2");
    for (const [name, sha] of [["lost", lost], ["lost2", lost2]]) {
      await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name, expectedRevision: sha });
      S.git(w.token, "push", "-q", "unbottle", `:refs/heads/${name}`);
    }
    const prune = () => {
      const stores = repoStore(S.data);
      expect(stores.length).toBeGreaterThan(0);
      for (const store of stores) {
        execFileSync("git", ["-C", store, "reflog", "expire", "--expire=now", "--all"], { stdio: "ignore" });
        execFileSync("git", ["-C", store, "-c", "gc.auto=1", "gc", "-q", "--prune=now"], { stdio: "ignore" });
      }
    };
    prune();
    w.checkout("fresh");
    w.commit("fresh/a.md", "fresh\n", "Fresh work");
    w.push("fresh");
    await page.reload();
    await row(page, "fresh").getByRole("button", { name: "Publish…" }).click();
    const several = page.getByRole("form", { name: "Publish fresh" });
    await several.getByRole("button", { name: /^Publish / }).click();
    await expect(several.getByRole("alert")).toContainText("The published commits of lost and lost2 are no longer in the repository");
    await expect(several.getByRole("alert")).toContainText("withdrawing or publishing one of them alone would still need the others. Push those commits back from a clone that has them, or ask an administrator to make the repository private");

    S.git(w.token, "push", "-q", "unbottle", `${lost2}:refs/heads/lost2`);
    await page.reload();
    await row(page, "fresh").getByRole("button", { name: "Publish…" }).click();
    const missing = page.getByRole("form", { name: "Publish fresh" });
    await missing.getByRole("button", { name: /^Publish / }).click();
    await expect(missing.getByRole("alert")).toContainText("The published commit of lost is no longer in the repository");
    await expect(missing.getByRole("alert")).toContainText("Withdraw lost, or publish it again at a commit the repository has, then try again.");
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/lost");

    await page.route("**/api/events", (route) => route.abort());
    await page.reload();
    await row(page, "fresh").getByRole("button", { name: "Publish…" }).click();
    const privateNow = page.getByRole("form", { name: "Publish fresh" });
    await expect(privateNow.getByLabel("What becomes readable")).toBeVisible();
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "private", confirm: "atlas" });
    await privateNow.getByRole("button", { name: /^Publish / }).click();
    await expect(privateNow.getByRole("alert").filter({ hasText: "This repository is private, so nothing can be published. An administrator can make it readable by the workspace on the Access page." }).first()).toBeVisible();
    await expect(privateNow.getByRole("button", { name: /^Publish [0-9a-f]{7}$/ })).toBeDisabled();

    await makeWorkspace(S, w);
    await page.reload();
    await row(page, "fresh").getByRole("button", { name: "Publish…" }).click();
    const off = page.getByRole("form", { name: "Publish fresh" });
    await expect(off.getByLabel("What becomes readable")).toBeVisible();
    await S.restart({ UNBOTTLE_REPO_VISIBILITY: "off" });
    await off.getByRole("button", { name: /^Publish / }).click();
    await expect(off.getByRole("alert").filter({ hasText: "Publishing is turned off on this server. Ask whoever runs Unbottle to turn on repository visibility." })).toBeVisible();
    await expect(off.getByRole("button", { name: /^Publish [0-9a-f]{7}$/ })).toBeDisabled();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("the published view: listed, Code and History of published branches, clone address, nothing else; unpublished and missing look alike; unavailable", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info, { changes: true });
  try {
    const w = await world(S, browser);
    w.checkout("secret");
    w.commit("secret.md", "classified\n", "Secret work");
    w.push("secret");
    await makeWorkspace(S, w);
    const sha = "a".repeat(40);
    w.checkout(sha, "main");
    const shaTip = w.commit("hex.md", "named like a commit\n", "A branch named like a commit");
    w.push(sha);
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: sha, expectedRevision: shaTip });
    const change = (await S.session(w.bob, "POST", "/api/repos/atlas/changes", { title: "Reviewed privately" })) as { id: string; head: string };
    const saved = (await S.session(w.bob, "POST", `/api/repos/atlas/changes/${change.id}/saves`, {
      expectedHead: change.head, idempotencyKey: `k-${randomBytes(4).toString("hex")}`, operations: [{ op: "put", path: "private.md", content: "under review\n" }],
    })) as { change: { head: string } };
    const reviewed = (await S.session(w.bob, "POST", `/api/repos/atlas/changes/${change.id}/review`, { expectedHead: saved.change.head })) as { pr: number };
    expect(reviewed.pr).toBeGreaterThan(0);
    const page = w.erin;
    expect((await page.request.get(`${S.url}/api/prs/${reviewed.pr}`)).status(), "the review PR of a change is invisible to the published view").toBe(404);
    const erinPrs = (await (await page.request.get(`${S.url}/api/prs?state=all`)).json()) as { id: number }[];
    expect(erinPrs.map((p) => p.id)).not.toContain(reviewed.pr);
    const erinRefs = JSON.stringify(await (await page.request.get(`${S.url}/api/repos/atlas/refs`)).json());
    expect(erinRefs).not.toContain("review");
    expect(erinRefs).not.toContain(change.id);
    await page.goto(`${S.url}/prs/${reviewed.pr}`);
    await expect(page.getByRole("alert").first()).toContainText(/not found|Not found/);
    await page.goto(`${S.url}/`);
    await expect(page.getByText("Reviewed privately")).toHaveCount(0);
    const inbox = page.getByRole("region", { name: "Repositories" }).getByRole("listitem").filter({ hasText: "atlas" });
    await expect(inbox).toContainText("published view");
    await expect(inbox).toContainText("Readable by the workspace");
    await expect(inbox).toContainText("Published branches only");
    await expect(inbox.getByRole("button")).toHaveCount(0);
    await expect(inbox.getByRole("link")).toHaveText(["atlas"]);
    await page.goto(`${S.url}/repos`);
    const item = page.getByRole("list", { name: "Repositories" }).getByRole("listitem").filter({ hasText: "atlas" });
    await expect(item).toContainText("published view");
    await expect(item).toContainText("Readable by the workspace");
    await item.getByRole("link").click();
    await expect(page.locator(".repo-head")).toContainText("published view");
    await expect(page.getByRole("note").filter({ hasText: "published view of atlas" })).toBeVisible();
    await expect(page.getByRole("navigation", { name: "Repository" }).getByRole("link")).toHaveText(["Code", "History"]);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    await page.getByRole("button", { name: "Clone" }).click();
    await expect(page.locator(".clone-box")).toContainText("/git/");
    await expect(page.locator(".clone-box")).toContainText("you can clone and fetch the published branches, but not push");
    await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "History" }).click();
    await expect(page.getByLabel("Commits")).toContainText("Start the atlas");
    await shot(page, "published-view");
    await page.goto(`${S.url}/repos/atlas`);
    await page.getByLabel("Branch or tag").selectOption({ label: sha });
    await expect(page.getByRole("link", { name: "hex.md" })).toBeVisible();
    await page.getByRole("link", { name: "hex.md" }).click();
    await expect(page.locator("main")).toContainText("named like a commit");

    const text = async (path: string) => {
      await page.goto(`${S.url}${path}`);
      await expect(page.getByRole("alert")).toContainText("Not found");
      return (await page.locator("main").innerText()).replaceAll("secret", "<name>").replaceAll("nothing-here", "<name>");
    };
    expect(await text("/repos/atlas?rev=secret")).toBe(await text("/repos/atlas?rev=nothing-here"));
    expect(await text("/repos/atlas?file=secret.md")).toBe(await text("/repos/atlas?file=nothing-here.md"));
    expect(await text("/repos/atlas/history?path=secret.md")).toBe(await text("/repos/atlas/history?path=nothing-here.md"));
    expect(await text("/repos/atlas/history?rev=secret")).toBe(await text("/repos/atlas/history?rev=nothing-here"));
    for (const tab of ["branches", "settings", "access"]) {
      await page.goto(`${S.url}/repos/atlas/${tab}`);
      await expect(page.getByRole("alert").first()).toContainText(/Not found|not found/);
    }

    const published = join(S.data, "mirrors", "published");
    const stores = repoStore(S.data);
    w.checkout("gone");
    const gone = w.commit("gone.md", "gone\n", "Gone soon");
    w.push("gone");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "gone", expectedRevision: gone });
    S.git(w.token, "push", "-q", "unbottle", ":refs/heads/gone");
    for (const store of stores) {
      execFileSync("git", ["-C", store, "reflog", "expire", "--expire=now", "--all"], { stdio: "ignore" });
      execFileSync("git", ["-C", store, "-c", "gc.auto=1", "gc", "-q", "--prune=now"], { stdio: "ignore" });
    }
    await S.restart({ UNBOTTLE_GIT_HTTP: "off" });
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    await page.getByRole("button", { name: "Clone" }).click();
    await expect(page.locator(".clone-box")).toContainText("Git access over HTTPS isn't enabled on this server, so the published branches can be read here but not cloned.");
    await expect(page.locator(".clone-box").getByRole("link")).toHaveCount(0);
    for (const d of readdirSync(published)) rmSync(join(published, d), { recursive: true, force: true });
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.getByRole("alert")).toContainText("Temporarily unavailable");
    await expect(page.getByRole("alert")).toContainText("The published view of this repository can't be served right now. Try again in a moment.");
    await expect(page.getByRole("alert").getByRole("button", { name: "Try again" })).toBeVisible();
    await expect(page.getByRole("navigation", { name: "Repository" }).getByRole("link")).toHaveText(["Code", "History"]);
    await expect(page.getByRole("button", { name: "Clone" })).toHaveCount(0);
    await expect(page.locator(".repo-head")).not.toContainText("published view");
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("the published view follows a withdrawal and a switch to private while open, without a reload", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    w.checkout("feature");
    const tip = w.commit("maps/a.md", "a\n", "Feature work");
    w.push("feature");
    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "feature", expectedRevision: tip });
    const page = w.erin;
    const marked = async () => page.evaluate(() => ((window as any).__sameDocument = true));
    const stillMarked = async () => expect(await page.evaluate(() => (window as any).__sameDocument), "no reload").toBe(true);
    await page.goto(`${S.url}/repos/atlas?rev=feature&path=maps`);
    await expect(page.getByRole("link", { name: "a.md" })).toBeVisible();
    await marked();
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/feature");
    await expect(page.getByRole("alert")).toContainText("Not found", { timeout: 15_000 });
    await expect(page.getByRole("link", { name: "a.md" })).toHaveCount(0);
    await stillMarked();

    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "feature", expectedRevision: tip });
    await page.goto(`${S.url}/repos/atlas/history?rev=feature`);
    await expect(page.getByLabel("Commits")).toContainText("Feature work");
    await marked();
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/feature");
    await expect(page.getByRole("alert")).toContainText("Not found", { timeout: 15_000 });
    await expect(page.getByText("Feature work")).toHaveCount(0);
    await stillMarked();

    await page.goto(`${S.url}/repos/atlas?rev=main`);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    await marked();
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/main");
    await expect(page.getByRole("alert")).toContainText("Not found", { timeout: 15_000 });
    await expect(page.getByRole("link", { name: "README.md" })).toHaveCount(0);
    await expect(page.locator("main")).not.toContainText("This repository is empty");
    await stillMarked();
    for (const path of ["/repos/atlas/history?rev=main", `/repos/atlas?rev=${w.base}`, "/repos/atlas?path=maps"]) {
      await page.goto(`${S.url}${path}`);
      await expect(page.getByRole("alert")).toContainText("Not found");
      await expect(page.locator("main")).not.toContainText(/empty|pushed yet|push the first/);
    }
    for (const path of ["/repos/atlas", "/repos/atlas/history"]) {
      await page.goto(`${S.url}${path}`);
      await expect(page.locator("main")).toContainText("Nothing is published");
      await expect(page.locator("main")).not.toContainText(/empty|pushed yet|push the first/);
    }

    await S.session(w.bob, "POST", "/api/repos/atlas/published-branches", { name: "main", expectedRevision: w.base });
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    await marked();
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "private", confirm: "atlas" });
    await expect(page.getByRole("alert")).toContainText("Not found", { timeout: 15_000 });
    await expect(page.getByRole("link", { name: "README.md" })).toHaveCount(0);
    await stillMarked();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a member of another workspace sees nothing", async ({ browser }, info) => {
  test.setTimeout(90_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await makeWorkspace(S, w);
    const olga = await S.open(browser, "olga@beta.example");
    await olga.goto(`${S.url}/repos`);
    await expect(olga.getByText("atlas")).toHaveCount(0);
    await olga.goto(`${S.url}/repos/atlas`);
    await expect(olga.getByRole("alert")).toContainText("Not found");
    expect((await olga.request.get(`${S.url}/api/repos/atlas`)).status()).toBe(404);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("phone width: the Access control, long branch names and subjects, a long publish confirmation and the published view never scroll sideways", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser, phone);
    const page = w.alice;
    await page.goto(`${S.url}/repos/atlas/access`);
    const section = page.getByRole("region", { name: "Who can read it" });
    await section.getByRole("button", { name: "Make readable by the workspace…" }).click();
    await expect(section.getByLabel("Type atlas to confirm")).toBeVisible();
    await noPageOverflow(page);
    await section.getByLabel("Type atlas to confirm").fill("atlas");
    await section.getByRole("button", { name: "Make readable by the workspace" }).click();
    await expect(section).toContainText("Readable by the workspace");
    await noPageOverflow(page);

    const long = `feature/${"w".repeat(120)}`;
    w.checkout(long);
    for (let i = 0; i < 25; i++) w.commit(`long/${i}.md`, `${i}\n`, `${"A very long commit subject that keeps going ".repeat(3)}${"Z".repeat(80)} ${i}`);
    w.push(long);
    await page.goto(`${S.url}/repos/atlas/branches`);
    await expect(row(page, long)).toContainText("not published");
    await noPageOverflow(page);
    await row(page, long).getByRole("button", { name: "Publish…" }).click();
    const panel = page.getByRole("form", { name: `Publish ${long}` });
    await expect(panel).toContainText("25 commits become readable");
    await shot(page, "phone-publish");
    await noPageOverflow(page);
    await panel.getByRole("button", { name: /^Publish / }).click();
    await expect(row(page, long)).toContainText("published at");
    await noPageOverflow(page);

    const erin = await S.open(browser, "erin@acme.example", phone);
    await erin.goto(`${S.url}/repos/atlas?rev=${encodeURIComponent(long)}`);
    await expect(erin.getByRole("link", { name: "long" })).toBeVisible();
    await noPageOverflow(erin);
    await erin.goto(`${S.url}/repos/atlas/history?rev=${encodeURIComponent(long)}`);
    await expect(erin.getByLabel("Commits")).toContainText("ZZZZ");
    await noPageOverflow(erin);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});
