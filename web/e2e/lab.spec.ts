import { test, expect, type Browser, type BrowserContextOptions, type Locator, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

// The experimental Continuous Lab, end to end in WorkOS mode with synthetic users and no
// GitHub account, against a repository hosted by Unbottle with UNBOTTLE_CONTINUOUS_POC=1:
// private autosaved workspaces, explicit shares of exact revisions and what another person
// can't see, candidates composed from shared revisions, the server's declarative checks failing
// for a cross-file version mismatch and passing after a new revision (the first candidate stays
// pinned), promotion and its downloads, the autosave queue under a slow and a lost save, a
// workspace saved from another tab, a refused path, an adoption conflict, stale policy and
// channel refusals, a reader's direct API calls, and phone/foldable layouts.
//
// Simulated, not live: the lost save's network failure (Playwright aborts the connection after
// the server answered), the WorkOS identity provider and GitHub (local fakes). Everything else
// is the real server, database and object store.
//
// UNBOTTLE_LAB_DEMO=1 records the actors' browsers and pauses after each captioned step for
// readable videos; actions and assertions are the same either way.

const demo = !!process.env.UNBOTTLE_LAB_DEMO;
const evidence = process.env.UNBOTTLE_E2E_EVIDENCE;

type Caption = { at: number; text: string; who: string };
function captions(info: TestInfo) {
  const start = Date.now();
  const steps: Caption[] = [];
  const actors: Record<string, number> = {};
  const save = () => demo && writeFileSync(info.outputPath("captions.json"), JSON.stringify({ start, actors, steps }, null, 2));
  return {
    actor(who: string) {
      actors[who] = (Date.now() - start) / 1000;
      save();
    },
    async step(page: Page, text: string, who = "alice") {
      steps.push({ at: (Date.now() - start) / 1000, text, who });
      save();
      if (demo) await page.waitForTimeout(3500);
    },
    async hold(page: Page) {
      if (demo) await page.waitForTimeout(5500);
    },
  };
}

const phone = { viewport: { width: 390, height: 844 }, screen: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true };
const SAMPLE_API = `{\n  "name": "notes-api",\n  "version": 2,\n  "endpoints": ["/notes", "/notes/{id}"]\n}\n`;
const SAMPLE_UI = `{\n  "name": "notes-web",\n  "apiVersion": 1,\n  "screens": ["list", "editor"]\n}\n`;
const FIXED_UI = SAMPLE_UI.replace('"apiVersion": 1', '"apiVersion": 2');
const demoRules = [
  { id: "api-schema-json", kind: "json_valid", path: "api/schema.json" },
  { id: "ui-client-json", kind: "json_valid", path: "web/client.json" },
  { id: "api-version-match", kind: "json_pointer_equal", left: { path: "api/schema.json", pointer: "/version" }, right: { path: "web/client.json", pointer: "/apiVersion" } },
];

async function noPageOverflow(page: Page) {
  const [inner, scroll] = await page.evaluate(() => [innerWidth, document.documentElement.scrollWidth]);
  expect(scroll, "the page itself never scrolls sideways").toBeLessThanOrEqual(inner);
}

type Rev = { id: string };
type ChangeJSON = { id: string; head?: Rev; shared: { revision: Rev }[]; revisions: { id: Rev }[]; dependencies?: { revision: Rev }[] };

// One isolated server with a fake identity provider for each test.
async function lab(info: TestInfo) {
  const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
  const bin = process.env.UNBOTTLE_E2E_BIN;
  if (!bin) throw new Error("Run this suite with the Playwright global setup");
  const dir = info.outputPath("testdata");
  mkdirSync(dir, { recursive: true });
  const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_)/.test(key)));
  Object.assign(env, { GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1", GIT_TERMINAL_PROMPT: "0" });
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
    UNBOTTLE_CONTINUOUS_POC: "1",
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
  await launch("unbottle-fakegh", ["-addr", github.slice(7)], "github.log").ready(`${github}/api/v3/user`);
  await launch("unbottle-fakeworkos", ["-addr", workos.slice(7), "-client", "client_e2e",
    "-member", "user_alice=alice@acme.example:org_acme01:member:Alice Example",
    "-member", "user_bob=bob@acme.example:org_acme01:member:Bob Example",
    "-member", "user_dave=dave@acme.example:org_acme01:member:Dave Example"], "workos.log").ready(`${workos}/sso/jwks/client_e2e`);
  await launch("unbottle-server", [], "server.log").ready(`${url}/readyz`);
  const errors: string[] = [];
  return {
    url, dir, errors,
    async open(b: Browser, email: string, opts: { record?: boolean; context?: BrowserContextOptions; cap?: ReturnType<typeof captions> } = {}) {
      const options: BrowserContextOptions = { viewport: { width: 1440, height: 900 }, acceptDownloads: true, ...opts.context };
      const who = email.split("@")[0];
      if (demo && opts.record) options.recordVideo = { dir: info.outputPath(`video-${who}`), size: options.viewport! };
      const page = await (await b.newContext(options)).newPage();
      if (demo && opts.record) opts.cap?.actor(who);
      page.on("pageerror", (e) => errors.push(e.message));
      await page.goto(url);
      await page.getByRole("link", { name: "Sign in with your company account" }).click();
      await page.getByRole("button", { name: email }).click();
      await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
      return page;
    },
    // A direct API request with the page's session; answers status and body.
    async raw(page: Page, method: string, path: string, data?: unknown) {
      const me = await (await page.request.get(`${url}/api/me`)).json();
      const res = await page.request.fetch(`${url}${path}`, { method, data, headers: { "X-CSRF-Token": me.csrf } });
      const text = await res.text();
      let body: Record<string, unknown> = {};
      try { body = JSON.parse(text); } catch { /* not JSON */ }
      return { status: res.status(), body };
    },
    async call(page: Page, method: string, path: string, data?: unknown) {
      const r = await this.raw(page, method, path, data);
      if (r.status >= 400) throw new Error(`${method} ${path}: ${r.status} ${JSON.stringify(r.body)}`);
      return r.body as any;
    },
    async close() {
      for (const child of children.reverse()) await stop(child);
    },
  };
}
type Lab = Awaited<ReturnType<typeof lab>>;

// A hosted repository with Alice as admin, Bob writing and Dave reading.
async function hostedRepo(L: Lab, b: Browser, name: string) {
  for (const email of ["bob@acme.example", "dave@acme.example"]) await (await L.open(b, email)).context().close();
  return async (alice: Page) => {
    await L.call(alice, "POST", "/api/repos/native", { name });
    const access = await L.call(alice, "GET", `/api/repos/${name}/access`) as { members: { userId: number; email?: string }[] };
    const id = (email: string) => access.members.find((m) => m.email === email)!.userId;
    await L.call(alice, "PUT", `/api/repos/${name}/access/grants/${id("bob@acme.example")}`, { permission: "write" });
    await L.call(alice, "PUT", `/api/repos/${name}/access/grants/${id("dave@acme.example")}`, { permission: "read" });
  };
}

const saveState = (p: Page) => p.locator(".lab-savestate");
async function typeInto(field: Locator, text: string) {
  if (demo) await field.pressSequentially(text, { delay: 30 });
  else await field.fill((await field.inputValue()) + text);
}
async function newChange(page: Page, title: string) {
  await page.getByLabel("Change title").fill(title);
  await page.getByRole("button", { name: "Create change" }).click();
  await expect(page.getByRole("heading", { name: title, level: 2 })).toBeVisible();
}
async function addFile(page: Page, path: string, content: string) {
  await page.getByLabel("New file path").fill(path);
  await page.getByRole("button", { name: "Add file" }).click();
  const editor = page.getByLabel(`Contents of ${path}`);
  await expect(editor).toBeVisible();
  await typeInto(editor, content);
  await expect(saveState(page)).toHaveAttribute("data-state", "saved");
  return editor;
}
async function changeId(page: Page) {
  return /\/lab\/changes\/([^/?#]+)/.exec(page.url())![1];
}

// Minimal ustar reader: file name → content.
function untar(buf: Buffer) {
  const files = new Map<string, { mode: number; text: string }>();
  for (let off = 0; off + 512 <= buf.length; ) {
    const h = buf.subarray(off, off + 512);
    if (h.every((b) => b === 0)) break;
    const str = (a: number, n: number) => h.subarray(a, a + n).toString("utf8").replace(/\0.*$/s, "");
    const name = (str(345, 155) ? `${str(345, 155)}/` : "") + str(0, 100);
    const size = parseInt(str(124, 12).trim() || "0", 8);
    const type = str(156, 1);
    if (type === "0" || type === "") files.set(name, { mode: parseInt(str(100, 8).trim(), 8), text: buf.subarray(off + 512, off + 512 + size).toString("utf8") });
    off += 512 + Math.ceil(size / 512) * 512;
  }
  return files;
}

test("continuous lab: private saves, exact shares, combined checks fail then pass, pinned candidate, promotion and downloads", async ({ browser }, info) => {
  test.setTimeout(demo ? 900_000 : 240_000);
  const cap = captions(info);
  const L = await lab(info);
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `lab-desktop-${name}.png`), fullPage: true });
  };
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example", { record: true, cap });
    await seed(alice);

    // 1. The experimental Lab link appears on the hosted repository; Alice creates the lab.
    await alice.goto(`${L.url}/repos/notes`);
    const tab = alice.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: /^Lab/ });
    await expect(tab).toContainText("experimental");
    await tab.click();
    await expect(alice.getByText("Start a Continuous Lab for notes")).toBeVisible();
    await expect(alice.getByText("This lab stores separate experimental history; ordinary Git branches are unchanged.")).toBeVisible();
    await expect(alice.getByRole("radio", { name: /Integration \(recommended\)/ })).toBeChecked();
    await cap.step(alice, "Alice (admin) opens the experimental Lab tab of a hosted repository: separate history, Git branches unchanged");
    await shot(alice, "01-setup");
    // This scenario covers the selected-revision (checkpoints) workflow; integration has its own.
    await alice.getByRole("radio", { name: /Checkpoints \(earlier flow\)/ }).check();
    await alice.getByRole("button", { name: "Create the lab" }).click();
    await expect(alice.getByText("checkpoints workflow")).toBeVisible();
    const status = alice.locator('dl[aria-label="Lab status"]');
    await expect(status).toContainText("main v1");
    await expect(status).toContainText("None yet");
    await cap.step(alice, "The lab starts from an empty snapshot: channel main at version 1, no checks, no release");
    await shot(alice, "02-overview-empty");

    // 2. Admin-configured declarative checks, from the guided preset.
    await alice.getByRole("button", { name: "Set up checks" }).click();
    await alice.getByRole("button", { name: "Use the demo checks (API and UI versions match)" }).click();
    await expect(alice.getByLabel("Rules (JSON)")).toHaveValue(/api-version-match/);
    await cap.step(alice, "She configures the server-run checks: both JSON files valid, API /version equal to the client's /apiVersion");
    await shot(alice, "03-policy-editor");
    await alice.getByRole("button", { name: "Save as policy v1" }).click();
    await expect(alice.getByRole("list", { name: "Checks in policy version 1" }).getByRole("listitem")).toHaveCount(3);

    // 3. Alice's private workspace autosaves; she shares exactly one revision.
    await newChange(alice, "API: schema v2");
    await addFile(alice, "api/schema.json", SAMPLE_API);
    await expect(saveState(alice)).toContainText("All changes saved");
    await cap.step(alice, "In her private workspace the file autosaves a moment after she stops typing: a durable revision");
    await shot(alice, "04-workspace-saved");
    const aliceChange = await changeId(alice);
    await alice.getByRole("button", { name: /^Share this revision \(/ }).click();
    await expect(alice.locator("#share-help")).toContainText("Others can see this exact revision");
    const sharedA = (await L.call(alice, "GET", `/api/repos/notes/lab/changes/${aliceChange}`) as ChangeJSON).shared[0].revision.id;
    await cap.step(alice, "She shares exactly this revision; later saves stay private");
    // A later private save does not move the share.
    const editor = alice.getByLabel("Contents of api/schema.json");
    await editor.fill(SAMPLE_API.replace('"version": 2,', '"version": 2,\n  "draft": "private notes",'));
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    const privateHead = (await L.call(alice, "GET", `/api/repos/notes/lab/changes/${aliceChange}`) as ChangeJSON).head!.id;
    expect(privateHead).not.toBe(sharedA);
    await expect(alice.locator("#share-help")).toContainText("later saves stay private until shared");
    await cap.step(alice, "A later private save gets a new head; the shared checkpoint stays where it was");
    await shot(alice, "05-private-after-share");

    // 4. Bob sees only the shared revision; the private head is invisible, also to direct API reads.
    const bob = await L.open(browser, "bob@acme.example", { record: true, cap });
    await bob.goto(`${L.url}/repos/notes/lab`);
    const shared = bob.getByRole("list", { name: "Changes shared by others" });
    await expect(shared).toContainText("API: schema v2");
    await shared.getByRole("link", { name: /API: schema v2/ }).click();
    await expect(bob.getByText("Shared by Alice Example").first()).toBeVisible();
    await expect(bob.getByRole("list", { name: "Shared revisions" }).getByRole("listitem")).toHaveCount(1);
    await expect(bob.locator("main")).not.toContainText(privateHead.slice(0, 13));
    await expect(bob.getByLabel("Contents of api/schema.json")).toHaveCount(0);
    await cap.step(bob, "Bob (writer) sees Alice's change with only the revision she shared: no head, no private saves", "bob");
    await shot(bob, "06-shared-view");
    for (const path of [`/revisions/${privateHead}`, `/revisions/${privateHead}/file?path=api%2Fschema.json`, `/revisions/${privateHead}/manifest`])
      expect((await L.raw(bob, "GET", `/api/repos/notes/lab${path}`)).status, path).toBe(404);
    const bobView = await L.call(bob, "GET", `/api/repos/notes/lab/changes/${aliceChange}`) as ChangeJSON;
    expect(bobView.head).toBeUndefined();
    expect(JSON.stringify(bobView)).not.toContain(privateHead);
    expect((await L.raw(bob, "POST", `/api/repos/notes/lab/changes/${aliceChange}/saves`, { expectedHead: sharedA, idempotencyKey: "bob-1", operations: [{ op: "delete", path: "api/schema.json" }] })).status).toBe(404);

    // 5. Bob's independent change, written against API version 1.
    await bob.goto(`${L.url}/repos/notes/lab`);
    await newChange(bob, "UI: notes client");
    await addFile(bob, "web/client.json", SAMPLE_UI);
    const bobChange = await changeId(bob);
    await bob.getByRole("button", { name: /^Share this revision \(/ }).click();
    await expect(bob.locator("#share-help")).toContainText("Others can see this exact revision");
    const sharedB1 = (await L.call(bob, "GET", `/api/repos/notes/lab/changes/${bobChange}`) as ChangeJSON).shared[0].revision.id;
    await cap.step(bob, "Bob writes the UI client against API version 1 in his own workspace and shares it", "bob");

    // 6. The combination fails the configured cross-file check.
    await bob.goto(`${L.url}/repos/notes/lab`);
    const compose = bob.getByRole("form", { name: "Compose a candidate" });
    await compose.getByLabel(/^API: schema v2/).selectOption(sharedA);
    await compose.getByLabel(/^UI: notes client/).selectOption(sharedB1);
    await cap.step(bob, "He composes a candidate from the two exact shared revisions (nothing is preselected)", "bob");
    await shot(bob, "07-compose");
    await compose.getByRole("button", { name: "Compose from 2 revisions" }).click();
    await expect(bob.getByRole("heading", { name: /^Candidate cand_/ })).toBeVisible();
    const cand1 = /\/candidates\/([^/?#]+)/.exec(bob.url())![1];
    await bob.getByRole("button", { name: "Run the configured checks" }).click();
    const checks = bob.getByRole("list", { name: "Checks in policy version 1" });
    await expect(checks.getByRole("listitem").filter({ hasText: "id api-version-match" })).toContainText("failed");
    await expect(checks.getByRole("listitem").filter({ hasText: "id api-schema-json" })).toContainText("passed");
    await expect(bob.locator(".lab-badge").first()).toHaveText("failed");
    await cap.step(bob, "The server's configured checks fail for the combination: API version 2, client still on 1", "bob");
    await cap.hold(bob);
    await shot(bob, "08-candidate-failed");
    await bob.getByRole("list", { name: "Changed files" }).getByRole("link", { name: /web\/client\.json/ }).click();
    await expect(bob.getByRole("region", { name: "Changes to web/client.json" })).toContainText('"apiVersion": 1');

    // 7. Bob fixes his client in a new revision and shares it; the failed candidate stays pinned.
    await bob.goto(`${L.url}/repos/notes/lab/changes/${bobChange}`);
    await bob.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: /web\/client\.json/ }).click();
    const client = bob.getByLabel("Contents of web/client.json");
    await client.fill(FIXED_UI);
    await expect(saveState(bob)).toHaveAttribute("data-state", "saved");
    await bob.getByRole("button", { name: /^Share this revision \(/ }).click();
    await expect(bob.locator("#share-help")).toContainText("Others can see this exact revision");
    const sharedB2 = (await L.call(bob, "GET", `/api/repos/notes/lab/changes/${bobChange}`) as ChangeJSON).shared.map((s) => s.revision.id).find((x) => x !== sharedB1)!;
    expect(sharedB2).toBeTruthy();
    await cap.step(bob, "Bob updates the client to apiVersion 2: it autosaves as a new revision, which he shares", "bob");
    await bob.goto(`${L.url}/repos/notes/lab/candidates/${cand1}`);
    await expect(bob.locator(".lab-badge").first()).toHaveText("failed");
    await expect(bob.getByRole("list", { name: "Inputs" })).toContainText(sharedB1.slice(0, 13));
    const pinned = await L.call(bob, "GET", `/api/repos/notes/lab/candidates/${cand1}`);
    expect(pinned.inputs.map((i: { revision: Rev }) => i.revision.id).sort()).toEqual([sharedA, sharedB1].sort());
    await cap.step(bob, "The first candidate is immutable: same inputs, same failed result, despite the newer revision", "bob");

    // 8. The new combination passes.
    await bob.goto(`${L.url}/repos/notes/lab`);
    await compose.getByLabel(/^API: schema v2/).selectOption(sharedA);
    await compose.getByLabel(/^UI: notes client/).selectOption(sharedB2);
    await compose.getByRole("button", { name: "Compose from 2 revisions" }).click();
    await expect(bob.getByRole("heading", { name: /^Candidate cand_/ })).toBeVisible();
    const cand2 = /\/candidates\/([^/?#]+)/.exec(bob.url())![1];
    expect(cand2).not.toBe(cand1);
    await bob.getByRole("button", { name: "Run the configured checks" }).click();
    await expect(bob.locator(".lab-badge").first()).toHaveText("passed");
    await expect(bob.getByText("Only a repository administrator can promote.")).toBeVisible();
    expect((await L.raw(bob, "POST", `/api/repos/notes/lab/candidates/${cand2}/promote`, { expectedChannelVersion: 1 })).status).toBe(403);
    await cap.step(bob, "With the fixed revision the configured checks pass. Bob can't promote: that needs an administrator", "bob");
    await shot(bob, "09-candidate-passed");

    // 9. Alice promotes; it survives a reload; both downloads decode.
    await alice.goto(`${L.url}/repos/notes/lab/candidates/${cand2}`);
    await expect(alice.getByText("Promoting makes it v2")).toBeVisible();
    await cap.step(alice, "Alice reviews the passing candidate: exact inputs, base v1, policy v1");
    await alice.getByRole("button", { name: "Promote to main v2" }).click();
    await expect(alice.getByText("Release 1 · main v2")).toBeVisible();
    await alice.reload();
    await expect(alice.getByText("Release 1 · main v2")).toBeVisible();
    await expect(alice.locator(".lab-badge").first()).toHaveText("promoted");
    await cap.step(alice, "Promotion moves the lab channel to v2 and stores the source archive; it survives a reload. No deployment, no Git change");
    await shot(alice, "10-promoted");
    const out = info.outputPath("downloads");
    mkdirSync(out, { recursive: true });
    const [tar] = await Promise.all([alice.waitForEvent("download"), alice.getByRole("link", { name: "Download source archive" }).click()]);
    await tar.saveAs(resolve(out, "release.tar"));
    const files = untar(readFileSync(resolve(out, "release.tar")));
    expect([...files.keys()].sort()).toEqual(["api/schema.json", "web/client.json"]);
    expect(files.get("web/client.json")!.text).toBe(FIXED_UI);
    expect(files.get("api/schema.json")!.text).toBe(SAMPLE_API);
    const [bundle] = await Promise.all([alice.waitForEvent("download"), alice.getByRole("link", { name: "Download Git bundle" }).click()]);
    await bundle.saveAs(resolve(out, "release.bundle"));
    const clone = resolve(out, "clone");
    execFileSync("git", ["clone", "-q", "-b", "lab-release-1", resolve(out, "release.bundle"), clone], { env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" } });
    expect(readFileSync(resolve(clone, "web/client.json"), "utf8")).toBe(FIXED_UI);
    expect(execFileSync("git", ["-C", clone, "rev-list", "--count", "HEAD"], { encoding: "utf8" }).trim()).toBe("1");
    await cap.step(alice, "The source archive and a single-commit Git bundle download and decode with the promoted files");

    // 10. The old candidate is stale now; the channel moved.
    await alice.goto(`${L.url}/repos/notes/lab/candidates/${cand1}`);
    await expect(alice.getByText(/composed on v1, but the channel is now at v2/)).toBeVisible();
    const stale = await L.raw(alice, "POST", `/api/repos/notes/lab/candidates/${cand1}/promote`, { expectedChannelVersion: 2 });
    expect(stale.status).toBe(409);
    expect(["stale_channel", "validation_failed", "not_validated"]).toContain(stale.body.reason);
    await alice.goto(`${L.url}/repos/notes/lab`);
    await expect(alice.locator('dl[aria-label="Lab status"]')).toContainText("Release 1");
    await expect(alice.getByRole("list", { name: "Releases" }).locator(".lab-current")).toHaveText("current");
    await cap.step(alice, "The overview shows the channel at v2 and release 1 as current; the old candidate can't be promoted");
    await cap.hold(alice);
    await shot(alice, "11-overview-released");

    // 11. Dave can read but not write, validate, set checks or promote, in the UI or directly.
    const dave = await L.open(browser, "dave@acme.example");
    await dave.goto(`${L.url}/repos/notes/lab`);
    await expect(dave.getByText("You have read access: you can view shared work but not create changes.")).toBeVisible();
    await expect(dave.getByRole("button", { name: "Create change" })).toHaveCount(0);
    await expect(dave.getByRole("form", { name: "Compose a candidate" })).toHaveCount(0);
    await expect(dave.getByRole("button", { name: /checks/ })).toHaveCount(0);
    await shot(dave, "12-reader");
    await dave.goto(`${L.url}/repos/notes/lab/candidates/${cand2}`);
    await expect(dave.getByRole("button", { name: /Run the configured checks/ })).toHaveCount(0);
    for (const [method, path, data] of [
      ["POST", "/changes", { title: "Reader change" }],
      ["POST", `/candidates/${cand2}/validate`, {}],
      ["POST", "/candidates", { baseChannelVersion: 2, inputs: [sharedA], idempotencyKey: "dave-1" }],
      ["POST", `/candidates/${cand2}/promote`, { expectedChannelVersion: 2 }],
      ["PUT", "/policy", { expectedVersion: 1, rules: demoRules }],
      ["POST", "/changes/" + bobChange + "/shares", { revision: sharedB2 }],
    ] as const) {
      const r = await L.raw(dave, method, `/api/repos/notes/lab${path}`, data);
      expect([403, 404], `${method} ${path} → ${r.status} ${JSON.stringify(r.body)}`).toContain(r.status);
    }
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded && !demo) rmSync(L.dir, { recursive: true, force: true });
  }
});

test("lab autosave: a slow and a lost save with later edits, another tab's save, a refused path, an adoption conflict and stale policy", async ({ browser }, info) => {
  test.setTimeout(demo ? 900_000 : 240_000);
  const cap = captions(info);
  const L = await lab(info);
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `lab-autosave-${name}.png`), fullPage: true });
  };
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example", { record: true, cap });
    await seed(alice);
    await L.call(alice, "POST", "/api/repos/notes/lab", { workflow: "checkpoints" });
    await L.call(alice, "PUT", "/api/repos/notes/lab/policy", { expectedVersion: 0, rules: [{ id: "notes-exist", kind: "required_path", path: "notes.txt" }] });
    await alice.goto(`${L.url}/repos/notes/lab`);
    await newChange(alice, "Meeting notes");
    const change = await changeId(alice);
    const editor = await addFile(alice, "notes.txt", "first draft");
    await cap.step(alice, "Alice's workspace autosaves after a brief pause");

    // 1. A slow save whose answer is lost, with edits typed while it's on its way. Simulated:
    //    Playwright holds the request, lets the server apply it, then drops the connection.
    const sent: { idempotencyKey: string; expectedHead: string; operations: { content?: string }[] }[] = [];
    let held = 0;
    await alice.route("**/lab/changes/*/saves", async (route) => {
      sent.push(route.request().postDataJSON());
      if (held === 0) {
        held++;
        await new Promise((r) => setTimeout(r, demo ? 4000 : 2500));
        await route.fetch(); // the server saves it…
        await route.abort("connectionreset"); // …but the answer never arrives
        return;
      }
      if (held === 1) {
        held++;
        await new Promise((r) => setTimeout(r, 1500)); // a slow retry
      }
      await route.continue();
    });
    await typeInto(editor, ", second line");
    await expect(saveState(alice)).toHaveAttribute("data-state", "saving");
    await typeInto(editor, ", typed while saving");
    await expect(saveState(alice)).toContainText("more edits waiting");
    await cap.step(alice, "A slow save is on its way; she keeps typing. The newer text waits for its own save");
    await shot(alice, "01-saving-more-waiting");
    await expect(saveState(alice)).toHaveAttribute("data-state", "retrying");
    await expect(saveState(alice)).toContainText("retrying the same save");
    await shot(alice, "02-retrying");
    await cap.step(alice, "The answer is lost (simulated network failure). The same save is retried with the same key");
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved", { timeout: 15_000 });
    await expect(editor).toHaveValue("first draft, second line, typed while saving");
    await cap.step(alice, "The server recognised the retry; then the newer text saved as a separate revision");
    await alice.unroute("**/lab/changes/*/saves");
    expect(sent.length).toBe(3);
    expect(sent[1]).toEqual(sent[0]);
    expect(sent[2].idempotencyKey).not.toBe(sent[0].idempotencyKey);
    expect(sent[2].operations[0].content).toBe("first draft, second line, typed while saving");
    let c = await L.call(alice, "GET", `/api/repos/notes/lab/changes/${change}`) as ChangeJSON;
    // workspace start + "first draft" + the lost-then-replayed save + the queued save: never a duplicate.
    expect(c.revisions.length).toBe(4);
    expect(sent[2].expectedHead).toBe(c.revisions[1].id.id);
    const file = await L.call(alice, "GET", `/api/repos/notes/lab/revisions/${c.head!.id}/file?path=notes.txt`);
    expect(file.content).toBe("first draft, second line, typed while saving");

    // 2. Another tab saves the same workspace; this tab's next save is refused and kept.
    const other = await alice.context().newPage();
    await other.goto(`${L.url}/repos/notes/lab/changes/${change}`);
    await other.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: /notes\.txt/ }).click();
    const otherEditor = other.getByLabel("Contents of notes.txt");
    await expect(otherEditor).toHaveValue("first draft, second line, typed while saving");
    await typeInto(otherEditor, " [from the other tab]");
    await expect(saveState(other)).toHaveAttribute("data-state", "saved");
    await other.close();
    await alice.bringToFront();
    await typeInto(editor, " [this tab]");
    const recovery = alice.locator(".lab-recovery");
    await expect(recovery).toContainText("This workspace moved since this page saved");
    await expect(saveState(alice)).toHaveAttribute("data-state", "blocked");
    await expect(editor).toHaveValue("first draft, second line, typed while saving [this tab]");
    await cap.step(alice, "Another tab saved meanwhile: this save is refused (stale head), autosave stops, her text is kept");
    await shot(alice, "03-stale-head");
    await recovery.getByRole("button", { name: "Compare with the latest revision" }).click();
    await expect(recovery.locator(".lab-pair")).toContainText("[from the other tab]");
    await expect(recovery.locator(".lab-pair")).toContainText("[this tab]");
    await cap.step(alice, "She compares the latest revision with her unsent draft before deciding");
    await shot(alice, "04-compare");
    await recovery.getByRole("button", { name: /^Save my edits on top of/ }).click();
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    c = await L.call(alice, "GET", `/api/repos/notes/lab/changes/${change}`) as ChangeJSON;
    expect((await L.call(alice, "GET", `/api/repos/notes/lab/revisions/${c.head!.id}/file?path=notes.txt`)).content).toBe("first draft, second line, typed while saving [this tab]");
    await cap.step(alice, "Only after her deliberate choice is the draft saved on top of the new head");

    // 3. A path the server refuses: kept until removed, then autosave resumes.
    await alice.getByLabel("New file path").fill(".git/config");
    await alice.getByRole("button", { name: "Add file" }).click();
    await typeInto(alice.getByLabel("Contents of .git/config"), "[core]");
    await expect(recovery).toContainText("The server refused this save");
    await expect(recovery.locator(".reason")).toHaveText("invalid_path");
    await cap.step(alice, "A file under .git/ is refused by the server; the draft is kept and nothing else is lost");
    await shot(alice, "05-invalid-path");
    await recovery.getByRole("button", { name: "Remove .git/config from my draft" }).click();
    await alice.locator(".lab-recovery").getByRole("button", { name: "Resume autosave" }).click();
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    await expect(alice.getByRole("list", { name: "Workspace files" })).not.toContainText(".git/config");

    // 4. Adopting another change's shared revision that edits the same file differently.
    await alice.getByRole("button", { name: /^Share this revision \(/ }).click();
    await expect(alice.locator("#share-help")).toContainText("Others can see this exact revision");
    const otherChange = await L.call(alice, "POST", "/api/repos/notes/lab/changes", { title: "Agenda" }) as ChangeJSON;
    const saved = await L.call(alice, "POST", `/api/repos/notes/lab/changes/${otherChange.id}/saves`, {
      expectedHead: otherChange.head!.id, idempotencyKey: "agenda-1", message: "Agenda", operations: [{ op: "put", path: "notes.txt", mode: "file", content: "agenda\n" }],
    });
    await L.call(alice, "POST", `/api/repos/notes/lab/changes/${otherChange.id}/shares`, { revision: saved.revision.id.id });
    await alice.reload();
    const adopt = alice.getByRole("form", { name: "Adopt a shared revision" });
    await adopt.getByLabel("Shared revision to adopt").selectOption(saved.revision.id.id);
    await adopt.getByRole("button", { name: /^Adopt / }).click();
    await expect(adopt.locator(".lab-pair")).toContainText("notes.txt");
    await expect(adopt.locator(".lab-pair")).toContainText("agenda");
    await expect(adopt.locator(".lab-pair")).toContainText("[this tab]");
    await cap.step(alice, "Adopting another change's shared revision conflicts on notes.txt: nothing is saved, both versions are shown");
    await shot(alice, "06-adopt-conflict");
    await adopt.getByRole("button", { name: "Copy their version into my draft" }).click();
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    await adopt.getByRole("button", { name: /^Adopt / }).click();
    await expect(alice.getByRole("heading", { name: /^Files at / })).toBeVisible();
    c = await L.call(alice, "GET", `/api/repos/notes/lab/changes/${change}`) as ChangeJSON;
    expect(c.dependencies?.map((d) => d.revision.id)).toContain(saved.revision.id.id);
    await cap.step(alice, "After resolving by hand (a new save), adopting succeeds and records the dependency");

    // 5. Checks changed after a candidate was composed and validated: promotion is refused.
    const cand = await L.call(alice, "POST", "/api/repos/notes/lab/candidates", { baseChannelVersion: 1, inputs: [c.shared[0].revision.id], idempotencyKey: "cand-1" });
    expect((await L.call(alice, "POST", `/api/repos/notes/lab/candidates/${cand.id}/validate`, {})).status).toBe("passed");
    await L.call(alice, "PUT", "/api/repos/notes/lab/policy", { expectedVersion: 1, rules: [{ id: "notes-exist", kind: "required_path", path: "notes.txt" }, { id: "readme", kind: "required_path", path: "README.md" }] });
    await alice.goto(`${L.url}/repos/notes/lab/candidates/${cand.id}`);
    await expect(alice.getByText(/The configured checks are now policy v2; this candidate uses v1/)).toBeVisible();
    await alice.getByRole("button", { name: "Promote to main v2" }).click();
    await expect(alice.locator(".lab-refusal")).toContainText("The configured checks changed after this candidate was composed");
    await expect(alice.locator(".lab-refusal .reason")).toHaveText("policy_stale");
    await cap.step(alice, "The checks changed after this candidate passed: promotion is refused; compose a new candidate");
    await cap.hold(alice);
    await shot(alice, "07-policy-stale");
    expect((await L.raw(alice, "POST", `/api/repos/notes/lab/candidates/${cand.id}/promote`, { expectedChannelVersion: 0 })).status).toBe(409);
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded && !demo) rmSync(L.dir, { recursive: true, force: true });
  }
});

