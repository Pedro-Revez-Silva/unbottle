import { test, expect, type Browser, type BrowserContextOptions, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { connect, type Socket } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

const phone = { viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true };
const PNG = Buffer.from(
  "89504e470d0a1a0a0000000d4948445200000001000000010806000000" + "1f15c4890000000d4944415478da63f8ffff3f0005fe02fea7d6a4c70000000049454e44ae426082",
  "hex",
);

async function server(info: TestInfo, { publicRepos = true } = {}) {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  const work = mkdtempSync(join(tmpdir(), "unbottle-public-work-"));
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
    UNBOTTLE_REPO_VISIBILITY: "on",
    UNBOTTLE_PUBLIC_REPOS: publicRepos ? "on" : "off",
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
    url, work, errors, data: resolve(dir, "data"), dir,
    async open(b: Browser, email: string, context: BrowserContextOptions = {}) {
      const page = await (await b.newContext({ viewport: { width: 1440, height: 900 }, ...context })).newPage();
      page.on("pageerror", (e) => errors.push(e.message));
      await page.goto(url);
      await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
      await page.getByRole("button", { name: email }).click();
      await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
      return page;
    },
    async visitor(b: Browser, context: BrowserContextOptions = {}) {
      const page = await (await b.newContext({ viewport: { width: 1440, height: 900 }, ...context })).newPage();
      page.on("pageerror", (e) => errors.push(e.message));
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
    anonymousGit(...args: string[]) {
      return execFileSync("git", ["-c", "credential.helper=", ...args], { env: { ...env, GIT_ASKPASS: "/bin/false" }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
    },
    async restart(extra: Record<string, string>) {
      await stop(app.child);
      Object.assign(env, extra);
      app = launch("unbottle-server", [], `server-${children.length}.log`);
      await app.ready(`${url}/readyz`);
    },
    async close() {
      for (const child of children.reverse()) await stop(child);
      rmSync(work, { recursive: true, force: true });
    },
  };
}
type Server = Awaited<ReturnType<typeof server>>;

async function world(S: Server, browser: Browser) {
  const bob = await S.open(browser, "bob@acme.example");
  const erin = await S.open(browser, "erin@acme.example");
  const alice = await S.open(browser, "alice@acme.example");
  await S.session(alice, "POST", "/api/repos/native", { name: "atlas" });
  const access = (await S.session(alice, "GET", "/api/repos/atlas/access")) as { members: { userId: number; email?: string }[] };
  const uid = (email: string) => access.members.find((m) => m.email === email)!.userId;
  await S.session(alice, "PUT", `/api/repos/atlas/access/grants/${uid("bob@acme.example")}`, { permission: "write" });
  const token = await S.token(bob);
  const info = (await S.session(alice, "GET", "/api/repos/atlas")) as { id: number; clone: { http: string } };
  S.git(token, "init", "-q", "-b", "main");
  S.git(token, "remote", "add", "unbottle", info.clone.http);
  const write = (path: string, content: string | Buffer) => {
    mkdirSync(dirname(resolve(S.work, path)), { recursive: true });
    writeFileSync(resolve(S.work, path), content);
  };
  const commit = (files: Record<string, string | Buffer>, message: string) => {
    for (const [path, content] of Object.entries(files)) write(path, content);
    S.git(token, "add", "-A");
    S.git(token, "-c", "commit.gpgsign=false", "commit", "-qm", message);
    return S.git(token, "rev-parse", "HEAD");
  };
  const push = (branch: string) => S.git(token, "push", "-q", "-f", "unbottle", `HEAD:refs/heads/${branch}`);
  const checkout = (branch: string, from = "main") => S.git(token, "checkout", "-q", "-B", branch, from);
  const base = commit({ "README.md": "# Atlas\n\nMaps of the coast.\n", "maps/coast.txt": "The coastline\n", "maps/logo.png": PNG }, "Start the atlas");
  push("main");
  await S.session(alice, "PATCH", "/api/repos/atlas", { description: "Maps of the coast, for the survey team" });
  const makePublic = () => S.session(alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "public", confirm: "atlas" });
  const publish = (name: string, sha: string) => S.session(bob, "POST", "/api/repos/atlas/published-branches", { name, expectedRevision: sha });
  return { alice, bob, erin, token, id: info.id, base, commit, push, checkout, makePublic, publish, uid };
}

const ALLOWED = (url: URL, base: string) =>
  url.protocol === "data:" ||
  url.protocol === "blob:" ||
  (url.origin === base && (url.pathname.startsWith("/api/public/") || url.pathname.startsWith("/assets/") || url.pathname.startsWith("/public/") || url.pathname === "/favicon.ico"));

function watch(page: Page, base: string) {
  const outside: string[] = [];
  page.on("request", (r) => {
    const u = new URL(r.url());
    if (!ALLOWED(u, base)) outside.push(`${r.method()} ${r.url()}`);
  });
  return outside;
}

async function noPageOverflow(page: Page) {
  const [inner, scroll] = await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth]);
  expect(scroll, "the page itself never scrolls sideways").toBeLessThanOrEqual(inner);
}

