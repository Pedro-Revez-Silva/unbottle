import { test, expect, type Page } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

// WorkOS mode end to end in a browser, against the WorkOS protocol fixture (not live
// WorkOS): sign-in through the (simulated) hosted page, the GitHub link required before any
// repository is visible, the selected workspace, and a refused non-member.
test("WorkOS scopes GitHub-authority repositories through linking and refuses non-members", async ({ browser }, info) => {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `${name}.png`), fullPage: true });
  };
  const dir = info.outputPath("testdata");
  const source = resolve(dir, "source");
  mkdirSync(source, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(
    Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_CONFIG)/.test(key)),
  );
  Object.assign(env, {
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_AUTHOR_NAME: "Browser fixture", GIT_AUTHOR_EMAIL: "fixture@example.invalid",
    GIT_COMMITTER_NAME: "Browser fixture", GIT_COMMITTER_EMAIL: "fixture@example.invalid",
  });
  const git = (...args: string[]) => execFileSync("git", ["-C", source, ...args], { env, encoding: "utf8" }).trim();
  git("init", "-q", "-b", "main");
  git("remote", "add", "origin", "https://github.com/fixture/project.git");
  writeFileSync(resolve(source, "greeting.go"), "package greeting\n");
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Initial fixture");
  const head = git("rev-parse", "HEAD");
  const github = `http://127.0.0.1:${await port()}`;
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`,
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    GITHUB_TOKEN: "tok-author",
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const server = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(server.child);
    return server;
  };
  let succeeded = false;
  try {
    await launch("unbottle-fakegh", ["-addr", github.slice(7), "-head", head], "github.log").ready(`${github}/api/v3/user`);
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
      "-member", "user_alice=alice@acme.example:org_acme01:member",
      "-member", "user_alice=alice@acme.example:org_beta01:member",
      "-member", "user_nina=nina@other.example:org_other01:member"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
    // Seed the repository in development mode, then run in WorkOS mode.
    const bootstrap = launch("unbottle-server", [], "bootstrap.log");
    await bootstrap.ready(`${url}/readyz`);
    const seed = await fetch(`${url}/api/repos`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name: "project", source }) });
    expect(seed.ok).toBe(true);
    await stop(bootstrap.child);
    delete env.GITHUB_TOKEN;
    Object.assign(env, {
      UNBOTTLE_AUTH_MODE: "workos",
      UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
      UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01,beta=org_beta01",
      UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
      UNBOTTLE_GITHUB_CLIENT_ID: "browser-fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "browser-fixture",
      UNBOTTLE_GITHUB_WEB_URL: github, UNBOTTLE_GITHUB_BOT_TOKEN: "tok-bot",
    });
    // First start creates the configured tenant; the repository is then adopted into it.
    const first = launch("unbottle-server", [], "server-first.log");
    await first.ready(`${url}/readyz`);
    await stop(first.child);
    execFileSync(resolve(bin, "unbottle-server"), ["adopt-repo", "--from", "local", "--repo", "project", "--to", "acme",
      "--confirm-owner", "browser test fixture: synthetic repository"], { env, stdio: "ignore" });
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);

    const aliceContext = await browser.newContext();
    const alice = await aliceContext.newPage();
    await alice.goto(url);
    await expect(alice.getByRole("link", { name: "Sign in with your company account" })).toBeVisible();
    await shot(alice, "1-sign-in");
    await alice.getByRole("link", { name: "Sign in with your company account" }).click();
    await expect(alice.getByRole("heading", { name: "Fake AuthKit" })).toBeVisible();
    await alice.getByRole("button", { name: "alice@acme.example" }).click();
    // Alice belongs to two workspaces: she chooses one.
    await expect(alice.getByRole("heading", { name: "Choose a workspace" })).toBeVisible();
    await shot(alice, "1b-choose-workspace");
    await alice.getByRole("button", { name: "acme" }).click();
    await expect(alice.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    // Signed in to the workspace, but no repository until GitHub is linked.
    await expect(alice.getByRole("status")).toContainText("GitHub account not linked.");
    await expect(alice.locator(".home-side")).toContainText("Workspace: acme");
    await expect(alice.locator(".home-side")).not.toContainText("project");
    expect(await (await alice.request.get(`${url}/api/repos`)).json()).toEqual([]);
    await shot(alice, "2-link-github-required");
    expect((await fetch(`${github}/_fake/login?as=alice`, { method: "POST" })).ok).toBe(true);
    await alice.getByRole("button", { name: "Link GitHub account" }).click();
    await expect(alice.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    await expect(alice.getByText("GitHub account not linked.")).toHaveCount(0);
    await expect(alice.locator(".home-side")).toContainText("project");
    await expect(alice.locator(".home-side")).toContainText("Signed in as @alice");
    await shot(alice, "3-linked-repositories-visible");
    await alice.getByTitle("alice", { exact: true }).click();
    await expect(alice.locator(".account-menu")).toContainText("Workspace: acme");
    await shot(alice, "4-account-menu-workspace");

    // A second tab switches workspace: the first stops showing acme's data.
    const second = await aliceContext.newPage();
    await second.goto(url);
    await expect(second.locator(".home-side")).toContainText("Workspace: acme");
    await second.getByTitle("alice", { exact: true }).click();
    await second.getByRole("button", { name: "Switch to beta" }).click();
    await expect(second.locator(".home-side")).toContainText("Workspace: beta");
    await expect(second.locator(".home-side")).not.toContainText("project");
    await expect(alice.locator(".home-side")).toContainText("Workspace: beta");
    await expect(alice.locator(".home-side")).not.toContainText("project");
    await shot(alice, "4b-other-tab-followed-switch");

    // A member of an organization this server doesn't serve gets a clear refusal.
    const nina = await (await browser.newContext()).newPage();
    await nina.goto(url);
    await nina.getByRole("link", { name: "Sign in with your company account" }).click();
    await nina.getByRole("button", { name: "nina@other.example" }).click();
    await expect(nina.getByRole("heading", { name: "No workspace access" })).toBeVisible();
    expect((await nina.request.get(`${url}/api/me`)).status()).toBe(401);
    await shot(nina, "5-non-member-refused");

    succeeded = true;
  } finally {
    for (const child of children.reverse()) await stop(child);
    if (succeeded) rmSync(dir, { recursive: true, force: true });
  }
});