for (const [width, height, label] of [[390, 844, "phone"], [752, 835, "fold-inner"], [669, 951, "apple-fold-inner"]] as const) {
  test(`lab layout on ${label} (${width}×${height}): overview, workspace autosave and candidate`, async ({ browser }, info) => {
    test.setTimeout(demo ? 600_000 : 120_000);
    const cap = captions(info);
    const L = await lab(info);
    const shot = async (page: Page, name: string) => {
      if (evidence) await page.screenshot({ path: resolve(evidence, `lab-${label}-${name}.png`), fullPage: true });
    };
    let succeeded = false;
    try {
      const seed = await hostedRepo(L, browser, "notes");
      const context: BrowserContextOptions = label === "phone" ? { ...phone } : { viewport: { width, height }, hasTouch: true };
      const alice = await L.open(browser, "alice@acme.example", { record: label === "phone", cap, context });
      await seed(alice);
      await L.call(alice, "POST", "/api/repos/notes/lab", {}); // the default: integration workflow
      await L.call(alice, "PUT", "/api/repos/notes/lab/policy", { expectedVersion: 0, rules: demoRules });
      const made: string[] = [];
      for (const [title, path, content] of [["API: schema v2", "api/schema.json", SAMPLE_API], ["UI: notes client", "web/client.json", SAMPLE_UI]]) {
        const ch = await L.call(alice, "POST", "/api/repos/notes/lab/changes", { title }) as ChangeJSON;
        const s = await L.call(alice, "POST", `/api/repos/notes/lab/changes/${ch.id}/saves`, { expectedHead: ch.head!.id, idempotencyKey: `seed-${ch.id}`, message: title, operations: [{ op: "put", path, mode: "file", content }] });
        await L.call(alice, "POST", "/api/repos/notes/lab/integrate", { revision: s.revision.id.id, idempotencyKey: `int-${ch.id}` });
        made.push(ch.id, s.revision.id.id);
      }
      const cand = await L.call(alice, "POST", "/api/repos/notes/lab/candidates", { baseChannelVersion: 1, integrationVersion: 3, idempotencyKey: "cand-layout" });
      await L.call(alice, "POST", `/api/repos/notes/lab/candidates/${cand.id}/validate`, {});

      await alice.goto(`${L.url}/repos/notes`);
      await alice.getByRole("navigation", { name: "Repository" }).getByRole("link", { name: /^Lab/ }).click();
      await expect(alice.locator('dl[aria-label="Lab status"]')).toContainText("main v1");
      await expect(alice.getByRole("list", { name: "Development history" }).getByRole("listitem")).toHaveCount(3);
      await noPageOverflow(alice);
      await cap.step(alice, `Lab overview on a ${width}px screen: status, changes, candidates and checks stack without sideways scrolling`);
      await shot(alice, "01-overview");

      await alice.goto(`${L.url}/repos/notes/lab/changes/${made[2]}`);
      await alice.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: /web\/client\.json/ }).click();
      const editor = alice.getByLabel("Contents of web/client.json");
      await editor.fill(FIXED_UI);
      await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
      await expect(alice.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ })).toBeEnabled();
      await noPageOverflow(alice);
      // Keyboard: Save now and Share are reachable and labelled.
      await editor.focus();
      await alice.keyboard.press("Tab");
      await expect(alice.getByRole("button", { name: "Save now" })).toBeVisible();
      await cap.step(alice, "Editing on a narrow screen: the file list stacks above the editor; save state stays visible");
      await shot(alice, "02-workspace");

      await alice.goto(`${L.url}/repos/notes/lab/candidates/${cand.id}?file=web%2Fclient.json`);
      await expect(alice.getByRole("region", { name: "Changes to web/client.json" })).toBeVisible();
      await expect(alice.locator(".lab-badge").first()).toHaveText("failed");
      await noPageOverflow(alice);
      await cap.step(alice, "A candidate on a narrow screen: inputs, check results and the file content fit the width");
      await cap.hold(alice);
      await shot(alice, "03-candidate");
      expect(L.errors).toEqual([]);
      succeeded = true;
    } finally {
      await L.close();
      if (succeeded && !demo) rmSync(L.dir, { recursive: true, force: true });
    }
  });
}

