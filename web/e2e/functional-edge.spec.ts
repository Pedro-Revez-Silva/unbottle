import { mkdirSync } from "node:fs";
import { randomBytes } from "node:crypto";
import { createServer } from "node:http";
import { resolve } from "node:path";
import type { Page } from "@playwright/test";
import { test, expect, port, start, stop } from "./fixtures";

// Simulations are marked in test names. Picker POST is always intercepted so it
// cannot fetch a github.com git URL; successful Add proves UI behavior only.
async function shot(page: Page, name: string) {
  const dir = process.env.UNBOTTLE_EDGE_EVIDENCE;
  if (dir) { mkdirSync(dir, { recursive: true }); await page.screenshot({ path: resolve(dir, `${name}.png`), fullPage: true }); }
}

test("startup loading and identity/server/host cards recover (simulated reads)", async ({ app, page }) => {
  await app.signIn(page);
  let release!: () => void;
  const gate = new Promise<void>((r) => { release = r; });
  await page.route(`${app.url}/api/me`, async (r) => { await gate; await r.continue(); });
  await page.goto(app.url, { waitUntil: "domcontentloaded" });
  await expect(page.locator('.boot[aria-busy="true"]')).toBeVisible(); await shot(page, "01-loading");
  release(); await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
  await page.unroute(`${app.url}/api/me`);
  for (const s of [
    { status: 503, reason: "identity_unverified", heading: "Can't verify your workspace access" },
    { status: 500, reason: "", heading: "Can't reach Unbottle" },
    { status: 403, reason: "host", heading: "Open Unbottle on localhost" },
  ]) {
    await page.route(`${app.url}/api/me`, (r) => r.fulfill({ status: s.status, json: { error: "Synthetic identity failure", reason: s.reason } }));
    await page.reload(); await expect(page.getByRole("alert").getByRole("heading", { name: s.heading, exact: true })).toBeVisible();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toHaveCount(0); await shot(page, `01-${s.reason || "server"}`);
    await page.unroute(`${app.url}/api/me`);
    if (s.reason !== "host") await page.getByRole("button", { name: "Try again", exact: true }).click(); else await page.reload();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
  }
});

test("degraded identity and stored access notices across routes (simulated me)", async ({ app, page }) => {
  await app.signIn(page);
  await page.route(`${app.url}/api/me`, async (r) => {
    const response = await r.fetch(); const me = await response.json();
    await r.fulfill({ response, json: { ...me, identity: { degraded: true, verifiedAt: new Date().toISOString(), leaseHours: 4 }, accessVerifiedAt: new Date().toISOString(), accessLeaseHours: 2, githubLink: { ...me.githubLink, stale: true } } });
  });
  await page.reload(); const notice = page.locator('.identity-banner[role="status"]');
  await expect(notice).toContainText("membership was last confirmed"); await expect(notice).toContainText("at most 4 h");
  await expect(notice).toContainText("honoured for up to 2 h"); await expect(notice).toContainText("changes are saved and copied to GitHub later");
  await page.getByRole("link", { name: "Settings", exact: true }).click(); await expect(notice).toContainText("identity provider can't be reached");
  await shot(page, "02-degraded-settings"); await page.setViewportSize({ width: 390, height: 844 });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true); await shot(page, "02-degraded-phone");
});

test("inbox error retries to persisted PRs (simulated failure only)", async ({ app, page }) => {
  await app.signIn(page); const pr = await app.createPR(page);
  await page.route(`${app.url}/api/inbox`, (r) => r.fulfill({ status: 503, json: { error: "Synthetic inbox outage" } }));
  await page.reload(); const alert = page.getByRole("alert").filter({ hasText: "Couldn't load pull requests" });
  await expect(alert).toContainText("Synthetic inbox outage"); await shot(page, "03-inbox-error");
  await page.unroute(`${app.url}/api/inbox`); await alert.getByRole("button", { name: "Try again", exact: true }).click();
  await expect(page.getByRole("link").filter({ hasText: pr.title })).toBeVisible(); await expect(alert).toHaveCount(0); await shot(page, "03-inbox-recovered");
});

