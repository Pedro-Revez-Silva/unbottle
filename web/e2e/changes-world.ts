import { expect, type Browser, type BrowserContextOptions, type Page, type TestInfo } from "@playwright/test";
import { execFileSync, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { port, start, stop } from "./fixtures";

export type Change = { id: string; head: string; base: string; state: string; landedCommit?: string; status?: { blockers: string[]; landable: boolean; conflicts: string[] } };
export type Agent = { token: string; call: <T = Change>(method: string, path: string, body?: unknown) => Promise<T>; raw: (method: string, path: string, body?: unknown) => Promise<{ status: number; body: any }> };

export async function server(info: TestInfo, { changes = true } = {}) {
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
export type Server = Awaited<ReturnType<typeof server>>;

export type World = { S: Server; alice: Page; bob: Page; dave: Page; erin: Page; a: Agent; b: Agent; base: string; push: (files: Record<string, string>, message: string, branch?: string) => string };

export async function world(S: Server, browser: Browser, context: BrowserContextOptions = {}): Promise<World> {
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

export const CH = "/api/repos/atlas/changes";
let keys = 0;

export async function create(ag: Agent, title: string, extra: Record<string, unknown> = {}) {
  return ag.call<Change>("POST", CH, { title, ...extra });
}
export async function save(ag: Agent, c: Change, ops: Record<string, unknown>[]) {
  const r = await ag.call<{ change: Change }>("POST", `${CH}/${c.id}/saves`, { expectedHead: c.head, idempotencyKey: `k${++keys}-${randomBytes(4).toString("hex")}`, operations: ops });
  return r.change;
}
export const put = (path: string, content: string) => ({ op: "put", path, content });
export const del = (path: string) => ({ op: "delete", path });
export async function land(ag: Agent, c: Change) {
  return ag.call<{ change: Change; commit: string }>("POST", `${CH}/${c.id}/land`, { expectedHead: c.head });
}