// The CLI as an agent would use it, against the same real server: JSON in and out, a save
// retried from its request file (replayed, not duplicated), a stale head as a structured
// refusal, candidate, checks, promotion and exports that never overwrite.
test("lab CLI: agents integrating with request-file retries, a structured conflict, rebase and release against the real server", async ({ browser }, info) => {
  test.setTimeout(180_000);
  const L = await lab(info);
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example");
    await seed(alice);
    const { token } = await L.call(alice, "POST", "/api/tokens", { name: "lab agent" });
    const root = resolve(dirname(fileURLToPath(import.meta.url)), "..", "..");
    const cli = info.outputPath("unbottle");
    execFileSync("go", ["build", "-o", cli, "./cli/cmd/unbottle"], { cwd: root, env: { ...process.env, TMPDIR: process.env.TMPDIR || info.outputPath("") } });
    const work = info.outputPath("agent");
    mkdirSync(work, { recursive: true });
    const env = { PATH: process.env.PATH, HOME: work, XDG_CONFIG_HOME: work, UNBOTTLE_URL: L.url, UNBOTTLE_TOKEN: token };
    const run = (...args: string[]) => {
      try {
        return { code: 0, out: JSON.parse(execFileSync(cli, ["lab", ...args], { cwd: work, env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] })) };
      } catch (e) {
        const err = e as { status: number; stdout: string };
        return { code: err.status, out: JSON.parse(err.stdout) };
      }
    };
    const log: unknown[] = [];
    const ok = (...args: string[]) => {
      const r = run(...args);
      log.push({ args, ...r });
      expect(r.code, `${args.join(" ")} → ${JSON.stringify(r.out)}`).toBe(0);
      return r.out;
    };

    expect(ok("status", "notes").lab).toBeNull();
    expect(ok("init", "notes").workflow).toBe("integration");
    writeFileSync(resolve(work, "rules.json"), JSON.stringify(demoRules));
    expect(ok("policy", "set", "notes", "rules.json", "-expected-version", "0").version).toBe(1);

    // Agent A: the API schema, saved from a request file whose key and head are kept in it.
    const api = ok("change", "create", "notes", "-title", "API: schema v2");
    expect(api.base.integrationVersion).toBe(1);
    writeFileSync(resolve(work, "schema.json"), SAMPLE_API);
    writeFileSync(resolve(work, "save-api.json"), JSON.stringify({ message: "API v2", operations: [{ op: "put", path: "api/schema.json", file: "schema.json" }] }));
    const first = ok("save", "notes", api.id, "save-api.json", "-expected-head", "current");
    expect(first.replayed).toBe(false);
    expect(first.keySource).toBe("saved");
    const persisted = JSON.parse(readFileSync(resolve(work, "save-api.json"), "utf8"));
    expect(persisted.idempotencyKey).toBe(first.idempotencyKey);
    expect(persisted.expectedHead).toBe(api.head.id);
    // Rerunning the same command (as after a lost answer) replays the original result.
    const again = ok("save", "notes", api.id, "save-api.json");
    expect(again.replayed).toBe(true);
    expect(again.revision.id.id).toBe(first.revision.id.id);
    expect(ok("change", "show", "notes", api.id).revisions.length).toBe(2);
    // A new body against the old head is a structured stale_head refusal.
    writeFileSync(resolve(work, "late.json"), JSON.stringify({ expectedHead: api.head.id, operations: [{ op: "delete", path: "api/schema.json" }] }));
    const stale = run("save", "notes", api.id, "late.json");
    expect(stale.code).toBe(1);
    expect(stale.out.reason).toBe("stale_head");
    expect(stale.out.details.currentHead.id).toBe(first.revision.id.id);

    // Agent B: the client, started from development v1 like A, edits web/client.json.
    const ui = ok("change", "create", "notes", "-title", "UI: notes client", "-base-integration", "current");
    writeFileSync(resolve(work, "save-ui.json"), JSON.stringify({ expectedHead: ui.head.id, operations: [{ op: "put", path: "web/client.json", content: SAMPLE_UI }] }));
    const uiSave = ok("save", "notes", ui.id, "save-ui.json");
    // Agent C: also edits web/client.json from v1.
    const other = ok("change", "create", "notes", "-title", "Client: use API v2");
    writeFileSync(resolve(work, "save-other.json"), JSON.stringify({ expectedHead: other.head.id, operations: [{ op: "put", path: "web/client.json", content: FIXED_UI }] }));
    const otherSave = ok("save", "notes", other.id, "save-other.json");

    // Disjoint files integrate; the second edit of web/client.json is refused, structured.
    writeFileSync(resolve(work, "int-api.json"), JSON.stringify({ revision: first.revision.id.id }));
    const intA = ok("integrate", "notes", "int-api.json");
    expect(intA.integration.version).toBe(2);
    expect(ok("integrate", "notes", "int-api.json").replayed).toBe(true); // rerun: same key from the file
    expect(ok("integrate", "notes", "-revision", otherSave.revision.id.id).integration.version).toBe(3);
    const refused = run("integrate", "notes", "-revision", uiSave.revision.id.id, "-key", "b-int-1");
    log.push({ args: ["integrate (conflict)"], ...refused });
    expect(refused.code).toBe(1);
    expect(refused.out.reason).toBe("integration_conflict");
    expect(refused.out.details.conflicts).toEqual([{ path: "web/client.json", kind: "add_add" }]);
    expect(refused.out.details.current.id).toBeTruthy();
    expect(ok("integration", "notes").integration.version).toBe(3);

    // B resolves: keeps development's (API v2) client, rebases onto v3, integrates.
    writeFileSync(resolve(work, "rebase.json"), JSON.stringify({ resolutions: [{ path: "web/client.json", choice: "current" }] }));
    const rebased = ok("rebase", "notes", ui.id, "rebase.json", "-target", "current", "-expected-head", "current");
    expect(rebased.revision.kind).toBe("rebase");
    expect(JSON.parse(readFileSync(resolve(work, "rebase.json"), "utf8")).targetIntegrationVersion).toBe(3);
    expect(ok("rebase", "notes", ui.id, "rebase.json").replayed).toBe(true);
    // Nothing left for B to add: integrating the rebase is refused or a no-op, never a duplicate.
    const intB = run("integrate", "notes", "-revision", rebased.revision.id.id);
    log.push({ args: ["integrate (after rebase)"], ...intB });
    expect(ok("integration", "notes").integration.version).toBeLessThanOrEqual(4);

    // The workflow is fixed: selected-revision candidates are refused here.
    const mismatch = run("candidate", "create", "notes", "-base-version", "1", "-input", first.revision.id.id);
    expect(mismatch.code).toBe(1);
    expect(mismatch.out.reason).toBe("workflow_mismatch");

    const head = ok("integration", "notes").integration;
    expect(ok("ls", "notes", head.revision.id).entries.map((e: { path: string }) => e.path)).toEqual(["api/schema.json", "web/client.json"]);
    expect(ok("cat", "notes", head.revision.id, "web/client.json").content).toBe(FIXED_UI);
    const cand = ok("candidate", "create", "notes", "-base-version", "1", "-integration", "current", "-key", "agent-cand-1");
    expect(cand.integration.version).toBe(head.version);
    expect(ok("candidate", "create", "notes", "-base-version", "1", "-integration", String(head.version), "-key", "agent-cand-1").id).toBe(cand.id);
    expect(ok("validate", "notes", cand.id).status).toBe("passed");
    const rel = ok("promote", "notes", cand.id, "-expected-version", "1");
    expect(rel.number).toBe(1);
    // Retrying the promotion reports the existing release.
    const retried = run("promote", "notes", cand.id, "-expected-version", "1");
    log.push({ args: ["promote (retry)"], ...retried });
    expect(retried.code).toBe(0);
    expect(retried.out.release?.id ?? retried.out.id).toBe(rel.id);
    const tar = ok("export", "notes", rel.id, "-o", "release.tar");
    expect(tar.verified).toBe(true);
    expect(untar(readFileSync(resolve(work, "release.tar"))).get("web/client.json")!.text).toBe(FIXED_UI);
    expect(run("export", "notes", rel.id, "-o", "release.tar").out.error).toContain("already exists");
    const bundle = ok("export", "notes", rel.id, "-o", "release.bundle", "-format", "git-bundle");
    expect(bundle.gitCommit).toMatch(/^[0-9a-f]{40}$/);
    expect(ok("events", "notes").events.length).toBeGreaterThan(5);
    writeFileSync(info.outputPath("cli-log.json"), JSON.stringify(log, null, 2));
    if (evidence) writeFileSync(resolve(evidence, "lab-cli-log.json"), JSON.stringify(log, null, 2));
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded) rmSync(L.dir, { recursive: true, force: true });
  }
});