test("GitHub picker empty, error/retry, pagination, server search and Add (simulated lists and Add)", async ({ app, page }) => {
  await app.signIn(page); let state = "empty", added = false, addFails = true; const pages: number[] = []; const queries: string[] = [];
  let releaseSearch: (() => void) | null = null;
  let holdFirstSearch = true;
  const catalog = [
    ...Array.from({ length: 7 }, (_, i) => ({ id: 100 + i, fullName: `fixture/edge-1-${i}`, private: true, permission: "write" })),
    { id: 200, fullName: "fixture/shelfarr", private: true, permission: "write" },
  ];
  await page.route(`${app.url}/api/github/repos?*`, async (r) => {
    const u = new URL(r.request().url());
    const p = Number(u.searchParams.get("page") || "1");
    const q = (u.searchParams.get("q") || "").trim();
    if (state === "error") return r.fulfill({ status: 503, json: { error: "Synthetic catalog outage" } });
    if (q) {
      queries.push(q);
      if (holdFirstSearch) {
        holdFirstSearch = false;
        await new Promise<void>((resolve) => { releaseSearch = resolve; });
      }
      const needle = q.toLowerCase();
      const repositories = catalog
        .filter((repo) => repo.fullName.toLowerCase().includes(needle))
        .map((repo) => ({ ...repo, registered: added && repo.fullName === "fixture/shelfarr" }));
      return r.fulfill({ json: { repositories, nextPage: 0 } });
    }
    pages.push(p);
    const slice = state === "empty" ? [] : p === 1 ? catalog.slice(0, 7) : catalog.slice(7);
    const repositories = slice.map((repo) => ({ ...repo, registered: added && repo.fullName === "fixture/shelfarr" }));
    await r.fulfill({ json: { repositories, nextPage: state === "list" && p === 1 ? 2 : 0 } });
  });
  await page.route(`${app.url}/api/repos`, async (r) => {
    if (r.request().method() !== "POST") return r.continue();
    expect(r.request().postDataJSON()).toMatchObject({ source: "fixture/shelfarr" });
    if (addFails) return r.fulfill({ status: 503, json: { error: "Synthetic registration failure" } });
    added = true; await r.fulfill({ json: { name: "shelfarr", source: "fixture/shelfarr" } });
  });
  const open = () => page.getByRole("button", { name: "Choose from your GitHub repositories…", exact: true }).click();
  await open(); await expect(page.locator(".gh-picker")).toContainText("GitHub didn't return any repositories"); await shot(page, "04-picker-empty");
  state = "error"; await page.reload(); await open(); await expect(page.locator(".gh-picker").getByRole("alert")).toContainText("Synthetic catalog outage"); await shot(page, "04-picker-error");
  state = "list"; await page.locator(".gh-picker").getByRole("button", { name: "Try again", exact: true }).click();
  const list = page.getByRole("list", { name: "Your GitHub repositories", exact: true }); await expect(list.locator("li")).toHaveCount(7);
  await page.getByRole("searchbox", { name: "Filter your GitHub repositories", exact: true }).fill("SHELFARR");
  await expect(page.locator(".gh-picker")).toContainText("Searching your GitHub repositories");
  await expect(page.locator(".gh-picker")).not.toContainText("No loaded repository matches");
  await expect.poll(() => releaseSearch !== null).toBe(true);
  releaseSearch!();
  await expect(list.locator("li")).toHaveCount(1);
  await expect(list.locator("li")).toContainText("fixture/shelfarr");
  expect(queries).toContain("SHELFARR");
  await page.getByRole("button", { name: "Add fixture/shelfarr", exact: true }).click(); await expect(page.locator(".gh-picker").getByRole("alert")).toContainText("Synthetic registration failure");
  addFails = false; await page.getByRole("button", { name: "Add fixture/shelfarr", exact: true }).click();
  await expect(list.locator("li")).toContainText("Added"); await shot(page, "04-picker-added-simulated");
  await page.getByRole("searchbox").fill("missing-synthetic-repo"); await expect(page.locator(".gh-picker")).toContainText("No GitHub repository matches");
  await page.getByRole("searchbox").fill(""); await expect(list.locator("li")).toHaveCount(7);
  await page.getByRole("button", { name: "Load more", exact: true }).click(); await expect(list.locator("li")).toHaveCount(8); expect(pages).toContain(2);
  await page.locator(".gh-picker").getByRole("button", { name: "Close", exact: true }).click(); await expect(page.locator(".gh-picker")).toHaveCount(0);
  expect(await app.api(page, "GET", "/api/repos")).toHaveLength(1);
});

