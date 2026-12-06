import { test, expect, type Page } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

// Repository access in WorkOS mode, against the WorkOS and GitHub fixtures: a GitHub
// administrator moves a repository to Unbottle permissions (explicit confirmation), grants
// a colleague without GitHub, revokes them while their review is open (it disappears
// without a click), can't remove the last administrator, and the colleague creates a
// repository hosted by Unbottle. A workspace administrator role shows the inventory and
// the audit download, never repository content.
test("Unbottle repository permissions: grant, live revocation, last admin, hosted repository", async ({ browser }, info) => {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `access-${name}.png`), fullPage: true });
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
  writeFileSync(resolve(source, "notes.go"), "package notes\n");
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Initial fixture");
  git("checkout", "-qb", "feature/notes");
  writeFileSync(resolve(source, "notes.go"), "package notes\n\n// Title is shown on the page.\nconst Title = \"Notes\"\n");
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Add a title");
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
  const signIn = async (page: Page, email: string) => {
    await page.goto(url);
    await page.getByRole("link", { name: "Sign in to Unbottle" }).click();
    await page.getByRole("button", { name: email }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
  };
  const call = async (page: Page, method: string, path: string, data?: unknown) => {
    const me = await (await page.request.get(`${url}/api/me`)).json();
    const response = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
    if (!response.ok()) throw new Error(`${method} ${path}: ${response.status()} ${await response.text()}`);
    return response.status() === 204 ? undefined : response.json();
  };
  let succeeded = false;
  try {
    await launch("unbottle-fakegh", ["-addr", github.slice(7), "-head", head, "-git-dir", source], "github.log").ready(`${github}/api/v3/user`);
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
      "-member", "user_alice=alice@acme.example:org_acme01:member",
      "-member", "user_carol=carol@acme.example:org_acme01:member",
      "-member", "user_wadmin=wadmin@acme.example:org_acme01:admin"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
    const bootstrap = launch("unbottle-server", [], "bootstrap.log");
    await bootstrap.ready(`${url}/readyz`);
    const seed = await fetch(`${url}/api/repos`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ name: "project", source }) });
    expect(seed.ok).toBe(true);
    await stop(bootstrap.child);
    delete env.GITHUB_TOKEN;
    Object.assign(env, {
      UNBOTTLE_AUTH_MODE: "workos",
      UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
      UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01",
      UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
      UNBOTTLE_GITHUB_CLIENT_ID: "browser-fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "browser-fixture",
      UNBOTTLE_GITHUB_WEB_URL: github, UNBOTTLE_GITHUB_BOT_TOKEN: "tok-bot",
    });
    const first = launch("unbottle-server", [], "server-first.log");
    await first.ready(`${url}/readyz`);
    await stop(first.child);
    execFileSync(resolve(bin, "unbottle-server"), ["adopt-repo", "--from", "local", "--repo", "project", "--to", "acme",
      "--confirm-owner", "browser test fixture: synthetic repository"], { env, stdio: "ignore" });
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);

    // Alice administers fixture/project on GitHub and links that account.
    expect((await fetch(`${github}/_fake/permission?repo=fixture/project&login=alice&perm=admin`, { method: "POST" })).ok).toBe(true);
    const alice = await (await browser.newContext()).newPage();
    alice.on("dialog", (d) => void d.accept());
    await signIn(alice, "alice@acme.example");
    expect((await fetch(`${github}/_fake/login?as=alice`, { method: "POST" })).ok).toBe(true);
    await alice.getByRole("button", { name: "Link GitHub account" }).click();
    await expect(alice.locator(".home-side")).toContainText("project");

    // Carol has no GitHub account: GitHub permissions (the default) show her nothing.
    const carol = await (await browser.newContext()).newPage();
    await signIn(carol, "carol@acme.example");
    await expect(carol.locator(".home-side")).not.toContainText("project");

    // Explicit, confirmed switch to Unbottle permissions; Alice becomes the first admin.
    await alice.locator(".home-side").getByRole("link", { name: "Access" }).click();
    await expect(alice.getByRole("heading", { name: "project · access" })).toBeVisible();
    await expect(alice.getByText("GitHub permissions", { exact: false }).first()).toBeVisible();
    await shot(alice, "1-github-permissions");
    await alice.getByRole("button", { name: "Switch to Unbottle permissions…" }).click();
    const useLocal = alice.getByRole("button", { name: "Use Unbottle permissions" });
    await expect(useLocal).toBeDisabled();
    await alice.getByLabel("Type project to confirm").fill("project");
    await useLocal.click();
    await expect(alice.getByRole("heading", { name: "People with access" })).toBeVisible();
    await expect(alice.getByRole("list", { name: "Grants" }).getByRole("listitem")).toHaveCount(1);

    // Grant Carol write access; her open page shows the repository without a reload.
    const access = await call(alice, "GET", "/api/repos/project/access") as { members: { userId: number; email?: string }[] };
    const carolId = access.members.find((m) => m.email === "carol@acme.example")!.userId;
    await alice.getByLabel("Member").selectOption(String(carolId));
    await alice.getByLabel("Permission", { exact: true }).selectOption("write");
    await alice.getByRole("button", { name: "Grant" }).click();
    await expect(alice.getByRole("list", { name: "Grants" }).getByRole("listitem")).toHaveCount(2);
    await shot(alice, "2-grants");
    await expect(carol.locator(".home-side")).toContainText("project");

    // The last administrator can't step down.
    const aliceRow = alice.getByRole("list", { name: "Grants" }).getByRole("listitem").filter({ hasText: "alice" });
    await aliceRow.getByRole("combobox").selectOption("read");
    await expect(alice.getByRole("alert")).toContainText("needs at least one administrator");

    // Carol reviews a PR; revoking her clears the open review without a click.
    const pr = await call(alice, "POST", "/api/prs", { repo: "project", title: "Add a title", baseRef: "main", headRef: "feature/notes" }) as { id: number };
    await carol.goto(`${url}/prs/${pr.id}`);
    await expect(carol.getByText("Add a title").first()).toBeVisible();
    await shot(carol, "3-granted-review");
    await alice.getByRole("list", { name: "Grants" }).getByRole("listitem").filter({ hasText: "carol" }).getByRole("button", { name: "Remove" }).click();
    await expect(alice.getByRole("list", { name: "Grants" }).getByRole("listitem")).toHaveCount(1);
    await expect(carol.getByRole("heading", { name: "Pull request not found" })).toBeVisible();
    await shot(carol, "4-revoked-review-cleared");
    const revoked = await carol.locator("main").innerText();
    await carol.goto(`${url}/prs/${pr.id + 1000}`);
    await expect(carol.getByRole("heading", { name: "Pull request not found" })).toBeVisible();
    expect(await carol.locator("main").innerText(), "a review Carol lost access to reads exactly like one that never existed").toBe(revoked);
    expect(revoked).not.toContain("project");

    // Carol creates a repository hosted by Unbottle and administers it.
    await carol.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Inbox" }).click();
    await carol.getByLabel("New hosted repository name").fill("notes");
    await carol.getByRole("button", { name: "Create", exact: true }).click();
    await expect(carol.getByRole("heading", { name: "notes · access" })).toBeVisible();
    await expect(carol.getByText("Hosted by Unbottle")).toBeVisible();
    await expect(carol.getByRole("heading", { name: "Import branches" })).toBeVisible();
    await shot(carol, "5-hosted-repository");

    // The workspace administrator sees the inventory and the audit download, not content.
    const wadmin = await (await browser.newContext()).newPage();
    await signIn(wadmin, "wadmin@acme.example");
    await expect(wadmin.locator(".home-side")).not.toContainText("project");
    await wadmin.goto(`${url}/settings`);
    const inventory = wadmin.getByRole("list", { name: "Workspace repositories" });
    await expect(inventory).toContainText("project");
    await expect(inventory).toContainText("notes");
    await expect(wadmin.getByRole("link", { name: "Download audit log" })).toBeVisible();
    expect((await wadmin.request.get(`${url}/api/repos/project/access`)).status()).toBe(404);
    const exported = await wadmin.request.get(`${url}/api/audit/export`);
    expect(exported.status()).toBe(200);
    expect(await exported.text()).toContain("repo.authority_changed");
    await shot(wadmin, "6-workspace-admin-inventory");
    expect((await carol.request.get(`${url}/api/audit/export`)).status()).toBe(403);

    succeeded = true;
  } finally {
    for (const child of children.reverse()) await stop(child);
    if (succeeded) rmSync(dir, { recursive: true, force: true });
  }
});