test("a visitor reads a public repository: name, published branches, tree, a file, a raw download, history and a clone without credentials", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    w.checkout("survey");
    const survey = w.commit({ "survey/notes.md": "Chart the islands\n" }, "Chart the islands");
    w.push("survey");
    w.checkout("secret");
    w.commit({ "secret.md": "classified\n" }, "Secret work");
    w.push("secret");
    await w.makePublic();
    await w.publish("survey", survey);
    const page = await S.visitor(browser);
    const outside = watch(page, S.url);
    await page.goto(`${S.url}/public/repos/${w.id}`);
    await expect(page.getByRole("heading", { name: "atlas", level: 1 })).toBeVisible();
    await expect(page.locator("main")).toContainText("Maps of the coast, for the survey team");
    await expect(page.getByRole("note").filter({ hasText: "This is the public view of atlas" })).toBeVisible();
    await expect(page.getByRole("link", { name: "Sign in" })).toBeVisible();
    await expect(page.getByRole("navigation", { name: "Repository" }).getByRole("link")).toHaveText(["Code", "History"]);
    const options = await page.getByLabel("Branch or tag").locator("option").allTextContents();
    expect(options.map((o) => o.replace(" (default)", "")).sort()).toEqual(["main", "survey"]);
    await page.getByRole("link", { name: /^maps/ }).click();
    await page.getByRole("link", { name: /^coast\.txt/ }).click();
    await expect(page.locator("main")).toContainText("The coastline");
    await page.goto(`${S.url}/public/repos/${w.id}?file=maps/logo.png`);
    await expect(page.getByRole("img", { name: "Preview of logo.png" })).toBeVisible();
    const download = page.getByRole("link", { name: "Download" });
    const raw = await page.request.get(new URL((await download.getAttribute("href"))!, S.url).toString());
    expect(raw.status()).toBe(200);
    expect(Buffer.from(await raw.body()).equals(PNG)).toBe(true);
    await page.goto(`${S.url}/public/repos/${w.id}`);
    await page.getByLabel("Branch or tag").selectOption("survey");
    await expect(page.getByRole("link", { name: /^survey/ })).toBeVisible();
    await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "History" }).click();
    await expect(page.getByLabel("Commits")).toContainText("Start the atlas");
    await page.goto(`${S.url}/public/repos/${w.id}/history?rev=survey`);
    await expect(page.getByLabel("Commits")).toContainText("Chart the islands");
    await expect(page.getByLabel("Commits")).toContainText("Start the atlas");
    await expect(page.getByLabel("Commits")).not.toContainText("Secret work");
    await page.getByRole("button", { name: "Clone" }).click();
    const address = await page.getByRole("textbox", { name: "Clone URL (HTTPS)" }).inputValue();
    expect(address).toBe(`${S.url}/public/git/${w.id}.git`);
    await expect(page.locator(".clone-box")).toContainText("No account or password is needed");
    const into = resolve(S.dir, "anonymous-clone");
    S.anonymousGit("clone", "-q", address, into);
    expect(readFileSync(resolve(into, "README.md"), "utf8")).toBe("# Atlas\n\nMaps of the coast.\n");
    expect(S.anonymousGit("-C", into, "branch", "-r").split("\n").map((b) => b.trim()).filter((b) => !b.includes("->")).sort()).toEqual(["origin/main", "origin/survey"]);
    expect(existsSync(resolve(into, "secret.md"))).toBe(false);
    expect(outside, "a public page requests nothing outside the public namespace").toEqual([]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("public pages request only the public namespace and static files, for a visitor and for a signed-in member", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await w.makePublic();
    const visitor = await S.visitor(browser);
    const doc = await visitor.request.get(`${S.url}/public/repos/${w.id}/history`, { maxRedirects: 0 });
    const app = await visitor.request.get(`${S.url}/repos`, { maxRedirects: 0 });
    expect(doc.status()).toBe(200);
    expect(await doc.text()).toBe(await app.text());
    const headers = (r: typeof doc) => Object.fromEntries(Object.entries(r.headers()).filter(([k]) => !["date", "content-length", "x-request-id"].includes(k)));
    expect(headers(doc)).toEqual(headers(app));
    expect(doc.headers()["set-cookie"]).toBeUndefined();
    const member = await (await browser.newContext({ storageState: await w.alice.context().storageState() })).newPage();
    for (const page of [visitor, member]) {
      const outside = watch(page, S.url);
      await page.goto(`${S.url}/public/repos/${w.id}`);
      await expect(page.getByRole("heading", { name: "atlas", level: 1 })).toBeVisible();
      await page.getByRole("link", { name: /^maps/ }).click();
      await page.getByRole("link", { name: /^coast\.txt/ }).click();
      await expect(page.locator("main")).toContainText("The coastline");
      await page.getByRole("link", { name: "Permalink" }).click();
      await page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "History" }).click();
      await expect(page.getByLabel("Commits")).toContainText("Start the atlas");
      await page.getByRole("link", { name: /^Browse files at/ }).first().click();
      await page.getByRole("button", { name: "Clone" }).click();
      await page.reload();
      await expect(page.getByRole("heading", { name: "atlas", level: 1 })).toBeVisible();
      await page.goto(`${S.url}/public/repos/${w.id}?rev=nothing-here`);
      await expect(page.getByRole("alert")).toContainText("Not found");
      for (const path of ["/public/repos/999999/history", `/public/repos/${w.id}/extra`, "/public/repos/%C3/history", "/public/nothing"]) {
        await page.goto(`${S.url}${path}`);
        await expect(page.getByRole("alert")).toContainText("Not found");
      }
      await page.waitForTimeout(500);
      expect(outside, "requests outside the public namespace").toEqual([]);
      await expect(page.getByRole("button", { name: /^Account/ })).toHaveCount(0);
    }
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a repository that isn't public, or doesn't exist, and an unpublished or missing branch, commit or path all render the same not-found page", async ({ browser }, info) => {
  test.setTimeout(180_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    w.checkout("secret");
    const secret = w.commit({ "secret/plan.md": "classified\n" }, "Secret work");
    w.push("secret");
    await w.makePublic();
    await S.session(w.alice, "POST", "/api/repos/native", { name: "closed" });
    await S.session(w.alice, "POST", "/api/repos/native", { name: "team" });
    await S.session(w.alice, "PUT", "/api/repos/team/access/visibility", { visibility: "workspace", confirm: "team" });
    const closed = ((await S.session(w.alice, "GET", "/api/repos/closed")) as { id: number }).id;
    const team = ((await S.session(w.alice, "GET", "/api/repos/team")) as { id: number }).id;
    const page = await S.visitor(browser);
    const text = async (path: string, ...names: string[]) => {
      await page.goto(`${S.url}${path}`);
      await expect(page.getByRole("alert")).toContainText("Not found");
      let t = await page.locator("body").innerText();
      for (const n of names) t = t.replaceAll(n, "<name>");
      return t;
    };
    const absent = await text("/public/repos/999999");
    expect(await text(`/public/repos/${closed}`)).toBe(absent);
    expect(await text(`/public/repos/${team}`)).toBe(absent);
    expect(await text("/public/repos/abc")).toBe(absent);
    expect(await text(`/public/repos/${closed}/history`)).toBe(absent);
    expect(await text("/public/repos/999999/history")).toBe(absent);
    expect(await text(`/public/repos/${w.id}/extra`)).toBe(absent);
    expect(await text("/public/repos/%C3/history")).toBe(absent);
    expect(await text("/public/nothing")).toBe(absent);

    const missingSha = "0123456789abcdef0123456789abcdef01234567";
    expect(await text(`/public/repos/${w.id}?rev=secret`, "secret")).toBe(await text(`/public/repos/${w.id}?rev=nothing-here`, "nothing-here"));
    expect(await text(`/public/repos/${w.id}?rev=${secret}`, secret, secret.slice(0, 7))).toBe(await text(`/public/repos/${w.id}?rev=${missingSha}`, missingSha, missingSha.slice(0, 7)));
    expect(await text(`/public/repos/${w.id}?file=secret/plan.md`, "secret", "plan.md")).toBe(await text(`/public/repos/${w.id}?file=nothing/here.md`, "nothing", "here.md"));
    expect(await text(`/public/repos/${w.id}/history?rev=secret`, "secret")).toBe(await text(`/public/repos/${w.id}/history?rev=nothing-here`, "nothing-here"));

    await S.restart({ UNBOTTLE_PUBLIC_REPOS: "off" });
    expect(await text(`/public/repos/${w.id}`)).toBe(absent);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a withdrawal and a switch to workspace-readable take effect on the visitor's next navigation", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    w.checkout("survey");
    const survey = w.commit({ "survey/a.md": "alpha notes\n", "survey/b.md": "beta notes\n" }, "Survey");
    w.push("survey");
    await w.makePublic();
    await w.publish("survey", survey);
    const page = await S.visitor(browser);
    const outside = watch(page, S.url);
    const other = await S.visitor(browser);
    const otherOutside = watch(other, S.url);
    const listed = (p: Page) => p.getByLabel("Branch or tag").locator('optgroup[label="Branches"] option');
    await other.goto(`${S.url}/public/repos/${w.id}`);
    await expect(other.getByRole("link", { name: /^maps/ })).toBeVisible();
    await expect.poll(async () => (await listed(other).allTextContents()).sort()).toEqual(["main (default)", "survey"]);
    await page.goto(`${S.url}/public/repos/${w.id}?rev=${survey}&file=survey/a.md`);
    await expect(page.locator("main")).toContainText("alpha notes");
    await page.getByRole("navigation", { name: "Location" }).getByRole("link", { name: "survey", exact: true }).click();
    await expect(page.getByRole("link", { name: /^b\.md/ })).toBeVisible();
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/survey");
    await page.goBack();
    await expect(page.getByRole("alert")).toContainText("Not found");
    await expect(page.locator("body")).not.toContainText("alpha notes");
    await page.goForward();
    await expect(page.getByRole("alert")).toContainText("Not found");
    await expect(page.getByRole("link", { name: /^b\.md/ })).toHaveCount(0);
    await expect(listed(page), "a read that finds the shown branch unpublished re-reads the list").toHaveText(["main (default)"]);
    await other.getByRole("link", { name: /^maps/ }).click();
    await expect(other.getByRole("link", { name: /^coast\.txt/ })).toBeVisible();
    await expect(listed(other), "the next navigation re-reads the published branches").toHaveText(["main (default)"]);
    expect(otherOutside).toEqual([]);
    await page.goto(`${S.url}/public/repos/${w.id}`);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "workspace", confirm: "atlas" });
    await page.getByRole("link", { name: /^maps/ }).click();
    await expect(page.getByRole("alert")).toContainText("Not found");
    await expect(page.getByRole("heading", { name: "atlas" })).toHaveCount(0);
    const shown = await page.locator("body").innerText();
    await page.reload();
    await expect(page.getByRole("alert")).toContainText("Not found");
    expect(await page.locator("body").innerText()).toBe(shown);
    await page.goto(`${S.url}/public/repos/999999`);
    await expect(page.getByRole("alert")).toContainText("Not found");
    expect(await page.locator("body").innerText(), "the same page as a repository that doesn't exist").toBe(shown);
    expect(outside).toEqual([]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("only the lower-case /public/ addresses are public pages; other cases behave as unknown member addresses, and public pages never ask for a session", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    await w.makePublic();
    const visitor = await S.visitor(browser);
    const member = await (await browser.newContext({ storageState: await w.alice.context().storageState() })).newPage();
    for (const page of [visitor, member]) {
      const sessionRequests: string[] = [];
      page.on("request", (r) => {
        const path = new URL(r.url()).pathname;
        if (path === "/api/me" || path === "/api/events") sessionRequests.push(path);
      });
      await page.goto(`${S.url}/no/such/page`);
      await expect(page.getByText(/Sign in to Unbottle|Page not found/).first()).toBeVisible();
      const unknown = await page.locator("#root").innerText();
      for (const path of [`/Public/repos/${w.id}`, `/PUBLIC/repos/${w.id}/history`, `/pubLic/repos/${w.id}`]) {
        await page.goto(`${S.url}${path}`);
        await expect(page.getByText(/Sign in to Unbottle|Page not found/).first()).toBeVisible();
        await expect(page.getByRole("note").filter({ hasText: "This is the public view" })).toHaveCount(0);
        expect(await page.locator("#root").innerText(), `${path} renders as an unknown member address`).toBe(unknown);
      }
      sessionRequests.length = 0;
      for (const path of [`/public/repos/${w.id}`, `/public/repos/${w.id}/history`, `/public/Repos/${w.id}`, `/public/repos/${w.id}/extra`, "/public/repos/%C3", "/public/", `/%70ublic/repos/${w.id}`]) {
        await page.goto(`${S.url}${path}`);
        await expect(page.getByRole("heading", { name: "atlas", level: 1 }).or(page.getByRole("alert"))).toBeVisible();
      }
      await page.waitForTimeout(500);
      expect(sessionRequests, "public pages never ask for the session or the event stream").toEqual([]);
    }
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("a branch list read before a withdrawal is not shown once a read finds the branch unpublished", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    w.checkout("survey");
    const survey = w.commit({ "survey/a.md": "alpha notes\n" }, "Survey");
    w.push("survey");
    await w.makePublic();
    await w.publish("survey", survey);
    const page = await S.visitor(browser);
    const outside = watch(page, S.url);
    let refsRead = false;
    let releaseRefs = () => {};
    const refsHeld = new Promise<void>((done) => (releaseRefs = done));
    let withdrawn = () => {};
    const afterWithdrawal = new Promise<void>((done) => (withdrawn = done));
    await page.route(/\/api\/public\/repos\/\d+\/refs/, async (route) => {
      const answer = await route.fetch();
      refsRead = true;
      await refsHeld;
      await route.fulfill({ response: answer });
    }, { times: 1 });
    await page.route(/\/api\/public\/repos\/\d+\/tree/, async (route) => {
      await afterWithdrawal;
      await route.continue();
    });
    await page.goto(`${S.url}/public/repos/${w.id}?rev=survey&path=survey`);
    await expect.poll(() => refsRead, { message: "the branch list was read while survey was published" }).toBe(true);
    await S.session(w.bob, "DELETE", "/api/repos/atlas/published-branches/survey");
    withdrawn();
    await expect(page.getByRole("alert")).toContainText("Not found");
    releaseRefs();
    const listed = page.getByLabel("Branch or tag").locator('optgroup[label="Branches"] option');
    await expect(listed).toHaveText(["main (default)"]);
    await page.waitForTimeout(1000);
    await expect(listed).toHaveText(["main (default)"]);
    expect(outside).toEqual([]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

function holdRaw(url: string, path: string): Promise<Socket> {
  const u = new URL(url);
  return new Promise((ok, fail) => {
    const socket = connect(Number(u.port), u.hostname, () => {
      socket.write(`GET ${path} HTTP/1.1\r\nHost: ${u.host}\r\n\r\n`);
      socket.pause();
      ok(socket);
    });
    socket.once("error", fail);
  });
}

test("a busy public namespace and an unavailable published copy show a plain try-again state, and the retry works", async ({ browser }, info) => {
  test.setTimeout(180_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    w.commit({ "big.bin": randomBytes(20 * 1024 * 1024 - 1024) }, "A large file");
    w.push("main");
    await w.makePublic();
    const page = await S.visitor(browser);
    await page.goto(`${S.url}/public/repos/${w.id}`);
    await expect(page.getByRole("link", { name: "README.md" })).toBeVisible();
    const head = ((await (await page.request.get(`${S.url}/api/public/repos/${w.id}`)).json()) as { head: { id: string } }).head.id;
    const rawPath = `/api/public/repos/${w.id}/raw?revision=${head}&path=big.bin`;
    const held = await Promise.all(Array.from({ length: 16 }, () => holdRaw(S.url, rawPath)));
    await expect
      .poll(
        async () => {
          const status = (await page.request.get(`${S.url}/api/public/repos/${w.id}`)).status();
          if (status !== 503) held.push(await holdRaw(S.url, rawPath));
          return status;
        },
        { message: "every public read slot is held by a stalled download" },
      )
      .toBe(503);
    await page.reload();
    await expect(page.getByRole("alert")).toContainText("Temporarily unavailable");
    await expect(page.getByRole("alert")).toContainText("Unbottle is busy right now. Try again shortly.");
    for (const s of held) s.destroy();
    await expect.poll(async () => (await page.request.get(`${S.url}/api/public/repos/${w.id}`)).status()).toBe(200);
    await expect(async () => {
      await page.getByRole("button", { name: "Try again" }).click({ timeout: 2_000 });
      await expect(page.getByRole("link", { name: "README.md" })).toBeVisible({ timeout: 3_000 });
    }).toPass({ timeout: 30_000 });

    const published = join(S.data, "mirrors", "published");
    for (const d of readdirSync(published)) rmSync(join(published, d), { recursive: true, force: true });
    await page.reload();
    await expect(page.getByRole("alert")).toContainText("Temporarily unavailable");
    await expect(page.getByRole("alert")).toContainText("can't be served right now");
    await expect(page.getByRole("alert").getByRole("button", { name: "Try again" })).toBeVisible();
    expect((await w.erin.request.get(`${S.url}/api/repos/atlas`)).status()).toBe(200);
    await expect(async () => {
      await page.getByRole("button", { name: "Try again" }).click({ timeout: 2_000 });
      await expect(page.getByRole("link", { name: "README.md" })).toBeVisible({ timeout: 3_000 });
    }).toPass({ timeout: 30_000 });
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("file content on public pages is shown as text: HTML, Markdown and SVG are never rendered and a script in a name never runs", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const evil = `<img src=x onerror="window.__pwned=1">`;
    w.commit(
      {
        "page.html": `<!doctype html><script>window.__pwned=2</script><h1 id="rendered">Rendered</h1>\n`,
        "notes.md": "# Heading\n\n**bold** <script>window.__pwned=3</script>\n",
        "art.svg": `<svg xmlns="http://www.w3.org/2000/svg" onload="window.__pwned=4"><script>window.__pwned=5</script><circle r="4"/></svg>\n`,
        [`odd/${evil}.txt`]: "a file with markup in its name\n",
      },
      "Files that look like markup",
    );
    w.push("main");
    await w.makePublic();
    const page = await S.visitor(browser);
    await page.goto(`${S.url}/public/repos/${w.id}?file=page.html`);
    await expect(page.locator("main")).toContainText("<script>window.__pwned=2</script>");
    await expect(page.locator("#rendered")).toHaveCount(0);
    await page.goto(`${S.url}/public/repos/${w.id}?file=notes.md`);
    await expect(page.locator("main")).toContainText("# Heading");
    await expect(page.locator("main")).toContainText("**bold**");
    await page.goto(`${S.url}/public/repos/${w.id}?file=art.svg`);
    await expect(page.locator("main")).toContainText("<circle r=\"4\"/>");
    await expect(page.locator("main svg circle")).toHaveCount(0);
    await expect(page.locator('main img[src*="art.svg"]')).toHaveCount(0);
    await page.goto(`${S.url}/public/repos/${w.id}?path=odd`);
    await expect(page.locator("main")).toContainText(`${evil}.txt`);
    await page.getByRole("link", { name: /a file with markup|onerror/ }).click();
    await expect(page.locator("main")).toContainText("a file with markup in its name");
    await expect(page.locator('main img[src="x"]')).toHaveCount(0);
    expect(await page.evaluate(() => (window as unknown as { __pwned?: number }).__pwned)).toBeUndefined();
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("members with the full view see the public address only while the public level is in effect", async ({ browser }, info) => {
  test.setTimeout(180_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const page = w.alice;
    const words = { private: "Private", workspace: "Readable by the workspace", public: "Public" } as const;
    const linkShown = async (level: keyof typeof words) => {
      await page.goto(`${S.url}/repos/atlas/access`);
      const section = page.getByRole("region", { name: "Who can read it" });
      await expect(page.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Access" })).toBeVisible();
      await expect(section).toContainText(words[level]);
      const copy = await section.getByRole("textbox", { name: "Public address" }).count();
      expect(await section.getByRole("textbox", { name: "Public Git address" }).count(), level).toBe(copy);
      await page.goto(`${S.url}/repos/atlas`);
      await expect(page.locator(`.repo-head [data-visibility="${level}"]`)).toBeVisible();
      const header = await page.getByRole("link", { name: "Public page ↗" }).count();
      return [copy, header];
    };
    expect(await linkShown("private"), "private").toEqual([0, 0]);
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "workspace", confirm: "atlas" });
    expect(await linkShown("workspace"), "workspace-readable").toEqual([0, 0]);
    await S.session(w.alice, "PUT", "/api/repos/atlas/access/visibility", { visibility: "public", confirm: "atlas" });
    expect(await linkShown("public"), "public").toEqual([1, 1]);
    await page.goto(`${S.url}/repos/atlas/access`);
    await expect(page.getByRole("textbox", { name: "Public address" })).toHaveValue(`${S.url}/public/repos/${w.id}`);
    await expect(page.getByRole("textbox", { name: "Public Git address" })).toHaveValue(`${S.url}/public/git/${w.id}.git`);
    await page.goto(`${S.url}/repos/atlas`);
    await expect(page.getByRole("link", { name: "Public page ↗" })).toHaveAttribute("href", `/public/repos/${w.id}`);
    await page.getByRole("button", { name: "Clone" }).click();
    await expect(page.getByRole("textbox", { name: "Clone URL (HTTPS)" })).toHaveValue(`${S.url}/git/${w.id}.git`);

    await w.erin.goto(`${S.url}/repos/atlas`);
    await expect(w.erin.locator(".repo-head")).toContainText("published view");
    await expect(w.erin.getByRole("link", { name: "Public page ↗" })).toHaveCount(0);
    await w.erin.getByRole("button", { name: "Clone" }).click();
    await expect(w.erin.getByRole("textbox", { name: "Clone URL (HTTPS)" })).toHaveValue(`${S.url}/git/${w.id}.git`);

    await S.restart({ UNBOTTLE_PUBLIC_REPOS: "off" });
    expect(await linkShown("workspace"), "recorded as public, not in effect").toEqual([0, 0]);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});

test("phone width: public pages with a long path and a long line never scroll sideways", async ({ browser }, info) => {
  test.setTimeout(150_000);
  const S = await server(info);
  try {
    const w = await world(S, browser);
    const deep = `${"deeply-nested-folder-name/".repeat(6)}a-file-with-a-rather-long-name-that-keeps-going.ts`;
    w.commit({ [deep]: `export const line = "${"x".repeat(600)}";\n` }, `${"A long commit subject that keeps going ".repeat(4)}end`);
    w.push("main");
    await w.makePublic();
    const page = await S.visitor(browser, phone);
    await page.goto(`${S.url}/public/repos/${w.id}`);
    await expect(page.getByRole("heading", { name: "atlas", level: 1 })).toBeVisible();
    await noPageOverflow(page);
    await page.goto(`${S.url}/public/repos/${w.id}?file=${encodeURIComponent(deep)}`);
    await expect(page.locator("main")).toContainText("export const line");
    await noPageOverflow(page);
    await page.goto(`${S.url}/public/repos/${w.id}?path=${encodeURIComponent(deep.split("/").slice(0, -1).join("/"))}`);
    await expect(page.getByRole("link", { name: /a-file-with-a-rather-long-name/ })).toBeVisible();
    await noPageOverflow(page);
    await page.goto(`${S.url}/public/repos/${w.id}/history`);
    await expect(page.getByLabel("Commits")).toContainText("A long commit subject");
    await noPageOverflow(page);
    await page.getByRole("button", { name: "Clone" }).click();
    await noPageOverflow(page);
    expect(S.errors).toEqual([]);
  } finally {
    await S.close();
  }
});