// Development integration (contract v2): several agents integrating different files at once
// all land, in the server's order; the combined state fails the configured check until fixed;
// two people editing the same file: the first accepted wins, the second sees base, current and
// their own version and must choose (no automatic winner), rebases with a combined version and
// integrates. Development is frozen into a candidate and released separately.
test("lab integration: concurrent disjoint integrations, same-file conflict resolved by rebase, freeze and release", async ({ browser }, info) => {
  test.setTimeout(demo ? 900_000 : 240_000);
  const cap = captions(info);
  const L = await lab(info);
  const shot = async (page: Page, name: string) => {
    if (evidence) await page.screenshot({ path: resolve(evidence, `lab-integration-${name}.png`), fullPage: true });
  };
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example", { record: true, cap });
    await seed(alice);
    await L.call(alice, "POST", "/api/repos/notes/lab", {});
    await L.call(alice, "PUT", "/api/repos/notes/lab/policy", { expectedVersion: 0, rules: demoRules });
    const bob = await L.open(browser, "bob@acme.example", { record: true, cap });

    // 1. Four agents (two people, two changes each) integrate different files at the same time.
    const agents = await Promise.all([alice, bob, alice, bob].map(async (page, i) => {
      const ch = await L.call(page, "POST", "/api/repos/notes/lab/changes", { title: `Agent ${i + 1}: docs/agent-${i + 1}.md`, baseIntegrationVersion: 1 }) as ChangeJSON;
      const s = await L.call(page, "POST", `/api/repos/notes/lab/changes/${ch.id}/saves`, {
        expectedHead: ch.head!.id, idempotencyKey: `agent-${i}`, message: `Agent ${i + 1}`, operations: [{ op: "put", path: `docs/agent-${i + 1}.md`, mode: "file", content: `# Agent ${i + 1}\n` }],
      });
      return { page, rev: s.revision.id.id as string };
    }));
    const results = await Promise.all(agents.map((a, i) => L.raw(a.page, "POST", "/api/repos/notes/lab/integrate", { revision: a.rev, idempotencyKey: `int-${i}` })));
    expect(results.map((r) => r.status)).toEqual([201, 201, 201, 201]);
    expect(results.map((r) => (r.body.integration as { version: number }).version).sort()).toEqual([2, 3, 4, 5]);
    const dev = await L.call(alice, "GET", "/api/repos/notes/lab/integration");
    expect(dev.integration.version).toBe(5);
    const files = await L.call(alice, "GET", `/api/repos/notes/lab/revisions/${dev.integration.revision.id}/manifest`);
    expect(files.entries.map((e: { path: string }) => e.path)).toEqual(["docs/agent-1.md", "docs/agent-2.md", "docs/agent-3.md", "docs/agent-4.md"]);

    await alice.goto(`${L.url}/repos/notes/lab`);
    await expect(alice.locator('dl[aria-label="Lab status"]')).toContainText("v5");
    await expect(alice.getByRole("list", { name: "Development history" }).getByRole("listitem")).toHaveCount(5);
    await cap.step(alice, "Four agents integrated different files at the same moment: all accepted, in the server's order (development v2–v5)");
    await shot(alice, "01-overview-concurrent");

    // 2. Bob writes the UI client in a change started from development, and integrates it.
    await bob.goto(`${L.url}/repos/notes/lab`);
    await expect(bob.getByText("Starts a private workspace from development v5")).toBeVisible();
    await newChange(bob, "UI: notes client");
    await expect(bob.getByText(/Private workspace · based on development v5/)).toBeVisible();
    await addFile(bob, "web/client.json", SAMPLE_UI);
    await bob.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    await expect(bob.locator(".lab-integrate [role=status]")).toContainText("as development v6");
    await cap.step(bob, "Bob starts from development v5, writes the UI client (API version 1) and integrates it as v6", "bob");
    await shot(bob, "02-integrated");

    // 3. Alice's API change also integrates (a different file); the combination fails the checks.
    await alice.goto(`${L.url}/repos/notes/lab`);
    await newChange(alice, "API: schema v2");
    await addFile(alice, "api/schema.json", SAMPLE_API);
    await alice.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    await expect(alice.locator(".lab-integrate [role=status]")).toContainText("as development v7");
    await alice.goto(`${L.url}/repos/notes/lab/integration`);
    await alice.getByRole("button", { name: "Freeze development v7 as a candidate" }).click();
    await expect(alice.getByText(/Frozen from development/)).toContainText("v7");
    await alice.getByRole("button", { name: "Run the configured checks" }).click();
    await expect(alice.locator(".lab-badge").first()).toHaveText("failed");
    await cap.step(alice, "Alice integrates API version 2 (v7). Frozen as a candidate, the combined state fails the version check");
    await shot(alice, "03-frozen-failed");

    // 4. Both edit web/client.json from v7. Alice is accepted first; Bob's integration is refused.
    await alice.goto(`${L.url}/repos/notes/lab`);
    await newChange(alice, "Client: use API v2");
    await alice.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: /web\/client\.json/ }).click();
    await alice.getByLabel("Contents of web/client.json").fill(FIXED_UI);
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    await bob.goto(`${L.url}/repos/notes/lab`);
    await newChange(bob, "UI: search screen");
    await expect(bob.getByText(/Private workspace · based on development v7/)).toBeVisible();
    await bob.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: /web\/client\.json/ }).click();
    const SEARCH_UI = SAMPLE_UI.replace('"screens": ["list", "editor"]', '"screens": ["list", "editor", "search"]');
    await bob.getByLabel("Contents of web/client.json").fill(SEARCH_UI);
    await expect(saveState(bob)).toHaveAttribute("data-state", "saved");
    await alice.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    await expect(alice.locator(".lab-integrate [role=status]")).toContainText("as development v8");
    await cap.step(alice, "Alice and Bob both edit web/client.json from v7. Alice's integration is accepted first: development v8");
    await bob.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    const conflict = bob.getByRole("group", { name: "Integration conflict" });
    await expect(conflict).toContainText("changed in development v8 since this revision's base");
    await expect(conflict).toContainText("both changed it differently");
    const columns = conflict.locator(".lab-three figure");
    await expect(columns.nth(0)).toContainText('"apiVersion": 1');
    await expect(columns.nth(0)).not.toContainText("search");
    await expect(columns.nth(1)).toContainText('"apiVersion": 2');
    await expect(columns.nth(2)).toContainText('"search"');
    const rebase = conflict.getByRole("button", { name: "Rebase onto development v8 with these choices" });
    await expect(rebase).toBeDisabled();
    await cap.step(bob, "Bob's integration is refused: same file. He sees base, development v8 (accepted first) and his own version; nothing is chosen for him", "bob");
    await cap.hold(bob);
    await shot(bob, "04-conflict");
    expect((await L.call(bob, "GET", "/api/repos/notes/lab/integration")).integration.version).toBe(8);

    // 5. Bob writes the combined version, rebases, and integrates.
    await conflict.getByRole("radio", { name: /Write the combined version/ }).check();
    await conflict.getByRole("button", { name: "Start from development's" }).click();
    const combined = FIXED_UI.replace('"screens": ["list", "editor"]', '"screens": ["list", "editor", "search"]');
    await conflict.getByLabel("Combined version of web/client.json").fill(combined);
    await cap.step(bob, "He writes the combined file: API version 2 from Alice plus his search screen", "bob");
    await shot(bob, "05-resolution");
    // The unsent resolution survives folding, unfolding and rotating the screen.
    for (const [width, height, label] of [[390, 844, "phone"], [752, 835, "fold-inner"], [669, 951, "apple-fold-inner"], [835, 752, "fold-rotated"], [1440, 900, "desktop"]] as const) {
      await bob.setViewportSize({ width, height });
      await expect(conflict.getByLabel("Combined version of web/client.json")).toHaveValue(combined);
      await expect(conflict.getByRole("radio", { name: /Write the combined version/ })).toBeChecked();
      await expect(rebase).toBeEnabled();
      await noPageOverflow(bob);
      if (label === "phone") {
        await conflict.getByLabel("Combined version of web/client.json").scrollIntoViewIfNeeded();
        await cap.step(bob, "On a 390px phone the three versions stack; his unsent combined text is still there after resizing", "bob");
        await shot(bob, "05b-resolution-phone");
      }
    }
    await rebase.click();
    await expect(bob.locator(".lab-integrate [role=status]")).toContainText("Rebased onto development v8");
    await expect(bob.getByText(/Private workspace · based on development v8/)).toBeVisible();
    const bobChange = await changeId(bob);
    const rebased = await L.call(bob, "GET", `/api/repos/notes/lab/changes/${bobChange}`) as ChangeJSON;
    expect(rebased.revisions.length).toBeGreaterThanOrEqual(3); // workspace start, his save, the rebase: earlier ones kept
    await bob.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    await expect(bob.locator(".lab-integrate [role=status]")).toContainText("as development v9");
    const v9 = await L.call(bob, "GET", "/api/repos/notes/lab/integration");
    expect((await L.call(bob, "GET", `/api/repos/notes/lab/revisions/${v9.integration.revision.id}/file?path=web%2Fclient.json`)).content).toBe(combined);
    await cap.step(bob, "The rebase is a new private revision on v8 (his earlier saves are kept); integrating it makes development v9", "bob");
    // A rebase onto a version that is no longer current is refused.
    const stale = await L.raw(bob, "POST", `/api/repos/notes/lab/changes/${bobChange}/rebase`, { expectedHead: rebased.head!.id, targetIntegrationVersion: 8, idempotencyKey: "stale-rebase", resolutions: [] });
    expect(stale.status).toBe(409);

    // 6. Development v9 frozen, checked and promoted; the release channel is separate.
    await alice.goto(`${L.url}/repos/notes/lab/integration`);
    await expect(alice.getByRole("list", { name: "Development history" }).getByRole("listitem").first()).toContainText("UI: search screen");
    await alice.getByRole("list", { name: "Development history" }).getByRole("link", { name: "View files of development v9" }).click();
    await alice.getByRole("link", { name: /web\/client\.json/ }).click();
    await expect(alice.getByRole("region", { name: "Changes to web/client.json" })).toContainText('"search"');
    await cap.step(alice, "Alice reviews development history: who integrated what, in order, and each version's changes");
    await shot(alice, "06-history");
    await alice.getByRole("button", { name: "Freeze development v9 as a candidate" }).click();
    await alice.getByRole("button", { name: "Run the configured checks" }).click();
    await expect(alice.locator(".lab-badge").first()).toHaveText("passed");
    await alice.getByRole("button", { name: "Promote to main v2" }).click();
    await expect(alice.getByText("Release 1 · main v2")).toBeVisible();
    await alice.goto(`${L.url}/repos/notes/lab`);
    const status = alice.locator('dl[aria-label="Lab status"]');
    await expect(status).toContainText("v9");
    await expect(status).toContainText("main v2");
    await cap.step(alice, "Frozen v9 passes the checks and is promoted: release main v2. Development (v9) and the release channel are separate lines");
    await cap.hold(alice);
    await shot(alice, "07-released");

    // 7. A reader sees development but can't integrate.
    const dave = await L.open(browser, "dave@acme.example");
    await dave.goto(`${L.url}/repos/notes/lab/integration`);
    await expect(dave.getByRole("list", { name: "Development history" }).getByRole("listitem")).toHaveCount(9);
    await expect(dave.getByRole("button", { name: /Freeze/ })).toHaveCount(0);
    const denied = await L.raw(dave, "POST", "/api/repos/notes/lab/integrate", { revision: agents[1].rev, idempotencyKey: "dave" });
    expect([403, 404]).toContain(denied.status);
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded && !demo) rmSync(L.dir, { recursive: true, force: true });
  }
});

