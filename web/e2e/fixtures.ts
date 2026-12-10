import { test as base, expect, type Page } from "@playwright/test";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { closeSync, mkdirSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { allocatePort, handOver } from "./ports";

type PR = { id: number; title: string; headSha: string; githubNumber: number };
export type App = {
  url: string;
  github: string;
  head: string;
  git: (...args: string[]) => string;
  signIn: (page: Page, login?: string) => Promise<void>;
  api: (page: Page, method: string, path: string, data?: unknown) => Promise<unknown>;
  createPR: (page: Page) => Promise<PR>;
  setGitHubDown: (down: boolean) => Promise<void>;
};

function scope() {
  try {
    return base.info().testId;
  } catch {
    return "";
  }
}

export async function port() {
  return allocatePort({ scope: scope() });
}

function boundPort(args: string[], env: NodeJS.ProcessEnv) {
  const addr = args[args.indexOf("-addr") + 1] ?? "";
  const match = /:(\d+)$/.exec(args.includes("-addr") ? addr : (env.UNBOTTLE_ADDR ?? ""));
  return match ? Number(match[1]) : undefined;
}

export async function stop(child: ChildProcess) {
  if (!child.pid || child.exitCode !== null || child.signalCode !== null) return;
  await new Promise<void>((resolve) => {
    const timer = setTimeout(() => child.kill("SIGKILL"), 6_000);
    child.once("exit", () => { clearTimeout(timer); resolve(); });
    child.kill("SIGTERM");
  });
}

export function start(binary: string, args: string[], env: NodeJS.ProcessEnv, log: string) {
  const fd = openSync(log, "w");
  const bound = boundPort(args, env);
  const locks = bound === undefined ? [] : handOver(bound);
  const child = spawn(binary, args, { env, stdio: ["ignore", fd, fd, ...locks] });
  closeSync(fd);
  let failure: Error | undefined;
  child.on("error", (err) => { failure = err; });
  return {
    child,
    async ready(url: string) {
      const until = Date.now() + 15_000;
      while (Date.now() < until) {
        if (failure || child.exitCode !== null || child.signalCode !== null) {
          const taken = /listen tcp [^\s]*:(\d+): bind: address already in use/.exec(readFileSync(log, "utf8"));
          if (taken) throw new Error(`Port ${taken[1]} was taken by another program after this run reserved it; rerun the test.`);
          break;
        }
        try {
          if ((await fetch(url, { signal: AbortSignal.timeout(1_000) })).ok) return;
        } catch {}
        await new Promise((resolve) => setTimeout(resolve, 100));
      }
      throw new Error(`Test server did not become ready: ${url}\n${failure ?? ""}\n${readFileSync(log, "utf8")}`);
    },
  };
}

export const test = base.extend<{ app: App; serverEnv: Record<string, string> }>({
  serverEnv: [{}, { option: true }],
  app: async ({ serverEnv }, use, info) => {
    const web = resolve(dirname(fileURLToPath(import.meta.url)), "..");
    const bin = process.env.UNBOTTLE_E2E_BIN;
    if (!bin) throw new Error("Run this suite with the Playwright global setup");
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
    writeFileSync(resolve(source, "greeting.go"), 'package greeting\n\nfunc Message() string {\n\treturn "Hello"\n}\n');
    git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Initial fixture");
    git("checkout", "-qb", "feature/greeting");
    if (serverEnv.UNBOTTLE_LARGE_REVIEW === "1") {
      const fixtureDir = resolve(source, "src");
      mkdirSync(fixtureDir);
      for (let file = 0; file < 500; file += 1) {
        const name = `module-${String(file).padStart(3, "0")}.ts`;
        const lines = Array.from({ length: 600 }, (_, line) =>
          `export const value${line} = { group: ${file}, order: ${line}, description: "fixture-${file}-${line}" };`);
        writeFileSync(resolve(fixtureDir, name), lines.join("\n") + "\n");
      }
    } else {
      writeFileSync(resolve(source, "greeting.go"), 'package greeting\n\nfunc Message() string {\n\treturn "Hello from Unbottle"\n}\n');
      writeFileSync(resolve(source, "greeting_test.go"), 'package greeting\n\nimport "testing"\n\nfunc TestMessage(t *testing.T) {\n\tif Message() == "" { t.Fatal("empty greeting") }\n}\n');
    }
    git("add", "."); git("-c", "commit.gpgsign=false", "commit", "-qm", "Change greeting and add a test");
    const head = git("rev-parse", "HEAD");
    const github = `http://127.0.0.1:${await port()}`;
    const url = `http://127.0.0.1:${await port()}`;
    Object.assign(env, {
      GITHUB_TOKEN: "tok-author",
      UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`,
      UNBOTTLE_ADDR: url.slice("http://".length), UNBOTTLE_PUBLIC_URL: url,
      UNBOTTLE_DATA_DIR: resolve(dir, "data"), UNBOTTLE_STORAGE_DIR: resolve(dir, "media"),
      UNBOTTLE_WEB_DIR: resolve(web, "dist"),
    }, serverEnv);
    const children: ChildProcess[] = [];
    const launch = (name: string, args: string[], log: string) => {
      const server = start(resolve(bin, name), args, env, info.outputPath(log));
      children.push(server.child);
      return server;
    };
    let succeeded = false;
    try {
      const fake = launch("unbottle-fakegh", ["-addr", github.slice(7), "-head", head, "-git-dir", source, "-annotate", "greeting.go:4"], "github.log");
      await fake.ready(`${github}/api/v3/user`);
      const bootstrap = launch("unbottle-server", [], "bootstrap.log");
      await bootstrap.ready(`${url}/readyz`);
      const seed = await fetch(`${url}/api/repos`, {
        method: "POST", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: "project", source }),
      });
      if (!seed.ok) throw new Error(`Seed repository: ${seed.status} ${await seed.text()}`);
      await stop(bootstrap.child);
      execFileSync(resolve(bin, "unbottle-server"), ["adopt-repo", "--from", "local", "--repo", "project", "--to", "github",
        "--confirm-owner", "browser test fixture: synthetic repository"], { env, stdio: "ignore" });
      Object.assign(env, {
        UNBOTTLE_GITHUB_CLIENT_ID: "browser-fixture", UNBOTTLE_GITHUB_CLIENT_SECRET: "browser-fixture",
        UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
        UNBOTTLE_GITHUB_WEB_URL: github, UNBOTTLE_GITHUB_BOT_TOKEN: "tok-bot",
      });
      const server = launch("unbottle-server", [], "server.log");
      await server.ready(`${url}/readyz`);
      const browserErrors: string[] = [];
      const watched = new WeakSet<Page>();
      const app: App = {
        url, github, head, git,
        async signIn(page, login = "author") {
          if (!watched.has(page)) {
            watched.add(page);
            page.on("pageerror", (error) => browserErrors.push(error.message));
          }
          const response = await fetch(`${github}/_fake/login?as=${encodeURIComponent(login)}`, { method: "POST" });
          if (!response.ok) throw new Error("Could not choose the fake GitHub user");
          await page.goto(url);
          await page.getByRole("link", { name: "Sign in with GitHub" }).click();
          await expect(page.getByRole("heading", { name: "Inbox", exact: true })).toBeVisible();
          await expect(page.locator(".home-side")).toContainText(`Signed in as @${login}`);
        },
        async api(page, method, path, data) {
          const me = await (await page.request.get(`${url}/api/me`)).json();
          const response = await page.request.fetch(`${url}${path}`, {
            method, data, headers: { "X-CSRF-Token": me.csrf },
          });
          if (!response.ok()) throw new Error(`${method} ${path}: ${response.status()} ${await response.text()}`);
          return response.status() === 204 ? undefined : response.json();
        },
        async createPR(page) {
          const created = await app.api(page, "POST", "/api/prs", {
            repo: "project", title: "A clearer greeting", body: "Review the greeting and its test.",
            baseRef: "main", headRef: "feature/greeting", publish: true,
          }) as PR;
          let pr = created;
          await expect.poll(async () => {
            pr = await app.api(page, "GET", `/api/prs/${created.id}`) as PR;
            return pr.githubNumber;
          }).toBeGreaterThan(0);
          return pr;
        },
        async setGitHubDown(down) {
          const response = await fetch(`${github}/_fake/down?on=${down}`, { method: "POST" });
          if (!response.ok) throw new Error("Could not change the fake GitHub's availability");
        },
      };
      await use(app);
      if (info.status === info.expectedStatus) expect(browserErrors, "Unexpected browser exceptions").toEqual([]);
      succeeded = info.status === info.expectedStatus;
    } finally {
      for (const child of children.reverse()) await stop(child);
      if (succeeded) rmSync(dir, { recursive: true, force: true });
    }
  },
});

export { expect };

export async function openInspector(page: Page, name: "Media" | "Details" | "Conversation") {
  const tab = page.getByRole("tablist", { name: "Inspector" }).getByRole("tab", { name: new RegExp(`^${name}`) });
  if (!(await tab.isVisible()) || (await tab.getAttribute("aria-selected")) !== "true") {
    const phone = page.getByRole("navigation", { name: "Panels" });
    const bar = page.getByRole("group", { name: "Inspector" });
    await expect(tab.or(phone).or(bar).first()).toBeVisible();
    const triggers = (await phone.isVisible()) ? phone : bar;
    await ((await tab.isVisible()) ? tab : triggers.getByRole("button", { name: new RegExp(`^${name}`) })).click();
  }
  await expect(tab).toHaveAttribute("aria-selected", "true");
  return page.getByRole("tabpanel");
}

export async function refresh(page: Page) {
  await page.locator(".diff-scroll").evaluate((e) => e.scrollTo(0, 0));
  await page.getByRole("button", { name: "Refresh" }).click();
}