test("access 404, error/retry and real bot transport confirmation persistence", async ({ app, page }) => {
  await fetch(`${app.github}/_fake/permission?repo=fixture/project&login=author&perm=admin`, { method: "POST" }); await app.signIn(page);
  await page.goto(`${app.url}/repos/does-not-exist/access`); await expect(page.getByRole("alert")).toContainText("Repository not found");
  await expect(page.getByRole("alert").getByRole("button", { name: "Try again" })).toHaveCount(0); await shot(page, "05-access-404");
  await page.route(`${app.url}/api/repos/project/access`, (r) => r.fulfill({ status: 503, json: { error: "Synthetic access read outage" } }));
  await page.goto(`${app.url}/repos/project/access`); await expect(page.getByRole("alert")).toContainText("Couldn't load access settings");
  await page.unroute(`${app.url}/api/repos/project/access`); await page.getByRole("button", { name: "Try again", exact: true }).click();
  await page.getByRole("button", { name: "Send copies through the bot…", exact: true }).click();
  const confirm = page.getByRole("button", { name: "Send through the bot", exact: true }); await expect(confirm).toBeDisabled();
  await page.getByLabel("Type project to confirm", { exact: true }).fill("wrong"); await expect(confirm).toBeDisabled();
  await page.getByLabel("Type project to confirm", { exact: true }).fill("project"); await confirm.click();
  await expect.poll(async () => (await app.api(page, "GET", "/api/repos/project/access") as { transport: string }).transport).toBe("bot");
  await page.reload(); await expect(page.getByRole("button", { name: "Send copies as each person…", exact: true })).toBeVisible();
  await expect(page.locator(".repo-access")).toContainText("don't count as GitHub approvals"); await shot(page, "05-bot-persisted");
  await page.getByRole("button", { name: "Send copies as each person…", exact: true }).click(); await page.getByLabel("Type project to confirm", { exact: true }).fill("project");
  await page.getByRole("button", { name: "Send as each person", exact: true }).click();
  await expect.poll(async () => (await app.api(page, "GET", "/api/repos/project/access") as { transport: string }).transport).toBe("user");
});

test("behind update shows real provider refusal then simulated acknowledgement", async ({ app, page }) => {
  await app.signIn(page); const pr = await app.createPR(page);
  await page.route(`${app.url}/api/prs/${pr.id}/status`, async (r) => { const response = await r.fetch(); const st = await response.json(); await r.fulfill({ response, json: { ...st, merge: { ...st.merge, mergeableState: "behind" } } }); });
  await page.goto(`${app.url}/prs/${pr.id}`); await page.getByRole("button", { name: "Merge…", exact: true }).click();
  const merge = page.getByRole("dialog", { name: "Merge", exact: true }); await expect(merge).toContainText("Branch is behind main");
  const reply = page.waitForResponse(`${app.url}/api/prs/${pr.id}/update-branch`); await merge.getByRole("button", { name: "Update branch", exact: true }).click();
  expect((await reply).status()).toBe(409); // loopback fake lacks GitHub update-branch
  await expect(merge.getByRole("alert")).toContainText("Couldn't update the branch"); await shot(page, "06-update-refused");
  await page.route(`${app.url}/api/prs/${pr.id}/update-branch`, (r) => r.fulfill({ json: { status: "updating" } }));
  await merge.getByRole("button", { name: "Update branch", exact: true }).click(); await expect(merge.getByRole("button", { name: "Update requested", exact: true })).toBeVisible();
  await expect(merge.getByRole("alert")).toHaveCount(0); await shot(page, "06-update-ack-simulated");
});

test("suggestion batch clear keeps head then submit commits both changes together", async ({ app, page }) => {
  await app.signIn(page); const pr = await app.createPR(page);
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: '```suggestion\n\treturn "Batch greeting"\n```', filePath: "greeting.go", line: 4, side: "RIGHT" });
  await app.api(page, "POST", `/api/prs/${pr.id}/comments`, { body: '```suggestion\n\tif Message() == "" { t.Fatal("batch empty greeting") }\n```', filePath: "greeting_test.go", line: 6, side: "RIGHT" });
  await page.goto(`${app.url}/prs/${pr.id}`); await page.getByRole("tab", { name: /^Conversation/ }).click();
  const boxes = page.locator(".conversation").getByRole("checkbox", { name: "Add to batch", exact: true }); await expect(boxes).toHaveCount(2);
  await boxes.nth(0).check(); await boxes.nth(1).check(); const bar = page.getByRole("region", { name: "Suggestions to commit", exact: true });
  await expect(bar).toContainText("2 suggestions selected"); await bar.getByRole("button", { name: "Clear", exact: true }).click();
  await expect(bar).toHaveCount(0); await expect(boxes.nth(0)).not.toBeChecked(); await expect(boxes.nth(1)).not.toBeChecked(); expect(app.git("rev-parse", "feature/greeting")).toBe(app.head);
  await boxes.nth(0).check(); await boxes.nth(1).check(); await shot(page, "07-batch-selected"); await bar.getByRole("button", { name: "Commit as one change", exact: true }).click();
  await expect.poll(() => app.git("show", "feature/greeting:greeting.go")).toContain('return "Batch greeting"');
  expect(app.git("show", "feature/greeting:greeting_test.go")).toContain('t.Fatal("batch empty greeting")'); expect(app.git("rev-list", "--count", `${app.head}..feature/greeting`)).toBe("1");
  await expect(bar).toHaveCount(0); await page.reload(); await expect(page.locator(".diff-pane")).toContainText("Batch greeting"); await shot(page, "07-batch-committed");
});