// Regressions from the independent client review (review-sol-client.spec.ts): the reviewer's
// scenarios and assertions, plus the enclosing lab read and a real access revocation.
async function reviewWorkspace(L: Lab, page: Page) {
  await L.call(page, "POST", "/api/repos/native", { name: "notes" });
  await L.call(page, "POST", "/api/repos/notes/lab", { workflow: "checkpoints" });
  const ch = await L.call(page, "POST", "/api/repos/notes/lab/changes", { title: "Review synthetic" });
  const first = await L.call(page, "POST", `/api/repos/notes/lab/changes/${ch.id}/saves`, {
    expectedHead: ch.head.id, idempotencyKey: "review-seed", message: "seed",
    operations: [{ op: "put", path: "notes.txt", mode: "file", content: "old source" }],
  });
  await page.goto(`${L.url}/repos/notes/lab/changes/${ch.id}`);
  await page.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: "notes.txt", exact: true }).click();
  await expect(page.getByLabel("Contents of notes.txt")).toHaveValue("old source");
  return { ch, first };
}

test("review regression: continuing from a newer head edits that head's content, never the previous head's placeholder", async ({ browser }, info) => {
  test.setTimeout(90_000);
  const L = await lab(info);
  const alice = await L.open(browser, "alice@acme.example");
  let release = () => {};
  let succeeded = false;
  try {
    const { ch, first } = await reviewWorkspace(L, alice);
    // Another agent saves the same workspace through the API.
    const next = await L.call(alice, "POST", `/api/repos/notes/lab/changes/${ch.id}/saves`, {
      expectedHead: first.revision.id.id, idempotencyKey: "review-remote", message: "remote edit",
      operations: [{ op: "put", path: "notes.txt", mode: "file", content: "new source from other agent" }],
    });
    const gate = new Promise<void>((r) => { release = r; });
    await alice.route(`**/lab/revisions/${next.revision.id.id}/file?**`, async (route) => { await gate; await route.continue(); });
    await expect(alice.getByRole("button", { name: /^Continue from / })).toBeVisible({ timeout: 15_000 });
    await alice.getByRole("button", { name: /^Continue from / }).click();
    const editor = alice.getByLabel("Contents of notes.txt");
    // While the new head's file is still loading, nothing acts on the previous head's copy.
    await expect(alice.getByText(/Loading this file at lrev_\w+ before it can be edited/)).toBeVisible();
    await expect(editor).toHaveCount(0);
    await expect(alice.getByRole("button", { name: "Delete file" })).toBeDisabled();
    await expect(alice.getByRole("checkbox", { name: "Executable" }).last()).toBeDisabled();
    if (evidence) await alice.screenshot({ path: resolve(evidence, "lab-review-continue-loading.png"), fullPage: true });
    // The reviewer's flow, unchanged from here.
    if (!(await editor.isVisible()) || !(await editor.isEditable())) {
      release();
      await expect(editor).toHaveValue("new source from other agent");
    }
    const displayed = await editor.inputValue();
    await editor.fill(displayed + " plus my next edit");
    await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
    release();
    const current = await L.call(alice, "GET", `/api/repos/notes/lab/changes/${ch.id}`);
    const file = await L.call(alice, "GET", `/api/repos/notes/lab/revisions/${current.head.id}/file?path=notes.txt`);
    writeFileSync(info.outputPath("observed.json"), JSON.stringify({ previous: first.revision.id.id, continuedFrom: next.revision.id.id, savedHead: current.head.id, actual: file.content, displayedBeforeEdit: displayed }, null, 2));
    expect(file.content, "a normal edit after Continue must preserve the newly selected source").toBe("new source from other agent plus my next edit");
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    release();
    await alice.context().close();
    await L.close();
    if (succeeded) rmSync(L.dir, { recursive: true, force: true });
  }
});

