import { test, expect, type Browser, type BrowserContextOptions, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

// Repositories hosted by Unbottle, end to end in WorkOS mode with no GitHub account: create
// one, follow the first-push guidance with an API token from Settings (real `git push` over
// smart HTTP, Basic auth with the token as password), browse folders, files and history on a
// branch and through a permalink that doesn't move when the branch does, administer branches
// (create, protect, a delete refused because the branch moved, read-only denial), then push a
// feature branch, open a PR in the web UI, have a colleague approve it and merge it under the
// protection rule. The merge is checked from a fresh fetch of the clone.
//
// Runs on a desktop and a 390 px phone viewport (CSS-pixel emulation with touch, not a real
// device). UNBOTTLE_REPO_DEMO=1 records the main actor's browser and pauses after each
// captioned step for readable videos; actions and assertions are the same either way.

const demo = !!process.env.UNBOTTLE_REPO_DEMO;
const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;

type Caption = { at: number; text: string; who: string };
function captions(info: TestInfo) {
  const start = Date.now();
  const steps: Caption[] = [];
  // When each recorded browser started, to line its video up with the captions.
  const actors: Record<string, number> = {};
  const save = () => demo && writeFileSync(info.outputPath("captions.json"), JSON.stringify({ start, actors, steps }, null, 2));
  return {
    start,
    actor(who: string) {
      actors[who] = (Date.now() - start) / 1000;
      save();
    },
    async step(page: Page, text: string, who = "alice") {
      steps.push({ at: (Date.now() - start) / 1000, text, who });
      save();
      if (demo) await page.waitForTimeout(2500);
    },
    async hold(page: Page) {
      if (demo) await page.waitForTimeout(4500);
    },
  };
}

const phone = { viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true };

async function noPageOverflow(page: Page) {
  const [inner, scroll] = await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth]);
  expect(scroll, "the page itself never scrolls sideways").toBeLessThanOrEqual(inner);
}