test("Settings clipboard rejection retains a selectable usable token", async ({ app, page }) => {
  await app.signIn(page); await page.getByRole("link", { name: "Settings", exact: true }).click();
  await page.getByLabel("Token name", { exact: true }).fill("Synthetic copy fallback"); await page.getByRole("button", { name: "Create token", exact: true }).click();
  const token = await page.locator("code.token").textContent(); if (!token) throw new Error("No token displayed");
  await page.evaluate(() => Object.defineProperty(navigator.clipboard, "writeText", { configurable: true, value: () => Promise.reject(new DOMException("Synthetic denial", "NotAllowedError")) }));
  await page.getByRole("button", { name: "Copy", exact: true }).click(); await expect(page.locator(".token-created")).toContainText("The browser blocked copying; select the token and copy it.");
  await page.locator("code.token").selectText(); expect(await page.evaluate(() => window.getSelection()?.toString())).toBe(token);
  expect((await fetch(`${app.url}/api/me`, { headers: { Authorization: `Bearer ${token}` } })).status).toBe(200);
  await page.locator("code.token").evaluate((el) => { (el as HTMLElement).style.visibility = "hidden"; }); // redact even synthetic token in capture
  await shot(page, "08-clipboard-token-hidden"); await page.getByRole("button", { name: "Done", exact: true }).click(); await expect(page.locator("code.token")).toHaveCount(0);
});

test("server-rendered setup validates organization and renders manifest handoff", async ({ page }, info) => {
  const url = `http://127.0.0.1:${await port()}`; const github = `http://127.0.0.1:${await port()}`; const dir = info.outputPath("testdata"); mkdirSync(dir, { recursive: true });
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_CONFIG)/.test(key)));
  const externalCalls: string[] = [];
  const denyProxy = createServer((request, response) => { externalCalls.push(request.url ?? ""); response.writeHead(502).end(); });
  denyProxy.on("connect", (request, socket) => { externalCalls.push(request.url ?? ""); socket.end("HTTP/1.1 502 Bad Gateway\r\n\r\n"); });
  await new Promise<void>((done) => denyProxy.listen(0, "127.0.0.1", done));
  const proxyAddress = denyProxy.address();
  if (!proxyAddress || typeof proxyAddress === "string") throw new Error("No proxy port");
  const proxy = `http://127.0.0.1:${proxyAddress.port}`;
  Object.assign(env, { HTTP_PROXY: proxy, HTTPS_PROXY: proxy, ALL_PROXY: proxy, http_proxy: proxy, https_proxy: proxy, all_proxy: proxy, NO_PROXY: "127.0.0.1,localhost", no_proxy: "127.0.0.1,localhost" });
  Object.assign(env, { UNBOTTLE_ADDR: url.slice(7), UNBOTTLE_PUBLIC_URL: url, UNBOTTLE_DATA_DIR: dir, GITHUB_TOKEN: "tok-setup", UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github });
  const fake = start(resolve(process.env.UNBOTTLE_E2E_BIN!, "unbottle-fakegh"), ["-addr", github.slice(7)], env, info.outputPath("setup-github.log"));
  await fake.ready(`${github}/api/v3/user`);
  const server = start(resolve(process.env.UNBOTTLE_E2E_BIN!, "unbottle-server"), [], env, info.outputPath("setup.log"));
  try {
    await server.ready(`${url}/readyz`); await page.goto(`${url}/setup`); await expect(page.getByRole("heading", { name: "Set up GitHub sign-in", exact: true })).toBeVisible();
    await page.getByLabel("Organization (optional)").fill("invalid/org"); await page.getByRole("button", { name: "Continue", exact: true }).click();
    await expect(page.getByRole("alert")).toContainText("doesn't look like a GitHub organization name"); await shot(page, "09-setup-validation");
    await page.getByLabel("Organization (optional)").fill("synthetic-org"); await page.getByLabel("App name", { exact: true }).fill("Synthetic Unbottle"); await page.getByRole("button", { name: "Continue", exact: true }).click();
    await expect(page.getByRole("button", { name: "Create the App on GitHub", exact: true })).toBeVisible();
    await expect(page.locator("form")).toHaveAttribute("action", new RegExp(`^${github}/organizations/synthetic-org/settings/apps/new`)); await shot(page, "09-setup-handoff");
    await page.setViewportSize({ width: 390, height: 844 }); expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true); await shot(page, "09-setup-phone");
    expect(externalCalls, "Setup must not call any non-loopback provider").toEqual([]);
    await info.attach("setup-provider-boundary", { body: JSON.stringify({ api: `${github}/api/v3`, web: github, unexpectedNonLoopbackRequests: externalCalls }), contentType: "application/json" });
  } finally { await stop(server.child); await stop(fake.child); await new Promise<void>((done) => denyProxy.close(() => done())); }
});