for (const [what, route, notice] of [
  ["change", (ch: string) => `**/lab/changes/${ch}`, "Couldn't refresh this change"],
  ["lab", () => "**/api/repos/notes/lab", "Couldn't refresh the lab"],
] as const) {
  test(`review regression: a failed background read of the ${what} keeps the unsent draft`, async ({ browser }, info) => {
    test.setTimeout(90_000);
    const L = await lab(info);
    const alice = await L.open(browser, "alice@acme.example");
    let lost = 0;
    let succeeded = false;
    try {
      const { ch } = await reviewWorkspace(L, alice);
      // Hold every save outside the server, and fail the next poll plus its retry.
      await alice.route(`**/lab/changes/${ch.id}/saves`, (r) => r.abort("connectionreset"));
      await alice.getByLabel("Contents of notes.txt").fill("unique unsaved owned draft");
      await expect(saveState(alice)).toHaveAttribute("data-state", "retrying");
      await alice.route(route(ch.id), async (r) => {
        if (r.request().method() === "GET" && lost++ < 2) await r.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ error: "owned one read outage", reason: "unavailable" }) });
        else await r.continue();
      });
      await expect.poll(() => lost, { timeout: 20_000 }).toBeGreaterThanOrEqual(2);
      // The page stays, says the refresh failed, and the draft is still in the editor.
      await expect(alice.locator(".lab-refresh-failed")).toContainText(notice);
      await expect(alice.getByLabel("Contents of notes.txt")).toHaveValue("unique unsaved owned draft");
      await expect(alice.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: "notes.txt", exact: true })).toHaveAccessibleDescription("unsaved");
      if (evidence) await alice.screenshot({ path: resolve(evidence, `lab-review-${what}-read-failed.png`), fullPage: true });
      // The reviewer's recovery steps and assertion.
      const retry = alice.getByRole("button", { name: "Try again", exact: true });
      if (await retry.isVisible()) await retry.click();
      await expect(alice.getByRole("list", { name: "Workspace files" })).toBeVisible();
      await alice.getByRole("list", { name: "Workspace files" }).getByRole("button", { name: "notes.txt", exact: true }).click();
      const actual = await alice.getByLabel("Contents of notes.txt").inputValue();
      writeFileSync(info.outputPath("observed.json"), JSON.stringify({ actual, lost }, null, 2));
      expect(actual, "a failed background read must not dispose the unsaved autosave queue").toBe("unique unsaved owned draft");
      await expect(alice.locator(".lab-refresh-failed")).toHaveCount(0);
      // Saving works again once the network does: the kept draft reaches the server.
      await alice.unroute(`**/lab/changes/${ch.id}/saves`);
      await alice.getByRole("button", { name: "Save now" }).click();
      await expect(saveState(alice)).toHaveAttribute("data-state", "saved");
      const c = await L.call(alice, "GET", `/api/repos/notes/lab/changes/${ch.id}`);
      expect((await L.call(alice, "GET", `/api/repos/notes/lab/revisions/${c.head.id}/file?path=notes.txt`)).content).toBe("unique unsaved owned draft");
      expect(L.errors).toEqual([]);
      succeeded = true;
    } finally {
      await alice.context().close();
      await L.close();
      if (succeeded) rmSync(L.dir, { recursive: true, force: true });
    }
  });
}