for (const variant of ["desktop", "phone"] as const) {
  test(`hosted repository on ${variant}: first push, pinned browsing, branch administration, protected PR merge`, async ({ browser }, info) => {
    test.setTimeout(demo ? 600_000 : 180_000);
    const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
    const bin = process.env.UNBOTTLE_E2E_BIN;
    if (!bin) throw new Error("Run this suite with the Playwright global setup");
    const cap = captions(info);
    const shot = async (page: Page, name: string) => {
      if (evidence) await page.screenshot({ path: resolve(evidence, `repo-${variant}-${name}.png`), fullPage: variant === "desktop" });
    };
    const dir = info.outputPath("testdata");
    const work = resolve(dir, "work");
    mkdirSync(work, { recursive: true });
    const env: NodeJS.ProcessEnv = Object.fromEntries(
      Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_)/.test(key)),
    );
    Object.assign(env, {
      GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0",
      GIT_AUTHOR_NAME: "Alice Example", GIT_AUTHOR_EMAIL: "alice@acme.example",
      GIT_COMMITTER_NAME: "Alice Example", GIT_COMMITTER_EMAIL: "alice@acme.example",
    });
    // Git authenticates with an API token as the Basic password, supplied by a credential
    // helper from the environment: never in the URL, argv or a config file.
    const git = (token: string, ...args: string[]) =>
      execFileSync("git", ["-C", work, "-c", "credential.helper=", "-c", 'credential.helper=!f() { echo username=unbottle; echo "password=$FIXTURE_TOKEN"; }; f', ...args], {
        env: { ...env, FIXTURE_TOKEN: token }, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"],
      }).trim();
    const commit = (token: string, message: string) => git(token, "-c", "commit.gpgsign=false", "commit", "-qam", message);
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
      // No GitHub here: every GitHub call would go to the fake, and an explicit fixture token
      // keeps the server from falling back to a developer's gh login.
      UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`, UNBOTTLE_GITHUB_WEB_URL: github, GITHUB_TOKEN: "tok-fixture",
    });
    const children: ChildProcess[] = [];
    const launch = (name: string, args: string[], log: string) => {
      const server = start(resolve(bin, name), args, env, info.outputPath(log));
      children.push(server.child);
      return server;
    };
    const errors: string[] = [];
    const open = async (b: Browser, email: string, record: boolean) => {
      const options: BrowserContextOptions = variant === "phone" ? { ...phone } : { viewport: { width: 1440, height: 900 } };
      if (demo && record) options.recordVideo = { dir: info.outputPath(`video-${email.split("@")[0]}`), size: options.viewport! };
      const page = await (await b.newContext(options)).newPage();
      if (demo && record) cap.actor(email.split("@")[0]);
      page.on("pageerror", (e) => errors.push(e.message));
      await page.goto(url);
      await page.getByRole("link", { name: "Sign in with your company account" }).click();
      await page.getByRole("button", { name: email }).click();
      await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
      return page;
    };
    const call = async (page: Page, method: string, path: string, data?: unknown) => {
      const me = await (await page.request.get(`${url}/api/me`)).json();
      const response = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
      if (!response.ok()) throw new Error(`${method} ${path}: ${response.status()} ${await response.text()}`);
      return response.status() === 204 ? undefined : response.json();
    };
    let succeeded = false;
    try {
      await launch("unbottle-fakegh", ["-addr", github.slice(7)], "github.log").ready(`${github}/api/v3/user`);
      await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
        "-member", "user_alice=alice@acme.example:org_acme01:member:Alice Example",
        "-member", "user_carol=carol@acme.example:org_acme01:member:Carol Example",
        "-member", "user_dave=dave@acme.example:org_acme01:member:Dave Example"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
      await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);

      // Colleagues become workspace members known to Unbottle by signing in once.
      for (const email of ["carol@acme.example", "dave@acme.example"]) await (await open(browser, email, false)).context().close();

      // 1. Alice creates a hosted repository; its code page explains the first push.
      const alice = await open(browser, "alice@acme.example", true);
      await cap.step(alice, "Alice creates a repository hosted by Unbottle (no GitHub account)");
      await alice.getByLabel("New hosted repository name").fill("atlas");
      await alice.getByRole("button", { name: "Create", exact: true }).click();
      await expect(alice.getByRole("heading", { name: "atlas · access" })).toBeVisible();
      await alice.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: "Code" }).click();
      await expect(alice.getByText("This repository is empty")).toBeVisible();
      const cloneUrl = await alice.getByRole("textbox", { name: "Clone URL (HTTPS)" }).inputValue();
      expect(cloneUrl).toMatch(new RegExp(`^${url}/git/\\d+\\.git$`));
      await expect(alice.getByLabel(/^Command: git remote add unbottle/)).toHaveText(`git remote add unbottle ${cloneUrl}`);
      await noPageOverflow(alice);
      await cap.step(alice, "Empty repository: copyable clone URL and first-push steps; the token is never put in the URL");
      await shot(alice, "01-empty-first-push");

      // 2. The guidance links to Settings, where Alice creates an API token for Git.
      await alice.getByRole("link", { name: "Settings → API tokens" }).click();
      await expect(alice.getByRole("heading", { name: "API tokens" })).toBeVisible();
      await alice.getByLabel("Token name").fill("laptop git");
      await alice.getByRole("button", { name: "Create token" }).click();
      const aliceToken = (await alice.locator("code.token").textContent())!.trim();
      expect(aliceToken.length).toBeGreaterThan(20);
      await cap.step(alice, "She creates an API token in Settings; Git will ask for it as the password");

      // Carol may write (and review), Dave may only read.
      const access = await call(alice, "GET", "/api/repos/atlas/access") as { members: { userId: number; email?: string }[] };
      const id = (email: string) => access.members.find((m) => m.email === email)!.userId;
      await call(alice, "PUT", `/api/repos/atlas/access/grants/${id("carol@acme.example")}`, { permission: "write" });
      await call(alice, "PUT", `/api/repos/atlas/access/grants/${id("dave@acme.example")}`, { permission: "read" });

      // 3. A real `git push` from a checkout: text, a long line, HTML, binary, a symlink.
      git(aliceToken, "init", "-q", "-b", "main");
      mkdirSync(resolve(work, "src"), { recursive: true });
      mkdirSync(resolve(work, "docs"), { recursive: true });
      writeFileSync(resolve(work, "README.md"), "# Atlas\n\nMaps for the team.\n");
      const longLine = `export const route = (from: string, to: string, via: string[] = [], options: { avoidTolls?: boolean; preferScenic?: boolean; maxDetourKm?: number } = {}) => [from, ...via, to].join(" → ");`;
      writeFileSync(resolve(work, "src/route.ts"), `// Routes between places.\n${longLine}\n\nexport const version = 1;\n`);
      writeFileSync(resolve(work, "docs/page.html"), `<h1>Docs</h1>\n<script>window.__pwned = true</script>\n<img src=x onerror="window.__pwned = true">\n`);
      writeFileSync(resolve(work, "docs/logo.png"), Buffer.from("89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d4944415478da63f8ffff3f0005fe02fea7d6a9150000000049454e44ae426082", "hex"));
      symlinkSync("../src/route.ts", resolve(work, "docs/route-link"));
      git(aliceToken, "add", ".");
      commit(aliceToken, "Add the first route");
      git(aliceToken, "remote", "add", "unbottle", cloneUrl);
      git(aliceToken, "push", "-q", "-u", "unbottle", "HEAD:main");
      expect(git(aliceToken, "config", "--get", "remote.unbottle.url")).toBe(cloneUrl);
      const first = git(aliceToken, "rev-parse", "HEAD");

      // 4. The pushed files appear without a reload; folders, breadcrumb and highlighted text.
      const files = alice.getByRole("list", { name: "Files" });
      await alice.goto(`${url}/repos/atlas`);
      await expect(files.getByRole("link", { name: /^src\// })).toBeVisible();
      await expect(alice.locator(".rev-note")).toContainText(`main is at ${first.slice(0, 7)}`);
      await cap.step(alice, "After git push, the Code tab lists the default branch's folders and files");
      await shot(alice, "02-tree");
      await files.getByRole("link", { name: /^src\// }).click();
      await expect(alice.getByRole("navigation", { name: "Location" })).toContainText("src");
      await alice.getByRole("list", { name: "Contents of src" }).getByRole("link", { name: /^route\.ts/ }).click();
      const code = alice.getByRole("region", { name: "Contents of src/route.ts" });
      await expect(code).toContainText("avoidTolls");
      await expect(code.locator("span[style*='color']").first()).toBeVisible();
      // Long lines scroll inside the code box; the page never scrolls sideways.
      expect(await code.evaluate((el) => el.scrollWidth > el.clientWidth)).toBe(true);
      await noPageOverflow(alice);
      await cap.step(alice, "A file opens with syntax highlighting; long lines scroll inside the code box only");
      await shot(alice, "03-file");

      // 5. A permalink pins the commit: pushing to main moves the branch view, not the link.
      await alice.getByRole("link", { name: "Permalink" }).click();
      await expect(alice).toHaveURL(new RegExp(`rev=${first}`));
      await expect(alice.locator(".rev-note")).toContainText("always shows the same content");
      const permalink = alice.url();
      writeFileSync(resolve(work, "src/route.ts"), `// Routes between places.\n${longLine}\n\nexport const version = 2;\n`);
      commit(aliceToken, "Bump the route version");
      git(aliceToken, "push", "-q", "unbottle", "HEAD:main");
      await alice.goto(`${url}/repos/atlas?file=src%2Froute.ts#L4`);
      await expect(code).toContainText("version = 2");
      await expect(alice.locator("tr#L4")).toHaveClass(/selected/);
      await alice.goto(permalink);
      await expect(code).toContainText("version = 1");
      await cap.step(alice, "After another push, main shows version 2 while the permalink still shows version 1");
      await shot(alice, "04-permalink");

      // 6. History of the file, then browsing the older commit from it.
      await alice.goto(`${url}/repos/atlas/history?path=src%2Froute.ts`);
      const commits = alice.getByRole("list", { name: "Commits" });
      await expect(commits.getByRole("listitem")).toHaveCount(2);
      await expect(commits.getByRole("listitem").first()).toContainText("Bump the route version");
      await cap.step(alice, "History lists the commits that changed the file");
      await shot(alice, "05-history");
      await commits.getByRole("link", { name: `Browse files at ${first.slice(0, 7)}` }).click();
      await expect(alice).toHaveURL(new RegExp(`rev=${first}`));
      await expect(alice.getByRole("combobox", { name: "Branch or tag" })).toHaveValue(first);

      // 7. Repository files are text only: HTML never runs, binaries and links aren't opened.
      await alice.goto(`${url}/repos/atlas?file=docs%2Fpage.html`);
      await expect(alice.getByRole("region", { name: "Contents of docs/page.html" })).toContainText("<script>window.__pwned = true</script>");
      expect(await alice.evaluate(() => (window as unknown as { __pwned?: boolean }).__pwned)).toBeUndefined();
      await alice.goto(`${url}/repos/atlas?file=docs%2Flogo.png`);
      await expect(alice.getByText(/Binary file .*not shown/)).toBeVisible();
      await alice.goto(`${url}/repos/atlas?file=docs%2Froute-link`);
      await expect(alice.getByText("Symbolic link to")).toContainText("../src/route.ts");
      await cap.step(alice, "HTML shows as text (its script never runs); binaries and symlinks are described, not opened");

      // 8. Branches: create one from the UI, protect main, see a direct push refused.
      await alice.goto(`${url}/repos/atlas/branches`);
      await alice.getByRole("button", { name: "New branch…" }).click();
      await alice.getByLabel("Branch name").fill("scratch");
      await cap.step(alice, "Branches: Alice creates a branch from main in the browser");
      await alice.getByRole("button", { name: "Create branch" }).click();
      const branches = alice.getByRole("list", { name: "Branches" });
      await expect(branches.getByRole("link", { name: "scratch", exact: true })).toBeVisible();
      await expect(alice.getByRole("status").filter({ hasText: "Created scratch." })).toBeVisible();
      const mainRow = branches.getByRole("listitem").filter({ has: alice.getByRole("link", { name: "main", exact: true }) });
      await mainRow.getByRole("button", { name: "Protect…" }).click();
      const rule = alice.getByRole("form", { name: "New protection rule" });
      await expect(rule.getByLabel("Branch pattern")).toHaveValue("main");
      await expect(rule.getByLabel("Required approvals")).toHaveValue("1");
      await cap.step(alice, "She protects main: changes only through pull requests, with one approval");
      await rule.getByRole("button", { name: "Protect" }).click();
      await expect(mainRow.getByText("protected")).toBeVisible();
      await expect(alice.getByRole("list", { name: "Protection rules" })).toContainText("1 approval at the latest commit");
      await shot(alice, "06-branches-protected");
      writeFileSync(resolve(work, "README.md"), "# Atlas\n\nMaps for the team. Direct edit.\n");
      commit(aliceToken, "Direct edit");
      expect(() => git(aliceToken, "push", "-q", "unbottle", "HEAD:main"), "a direct push to protected main is refused").toThrow();
      git(aliceToken, "reset", "-q", "--hard", "HEAD~1");

      // 9. Deleting a branch names the commit seen; a push in between refuses the delete.
      const scratchRow = branches.getByRole("listitem").filter({ has: alice.getByRole("link", { name: "scratch", exact: true }) });
      await scratchRow.getByRole("button", { name: "Delete scratch" }).click();
      await scratchRow.getByLabel("Type scratch to confirm").fill("scratch");
      git(aliceToken, "fetch", "-q", "unbottle");
      git(aliceToken, "checkout", "-q", "-b", "scratch", "unbottle/scratch");
      writeFileSync(resolve(work, "README.md"), "# Atlas\n\nScratch notes.\n");
      commit(aliceToken, "Scratch notes");
      git(aliceToken, "push", "-q", "unbottle", "scratch");
      const moved = git(aliceToken, "rev-parse", "HEAD");
      await cap.step(alice, "She confirms deleting scratch, but someone pushed to it meanwhile");
      await scratchRow.getByRole("button", { name: "Delete branch" }).click();
      await expect(scratchRow.getByRole("alert")).toContainText(`Nothing was deleted: scratch moved to ${moved.slice(0, 7)}`);
      await expect(scratchRow.locator("code.sha")).toHaveText(moved.slice(0, 7));
      await cap.step(alice, "Nothing is deleted: the list shows the new commit for her to check");
      await shot(alice, "07-delete-conflict");
      await scratchRow.getByRole("button", { name: "Close" }).click();
      await expect(scratchRow.getByRole("button", { name: "Delete scratch" })).toBeFocused();
      await scratchRow.getByRole("button", { name: "Delete scratch" }).click();
      await scratchRow.getByLabel("Type scratch to confirm").fill("scratch");
      await scratchRow.getByRole("button", { name: "Delete branch" }).click();
      await expect(branches.getByRole("link", { name: "scratch", exact: true })).toHaveCount(0);
      git(aliceToken, "checkout", "-q", "main");

      // 10. Dave can read but not change anything; his own token can't push.
      const dave = await open(browser, "dave@acme.example", false);
      await dave.goto(`${url}/repos/atlas/branches`);
      await expect(dave.getByRole("list", { name: "Branches" })).toContainText("main");
      await expect(dave.getByText("You have read access.")).toBeVisible();
      await expect(dave.getByRole("button", { name: "New branch…" })).toHaveCount(0);
      await expect(dave.getByRole("button", { name: /^Delete/ })).toHaveCount(0);
      await expect(dave.getByRole("button", { name: /^Protect|^Edit/ })).toHaveCount(0);
      await dave.goto(`${url}/repos/atlas/settings`);
      await expect(dave.getByText("Only the repository's administrators can change these settings.")).toBeVisible();
      await expect(dave.getByLabel("Description")).toHaveAttribute("readonly", "");
      await shot(dave, "08-reader-settings");
      const daveToken = (await call(dave, "POST", "/api/tokens", { name: "dave git" }) as { token: string }).token;
      git(daveToken, "checkout", "-q", "-b", "dave/try");
      expect(() => git(daveToken, "push", "-q", "unbottle", "dave/try"), "a reader's push is refused").toThrow();
      git(aliceToken, "checkout", "-q", "main");
      expect((await dave.request.fetch(`${url}/api/repos/atlas`, {
        method: "PATCH", data: { description: "nope" }, headers: { "X-CSRF-Token": (await (await dave.request.get(`${url}/api/me`)).json()).csrf },
      })).status()).toBe(403);
      await dave.context().close();

      // 11. A feature branch pushed with Git becomes a PR in the web UI.
      git(aliceToken, "checkout", "-q", "-b", "feature/scenic");
      writeFileSync(resolve(work, "src/route.ts"), `// Routes between places.\n${longLine}\n\nexport const version = 2;\nexport const scenic = true;\n`);
      commit(aliceToken, "Prefer scenic routes");
      git(aliceToken, "push", "-q", "-u", "unbottle", "feature/scenic");
      const head = git(aliceToken, "rev-parse", "HEAD");
      await alice.goto(`${url}/new?repo=atlas`);
      await alice.getByLabel("Merge", { exact: true }).selectOption("feature/scenic");
      await alice.getByLabel("Title").fill("Prefer scenic routes");
      await cap.step(alice, "She pushes feature/scenic with Git and opens a pull request in the browser");
      await alice.getByRole("button", { name: "Create PR" }).click();
      await expect(alice).toHaveURL(/\/prs\/\d+/);
      const prUrl = alice.url();
      const prId = Number(/\/prs\/(\d+)/.exec(prUrl)![1]);
      await alice.getByRole("button", { name: "Merge…" }).click();
      const mergeBox = alice.getByRole("dialog", { name: "Merge into main" });
      await expect(mergeBox.getByRole("list", { name: "Blocking the merge" })).toContainText("approval");
      await expect(mergeBox.getByRole("button", { name: "Merge", exact: true })).toBeDisabled();
      await expect(mergeBox).toContainText(`Merges exactly ${head.slice(0, 7)} into main`);
      await cap.step(alice, "Merging is blocked: main's rule needs one approval at the latest commit");
      await shot(alice, "09-merge-blocked");
      await alice.keyboard.press("Escape");
      await expect(alice.getByRole("button", { name: "Merge…" })).toBeFocused();

      // 12. Carol approves in her own browser.
      const carol = await open(browser, "carol@acme.example", true);
      await carol.goto(prUrl);
      await carol.locator(".review-bar").getByRole("button", { name: /^Review/ }).click();
      const review = carol.getByRole("dialog", { name: "Finish your review" });
      await review.getByRole("textbox", { name: "Review summary" }).fill("Scenic is nicer.");
      await review.getByRole("radio", { name: /Approve/ }).check();
      await cap.step(carol, "Carol, a writer, approves the pull request in her own browser", "carol");
      await review.getByRole("button", { name: "Submit review" }).click();
      await expect(review).toHaveCount(0);
      await cap.hold(carol);
      await carol.context().close();

      // 13. Alice merges exactly the approved head; the clone sees the merge on main.
      await alice.reload();
      await alice.getByRole("button", { name: "Merge…" }).click();
      await expect(mergeBox.getByText("Ready to merge.")).toBeVisible();
      await expect(mergeBox.getByRole("radio", { name: "Merge commit" })).toBeChecked();
      await cap.step(alice, "With the approval, the merge is ready: exact head and base, a merge commit");
      await shot(alice, "10-merge-ready");
      await mergeBox.getByRole("button", { name: "Merge", exact: true }).click();
      await expect(alice.locator(".review-bar").getByText("Merged", { exact: true })).toBeVisible();
      git(aliceToken, "fetch", "-q", "unbottle");
      const mergedMain = git(aliceToken, "rev-parse", "unbottle/main");
      expect(git(aliceToken, "log", "-1", "--format=%s", "unbottle/main")).toBe(`Merge PR #${prId}: Prefer scenic routes`);
      execFileSync("git", ["-C", work, "merge-base", "--is-ancestor", head, "unbottle/main"], { env });
      await alice.goto(`${url}/repos/atlas/history`);
      await expect(alice.getByRole("list", { name: "Commits" }).getByRole("listitem").first()).toContainText(`Merge PR #${prId}`);
      await expect(alice.getByRole("list", { name: "Commits" }).getByRole("listitem").first()).toContainText(mergedMain.slice(0, 7));
      await noPageOverflow(alice);
      await cap.step(alice, "Merged: git fetch shows the merge on main, and History lists it");
      await shot(alice, "11-merged-history");
      await cap.hold(alice);
      await alice.context().close();

      expect(errors, "Unexpected browser exceptions").toEqual([]);
      succeeded = true;
    } finally {
      for (const child of children.reverse()) await stop(child);
      if (succeeded && !demo) rmSync(dir, { recursive: true, force: true });
    }
  });
}