test("rendered GitHub legacy claim preserves account identity and revokes its old token", async ({ page }, info) => {
  const bin = process.env.UNBOTTLE_E2E_BIN!;
  const url = `http://127.0.0.1:${await port()}`, github = `http://127.0.0.1:${await port()}`, workos = `http://127.0.0.1:${await port()}`;
  const dir = info.outputPath("testdata"); mkdirSync(dir, { recursive: true });
  const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_CONFIG)/.test(key)));
  Object.assign(env, { UNBOTTLE_ADDR: url.slice(7), UNBOTTLE_PUBLIC_URL: url, UNBOTTLE_DATA_DIR: dir, UNBOTTLE_WEB_DIR: resolve(import.meta.dirname, "../dist"),
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"), UNBOTTLE_GITHUB_CLIENT_ID: "fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "fixture",
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github });
  const fake = start(resolve(bin, "unbottle-fakegh"), ["-addr", github.slice(7)], env, info.outputPath("claim-github.log"));
  const identity = start(resolve(bin, "unbottle-fakeworkos"), ["-addr", workos.slice(7), "-client", "client_edge", "-member", "user_alice=alice@acme.example:org_acme01:member"], env, info.outputPath("claim-workos.log"));
  let server = start(resolve(bin, "unbottle-server"), [], env, info.outputPath("claim-legacy.log"));
  try {
    await fake.ready(`${github}/api/v3/user`); await identity.ready(`${workos}/sso/jwks/client_edge`); await server.ready(`${url}/readyz`);
    await fetch(`${github}/_fake/login?as=author`, { method: "POST" });
    await page.goto(url); await page.getByRole("link", { name: "Sign in with GitHub", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    const oldMe = await (await page.request.get(`${url}/api/me`)).json();
    const tokenResponse = await page.request.post(`${url}/api/tokens`, { headers: { "X-CSRF-Token": oldMe.csrf }, data: { name: "Synthetic legacy token" } });
    expect(tokenResponse.ok()).toBe(true); const { token } = await tokenResponse.json();
    await stop(server.child);
    Object.assign(env, { UNBOTTLE_AUTH_MODE: "workos", UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_edge", UNBOTTLE_WORKOS_BASE_URL: workos, UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01" });
    server = start(resolve(bin, "unbottle-server"), [], env, info.outputPath("claim-company.log")); await server.ready(`${url}/readyz`);
    await page.goto(url); await page.getByRole("link", { name: "Sign in to Unbottle", exact: true }).click();
    await page.getByRole("button", { name: "alice@acme.example", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    await page.getByRole("button", { name: "Link GitHub account", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Use your existing Unbottle account?", exact: true })).toBeVisible();
    await expect(page.locator("main")).toContainText("@author"); await shot(page, "10-claim-desktop");
    await page.setViewportSize({ width: 390, height: 844 }); expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true); await shot(page, "10-claim-phone");
    await page.getByRole("button", { name: "Use my existing account", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    const claimed = await (await page.request.get(`${url}/api/me`)).json(); expect(claimed.userId).toBe(oldMe.userId); expect(claimed.githubLink.linked).toBe(true);
    expect((await fetch(`${url}/api/me`, { headers: { Authorization: `Bearer ${token}` } })).status).toBe(401);
    await page.reload(); await expect(page.locator(".home-side")).toContainText("Workspace: acme"); await shot(page, "10-claim-completed");
  } finally { await stop(server.child); await stop(identity.child); await stop(fake.child); }
});