test("review regression: revoked access still clears the workspace and its draft from the page", async ({ browser }, info) => {
  test.setTimeout(90_000);
  const L = await lab(info);
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example");
    await seed(alice);
    await L.call(alice, "POST", "/api/repos/notes/lab", {});
    const bob = await L.open(browser, "bob@acme.example");
    const ch = await L.call(bob, "POST", "/api/repos/notes/lab/changes", { title: "Bob's private work" }) as ChangeJSON;
    await bob.goto(`${L.url}/repos/notes/lab/changes/${ch.id}`);
    await bob.route(`**/lab/changes/${ch.id}/saves`, (r) => r.abort("connectionreset"));
    await bob.getByLabel("New file path").fill("secret.txt");
    await bob.getByRole("button", { name: "Add file" }).click();
    await bob.getByLabel("Contents of secret.txt").fill("confidential unsent draft");
    await expect(saveState(bob)).toHaveAttribute("data-state", "retrying");
    // Alice removes Bob's grant: his page must not keep showing the change or his draft.
    const access = await L.call(alice, "GET", "/api/repos/notes/access") as { members: { userId: number; email?: string }[] };
    const bobId = access.members.find((m) => m.email === "bob@acme.example")!.userId;
    await L.call(alice, "DELETE", `/api/repos/notes/access/grants/${bobId}`);
    await expect(bob.getByLabel("Contents of secret.txt")).toHaveCount(0, { timeout: 20_000 });
    await expect(bob.locator("body")).not.toContainText("confidential unsent draft");
    await expect(bob.getByText("Not found").first()).toBeVisible();
    if (evidence) await bob.screenshot({ path: resolve(evidence, "lab-review-revoked-cleared.png"), fullPage: true });
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded) rmSync(L.dir, { recursive: true, force: true });
  }
});

