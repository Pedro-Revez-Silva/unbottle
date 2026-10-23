import { test, expect, type Page } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

// Two WorkOS members without GitHub who share a display name ("Sam Lee") review in a
// repository hosted by Unbottle. Controls that depend on who owns something (editing and
// deleting comments, the pending-comment count, the PR author's verdict restrictions)
// follow the stable account ID, never the shared name; the server still refuses the
// other Sam's edit.
test("ownership controls follow the account, not a shared display name", async ({ browser }, info) => {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `ownership-${name}.png`), fullPage: true });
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
  writeFileSync(resolve(source, "notes.go"), "package notes\n");
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Initial fixture");
  git("checkout", "-qb", "feature/notes");
  writeFileSync(resolve(source, "notes.go"), "package notes\n\n// Title is shown on the page.\nconst Title = \"Notes\"\n");
  git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Add a title");
  const bundle = resolve(dir, "notes.bundle");
  git("bundle", "create", bundle, "main", "feature/notes");
  const github = `http://127.0.0.1:${await port()}`;
  const workos = `http://127.0.0.1:${await port()}`;
  const url = `http://127.0.0.1:${await port()}`;
  Object.assign(env, {
    UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
    UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github,
    UNBOTTLE_AUTH_MODE: "workos",
    UNBOTTLE_WORKOS_API_KEY: "sk_test_fixture", UNBOTTLE_WORKOS_CLIENT_ID: "client_e2e", UNBOTTLE_WORKOS_BASE_URL: workos,
    UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01",
    UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
    UNBOTTLE_GITHUB_CLIENT_ID: "browser-fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "browser-fixture",
  });
  const children: ChildProcess[] = [];
  const launch = (name: string, args: string[], log: string) => {
    const server = start(resolve(bin, name), args, env, info.outputPath(log));
    children.push(server.child);
    return server;
  };
  const signIn = async (page: Page, email: string) => {
    await page.goto(url);
    await page.getByRole("link", { name: "Sign in with your company account" }).click();
    await page.getByRole("button", { name: email }).click();
    await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
    await expect(page.locator(".home-side")).toContainText("Signed in as Sam Lee");
  };
  const call = async (page: Page, method: string, path: string, data?: unknown) => {
    const me = await (await page.request.get(`${url}/api/me`)).json();
    return page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
  };
  const ok = async (page: Page, method: string, path: string, data?: unknown) => {
    const response = await call(page, method, path, data);
    if (!response.ok()) throw new Error(`${method} ${path}: ${response.status()} ${await response.text()}`);
    return response.status() === 204 ? undefined : response.json();
  };
  const conversation = async (page: Page) => {
    await expect(page.getByRole("heading", { name: "Add a title" })).toBeVisible();
    const tab = page.getByRole("button", { name: /^Conversation/ });
    if (!(await tab.isVisible())) await page.getByRole("button", { name: /^Panel/ }).click();
    await tab.click();
  };
  let succeeded = false;
  try {
    await launch("unbottle-fakegh", ["-addr", github.slice(7), "-head", git("rev-parse", "HEAD")], "github.log").ready(`${github}/api/v3/user`);
    await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
      "-member", "user_sam1=sam1@acme.example:org_acme01:member:Sam Lee",
      "-member", "user_sam2=sam2@acme.example:org_acme01:member:Sam Lee"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
    await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);

    // First Sam hosts a repository, imports branches, grants the second Sam write access
    // and opens a PR with a published comment and a pending one.
    const sam1 = await (await browser.newContext()).newPage();
    await signIn(sam1, "sam1@acme.example");
    await ok(sam1, "POST", "/api/repos/native", { name: "notes" });
    const me1 = await (await sam1.request.get(`${url}/api/me`)).json();
    const upload = await sam1.request.post(`${url}/api/repos/notes/bundle`, {
      data: readFileSync(bundle), headers: { "X-CSRF-Token": me1.csrf, "Content-Type": "application/octet-stream" },
    });
    expect(upload.status()).toBe(200);
    const sam2 = await (await browser.newContext()).newPage();
    await signIn(sam2, "sam2@acme.example");
    const me2 = await (await sam2.request.get(`${url}/api/me`)).json();
    expect(me2.userId).not.toBe(me1.userId);
    await ok(sam1, "PUT", `/api/repos/notes/access/grants/${me2.userId}`, { permission: "write" });
    const pr = await ok(sam1, "POST", "/api/prs", { repo: "notes", title: "Add a title", baseRef: "main", headRef: "feature/notes" }) as { id: number; authorId: number };
    expect(pr.authorId).toBe(me1.userId);
    const first = await ok(sam1, "POST", `/api/prs/${pr.id}/comments`, { body: "Comment by the first Sam" }) as { id: number; author: string; authorId: number };
    await ok(sam1, "POST", `/api/prs/${pr.id}/comments`, { body: "Draft by the first Sam", filePath: "notes.go", line: 4, side: "RIGHT", pending: true });
    await ok(sam2, "POST", `/api/prs/${pr.id}/comments`, { body: "Comment by the second Sam" });
    expect(first.author).toBe("Sam Lee");

    // The second Sam: own comment editable, the first Sam's not; no pending count from the
    // other Sam's draft; may approve (not the PR's author).
    await sam2.goto(`${url}/prs/${pr.id}`);
    await expect(sam2.getByRole("heading", { name: "Add a title" })).toBeVisible();
    // The identity notice takes space from the review layout rather than pushing
    // its scrolling panels below the viewport.
    expect(await sam2.evaluate(() => document.documentElement.scrollHeight <= innerHeight + 1)).toBe(true);
    await conversation(sam2);
    const theirs2 = sam2.locator(".comment").filter({ hasText: "Comment by the first Sam" });
    const mine2 = sam2.locator(".comment").filter({ hasText: "Comment by the second Sam" });
    await expect(theirs2).toBeVisible();
    await expect(mine2.getByRole("button", { name: "Edit" })).toBeVisible();
    await expect(mine2.getByRole("button", { name: "Delete" })).toBeVisible();
    await expect(theirs2.getByRole("button", { name: "Edit" })).toHaveCount(0);
    await expect(theirs2.getByRole("button", { name: "Delete" })).toHaveCount(0);
    const review2 = sam2.locator(".review-bar").getByRole("button", { name: "Review", exact: true });
    await expect(review2).toBeVisible();
    await expect(review2.locator(".badge")).toHaveCount(0);
    await review2.click();
    await expect(sam2.getByRole("radio", { name: /Approve/ })).toBeEnabled();
    await shot(sam2, "other-sam");

    // The first Sam: the mirror image, the draft counted, and no self-approval.
    await sam1.goto(`${url}/prs/${pr.id}`);
    await conversation(sam1);
    const mine1 = sam1.locator(".comment").filter({ hasText: "Comment by the first Sam" });
    const theirs1 = sam1.locator(".comment").filter({ hasText: "Comment by the second Sam" });
    await expect(mine1.getByRole("button", { name: "Edit" })).toBeVisible();
    await expect(theirs1).toBeVisible();
    await expect(theirs1.getByRole("button", { name: "Edit" })).toHaveCount(0);
    await expect(theirs1.getByRole("button", { name: "Delete" })).toHaveCount(0);
    const review1 = sam1.locator(".review-bar").getByRole("button", { name: /^Comment/ });
    await expect(review1.locator(".badge")).toHaveText("1");
    await review1.click();
    await expect(sam1.getByRole("radio", { name: /Approve/ })).toBeDisabled();
    await expect(sam1.getByRole("radio", { name: /Request changes/ })).toBeDisabled();
    await shot(sam1, "first-sam");

    // The server still decides: the other Sam can't edit or delete it, nor approve their own PR.
    expect((await call(sam2, "PATCH", `/api/comments/${first.id}`, { body: "taken over" })).status()).toBe(403);
    expect((await call(sam2, "DELETE", `/api/comments/${first.id}`)).status()).toBeGreaterThanOrEqual(400);
    expect((await call(sam1, "POST", `/api/prs/${pr.id}/reviews`, { event: "APPROVE" })).status()).toBe(400);
    const comments = await ok(sam1, "GET", `/api/prs/${pr.id}/comments`) as { id: number; body: string }[];
    expect(comments.find((c) => c.id === first.id)?.body).toBe("Comment by the first Sam");

    succeeded = true;
  } finally {
    for (const child of children.reverse()) await stop(child);
    if (succeeded) rmSync(dir, { recursive: true, force: true });
  }
});