// Elements whose box ends past the right edge of a viewport `width` CSS pixels wide, outside
// any element that scrolls or clips sideways: what makes the page itself scroll. Measured
// against the device width, not innerWidth: mobile emulation widens the layout viewport to
// fit overflowing content. Names the offenders for the failure message.
async function overflowing(page: Page, width: number) {
  return page.evaluate((width) => {
    const limit = width + 0.5;
    const clipped = (el: Element) => {
      for (let p = el.parentElement; p && p !== document.body; p = p.parentElement) {
        const x = getComputedStyle(p).overflowX;
        if (x === "auto" || x === "scroll" || x === "hidden" || x === "clip") return true;
      }
      return false;
    };
    const out: string[] = [];
    for (const el of Array.from(document.body.querySelectorAll("*"))) {
      const r = el.getBoundingClientRect();
      if (r.width && r.right > limit && !clipped(el)) out.push(`${el.tagName.toLowerCase()}.${(el as HTMLElement).className || ""} right=${Math.round(r.right)} "${(el.textContent || "").trim().slice(0, 60)}"`);
    }
    return out;
  }, width);
}

// The conflict resolver's long actions and labels wrap inside narrow phones, including with
// a wider text face. The "wider text" variant is a labelled stress (letter-spacing added
// in the test only), standing in for hosts whose default fonts are wider than ours.
test("lab conflict resolver fits 390 and 320 px phones, also with wider text", async ({ browser }, info) => {
  test.setTimeout(120_000);
  const L = await lab(info);
  let succeeded = false;
  try {
    const seed = await hostedRepo(L, browser, "notes");
    const alice = await L.open(browser, "alice@acme.example", { context: { ...phone } });
    await seed(alice);
    await L.call(alice, "POST", "/api/repos/notes/lab", {});
    const make = async (title: string, content: string) => {
      const ch = await L.call(alice, "POST", "/api/repos/notes/lab/changes", { title, baseIntegrationVersion: 1 }) as ChangeJSON;
      const s = await L.call(alice, "POST", `/api/repos/notes/lab/changes/${ch.id}/saves`, {
        expectedHead: ch.head!.id, idempotencyKey: `seed-${ch.id}`, message: title, operations: [{ op: "put", path: "web/client.json", mode: "file", content }],
      });
      return { ch, rev: s.revision.id.id as string };
    };
    const first = await make("Client: use API v2", FIXED_UI);
    const mine = await make("UI: search screen", SAMPLE_UI.replace('"screens": ["list", "editor"]', '"screens": ["list", "editor", "search"]'));
    await L.call(alice, "POST", "/api/repos/notes/lab/integrate", { revision: first.rev, idempotencyKey: "first" });
    await alice.goto(`${L.url}/repos/notes/lab/changes/${mine.ch.id}`);
    await alice.getByRole("button", { name: /^Integrate lrev_\w+ into development$/ }).click();
    const conflict = alice.getByRole("group", { name: "Integration conflict" });
    await conflict.getByRole("radio", { name: /Write the combined version/ }).check();
    await expect(conflict.getByLabel("Combined version of web/client.json")).toBeVisible();
    for (const wider of [false, true]) {
      if (wider) await alice.addStyleTag({ content: "body, button, input, select, textarea { letter-spacing: 0.06em !important; }" });
      for (const width of [390, 320]) {
        await alice.setViewportSize({ width, height: 844 });
        const label = `${width}px${wider ? " with wider text (stress)" : ""}`;
        const rebase = conflict.getByRole("button", { name: "Rebase onto development v2 with these choices" });
        await rebase.scrollIntoViewIfNeeded();
        expect(await overflowing(alice, width), `nothing sticks out past the right edge at ${label}`).toEqual([]);
        await noPageOverflow(alice);
        expect(await alice.evaluate(() => document.documentElement.scrollWidth), `page width at ${label}`).toBeLessThanOrEqual(width);
        // The long actions stay whole and fully on screen (wrapped, not clipped).
        const box = (await rebase.boundingBox())!;
        expect(box.x).toBeGreaterThanOrEqual(0);
        expect(box.x + box.width, `rebase button inside the viewport at ${label}`).toBeLessThanOrEqual(width + 0.5);
        if (evidence) await alice.screenshot({ path: resolve(evidence, `lab-conflict-${width}${wider ? "-wider" : ""}.png`), fullPage: true });
      }
    }
    expect(L.errors).toEqual([]);
    succeeded = true;
  } finally {
    await L.close();
    if (succeeded) rmSync(L.dir, { recursive: true, force: true });
  }
});
