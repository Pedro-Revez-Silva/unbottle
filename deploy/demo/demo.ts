import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { randomBytes } from "node:crypto";
import { closeSync, existsSync, mkdirSync, openSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as sleep } from "node:timers/promises";
import { allocatePort, handOver } from "../../web/e2e/ports";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const CLIENT = "client_demo";
const REPO = "atlas";

type Person = { id: string; email: string; name: string; role: string };
const people: Person[] = [
  { id: "user_alice", email: "alice@acme.example", name: "Alice Martin", role: "administrator of atlas" },
  { id: "user_bob", email: "bob@acme.example", name: "Bob Rivera", role: "writer; the CLI in env.sh acts as Bob" },
  { id: "user_carol", email: "carol@acme.example", name: "Carol Nguyen", role: "writer" },
  { id: "user_dave", email: "dave@acme.example", name: "Dave Okafor", role: "workspace member with no grant: sees only the published view" },
];

type Story = {
  url: string;
  workos: string;
  github: string;
  dir: string;
  cliDir: string;
  repoId: number;
  publicUrl: string;
  bobToken: string;
};

const OUTSIDE =
  "Outside that directory a first run creates web/node_modules (installed with Bun, with Vite's temporary files in web/node_modules/.vite-temp), and Go and Bun keep their usual caches.";

function missing(message: string): never {
  throw new Error(message);
}

function fail(message: string): never {
  console.error(`demo: ${message}`);
  process.exit(1);
}

function demoDir() {
  const chosen = process.env.UNBOTTLE_DEMO_DIR || join(process.env.XDG_CACHE_HOME || join(homedir(), ".cache"), "unbottle-demo");
  const dir = resolve(chosen);
  if (dir === "/" || dir === resolve(homedir()) || dir.split("/").filter(Boolean).length < 2) fail(`refusing to use ${dir} as the demo directory; set UNBOTTLE_DEMO_DIR to a directory of its own`);
  return dir;
}

function loopbackHost() {
  const host = process.env.UNBOTTLE_DEMO_HOST || "127.0.0.1";
  if (!/^127(\.\d{1,3}){3}$/.test(host)) fail(`the demo only listens on a loopback address (127.x.x.x); ${host} isn't one`);
  return host;
}

const shellQuote = (value: string) => `'${value.replace(/'/g, `'\\''`)}'`;

function claim(dir: string) {
  if (!existsSync(dirname(dir))) fail(`${dirname(dir)} doesn't exist; create it first, or set UNBOTTLE_DEMO_DIR to a directory whose parent exists`);
  try {
    mkdirSync(dir);
  } catch {
    fail(`${dir} already exists. A demo may be running there: stop it with Ctrl-C in its terminal, which removes the directory. If none is running, remove it with: rm -rf ${shellQuote(dir)}`);
  }
}

function run(cmd: string, args: string[], opts: { cwd?: string; env?: NodeJS.ProcessEnv } = {}) {
  try {
    return execFileSync(cmd, args, { cwd: opts.cwd, env: opts.env ?? process.env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
  } catch (err) {
    const e = err as { stdout?: string; stderr?: string };
    throw new Error(`${cmd} ${args.join(" ")} failed:\n${e.stdout ?? ""}${e.stderr ?? ""}`.trim());
  }
}

function build(dir: string) {
  const prebuilt = process.env.UNBOTTLE_DEMO_BIN ? resolve(process.env.UNBOTTLE_DEMO_BIN) : undefined;
  const bin = join(dir, "bin");
  const web = process.env.UNBOTTLE_DEMO_WEB ? resolve(process.env.UNBOTTLE_DEMO_WEB) : join(dir, "web");
  const env = { ...process.env, ...scratchEnv(dir) };
  const wanted: [string, string][] = [
    ["unbottle-server", "./server/cmd/unbottle"],
    ["unbottle-fakegh", "./server/cmd/unbottle-fakegh"],
    ["unbottle-fakeworkos", "./server/cmd/unbottle-fakeworkos"],
    ["unbottle", "./cli/cmd/unbottle"],
  ];
  const paths: Record<string, string> = {};
  for (const [name, pkg] of wanted) {
    if (prebuilt && existsSync(join(prebuilt, name))) {
      paths[name] = join(prebuilt, name);
      continue;
    }
    console.log(`building ${name}`);
    paths[name] = join(bin, name);
    run("go", ["build", "-o", paths[name], pkg], { cwd: root, env });
  }
  if (!process.env.UNBOTTLE_DEMO_WEB) {
    if (!existsSync(join(root, "web/node_modules"))) {
      console.log("installing the web app's dependencies into web/node_modules");
      run("bun", ["install", "--frozen-lockfile"], { cwd: join(root, "web"), env });
    }
    console.log("building the web app");
    run("bun", ["x", "vite", "build", "--outDir", web, "--emptyOutDir"], { cwd: join(root, "web"), env });
  }
  return { paths, web };
}

function scratchEnv(dir: string) {
  const tmp = join(dir, "tmp");
  mkdirSync(tmp, { recursive: true });
  return { TMPDIR: tmp, NODE_COMPILE_CACHE: join(tmp, "node-compile-cache") };
}

function lastLines(file: string) {
  try {
    return readFileSync(file, "utf8").trim().split("\n").slice(-5).join("\n");
  } catch {
    return "";
  }
}

async function ready(url: string, log: string, stopping: () => boolean) {
  const until = Date.now() + 30_000;
  while (Date.now() < until) {
    if (stopping()) throw new Error("the demo is stopping");
    try {
      if ((await fetch(url, { signal: AbortSignal.timeout(1_000) })).ok) return;
    } catch {
      await sleep(150);
    }
  }
  throw new Error(`${url} did not answer; see ${log}`);
}

class Session {
  private cookies = new Map<string, string>();
  constructor(private base: string) {}

  private keep(res: Response) {
    for (const line of res.headers.getSetCookie()) {
      const [pair] = line.split(";");
      const at = pair.indexOf("=");
      this.cookies.set(pair.slice(0, at).trim(), pair.slice(at + 1).trim());
    }
  }

  private header() {
    return [...this.cookies].map(([k, v]) => `${k}=${v}`).join("; ");
  }

  async signIn(workos: string, person: Person) {
    const login = await fetch(`${this.base}/auth/login?return_to=%2F`, { redirect: "manual" });
    this.keep(login);
    const authorize = new URL(login.headers.get("location") ?? missing("sign-in did not redirect to the identity provider"));
    const picked = await fetch(`${workos}/_fake/authorize`, {
      method: "POST",
      redirect: "manual",
      body: new URLSearchParams({ url: authorize.pathname + authorize.search, user: person.id }),
    });
    const callback = picked.headers.get("location") ?? missing(`the fake identity provider refused ${person.email}: ${await picked.text()}`);
    const back = await fetch(callback, { redirect: "manual", headers: { cookie: this.header() } });
    this.keep(back);
    const me = await this.call<{ auth?: boolean }>("GET", "/api/me");
    if (me.auth !== true) missing(`${person.email} did not end up signed in`);
  }

  async call<T = Record<string, unknown>>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { cookie: this.header() };
    if (method !== "GET") {
      const me = (await (await fetch(`${this.base}/api/me`, { headers })).json()) as { csrf: string };
      headers["X-CSRF-Token"] = me.csrf;
      headers["Content-Type"] = "application/json";
    }
    const res = await fetch(`${this.base}${path}`, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${text}`);
    return (text ? JSON.parse(text) : {}) as T;
  }

  async token(name: string) {
    return (await this.call<{ token: string }>("POST", "/api/tokens", { name })).token;
  }
}

const files: Record<string, string> = {
  "README.md": "# Atlas\n\nCoastal survey data and the code that draws the charts.\n",
  "src/tides.ts": "export type Tide = { port: string; high: number; low: number };\n\nexport function range(t: Tide) {\n  return t.high - t.low;\n}\n",
  "src/rivers.ts": "export const rivers = [\"Avon\", \"Tamar\", \"Fal\"];\n\nexport function longest(lengths: Record<string, number>) {\n  return Object.entries(lengths).sort((a, b) => b[1] - a[1])[0]?.[0];\n}\n",
  "src/harbours.ts": "export const harbours = [\"Falmouth\", \"Fowey\"];\n",
  "src/lighthouses.ts": "export const lighthouses = [\"Lizard\", \"Eddystone\"];\n",
  "src/coast.ts": "export const coastline = { name: \"South West\", km: 1014 };\n",
  "data/soundings.csv": "point,depth_m\nA1,12\nA2,9\n",
  "docs/survey.md": "# Survey\n\nHow the coastal survey is run.\n",
};

const agentWork: { owner: "bob" | "carol"; title: string; description: string; path: string; content: string; review?: boolean }[] = [
  { owner: "bob", title: "Give tide ranges in metres", description: "Tide ranges were unitless; label them in metres.", path: "src/tides.ts", content: "export type Tide = { port: string; high: number; low: number };\n\nexport function range(t: Tide) {\n  return `${(t.high - t.low).toFixed(2)} m`;\n}\n" },
  { owner: "carol", title: "Add spring tides to the tide model", description: "Spring tides need their own field.", path: "src/tides.ts", content: "export type Tide = { port: string; high: number; low: number; spring?: boolean };\n\nexport function range(t: Tide) {\n  return t.high - t.low;\n}\n" },
  {
    owner: "carol",
    title: "Measure every river in kilometres",
    description:
      "Rivers had names but no lengths, so the chart couldn't size them.\n\nThis adds the length of each river in kilometres and makes `longest` read them from one table instead of taking them as an argument. Reviewers: the numbers come from the 2025 survey sheets; the Fal is the one to check.",
    path: "src/rivers.ts",
    content: "export const lengths: Record<string, number> = {\n  Avon: 75,\n  Tamar: 98,\n  Fal: 30,\n};\n\nexport const rivers = Object.keys(lengths);\n\nexport function longest() {\n  return Object.entries(lengths).sort((a, b) => b[1] - a[1])[0]?.[0];\n}\n",
    review: true,
  },
  { owner: "bob", title: "List the harbours of the north coast", description: "Padstow and Newquay were missing.", path: "src/harbours.ts", content: "export const harbours = [\"Falmouth\", \"Fowey\", \"Padstow\", \"Newquay\"];\n" },
  { owner: "carol", title: "Add the Wolf Rock lighthouse", description: "", path: "src/lighthouses.ts", content: "export const lighthouses = [\"Lizard\", \"Eddystone\", \"Wolf Rock\"];\n" },
  { owner: "bob", title: "Record the coastline length source", description: "Cite where 1014 km comes from.", path: "src/coast.ts", content: "export const coastline = { name: \"South West\", km: 1014, source: \"Ordnance Survey\" };\n" },
  { owner: "carol", title: "Add soundings for bay B", description: "", path: "data/soundings.csv", content: "point,depth_m\nA1,12\nA2,9\nB1,7\nB2,5\n" },
  { owner: "bob", title: "Describe how soundings are taken", description: "", path: "docs/soundings.md", content: "# Soundings\n\nDepths are taken at low water with a weighted line.\n" },
  { owner: "carol", title: "Add a glossary of survey terms", description: "", path: "docs/glossary.md", content: "# Glossary\n\n- **Sounding**: a measured depth.\n- **Datum**: the level depths are measured from.\n" },
  { owner: "bob", title: "Add the chart scale helper", description: "", path: "src/scale.ts", content: "export function scale(km: number, ratio: number) {\n  return (km * 100000) / ratio;\n}\n" },
  { owner: "carol", title: "Add island names", description: "", path: "src/islands.ts", content: "export const islands = [\"St Michael's Mount\", \"Looe Island\"];\n" },
  { owner: "bob", title: "Explain the survey schedule", description: "", path: "docs/schedule.md", content: "# Schedule\n\nThe survey runs from April to September.\n" },
];

async function seed(state: Story, cliBinary: string, dir: string) {
  const url = state.url;
  const sessions: Record<string, Session> = {};
  for (const p of people) {
    sessions[p.id] = new Session(url);
    await sessions[p.id].signIn(state.workos, p);
  }
  const alice = sessions.user_alice;
  const tokens = {
    alice: await alice.token("demo-alice"),
    bob: await sessions.user_bob.token("demo-bob"),
    carol: await sessions.user_carol.token("demo-carol"),
  };
  const home = join(dir, "home");
  mkdirSync(home, { recursive: true });
  const cliEnv = (token: string): NodeJS.ProcessEnv => ({
    ...scratchEnv(dir),
    PATH: process.env.PATH,
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    UNBOTTLE_URL: url,
    UNBOTTLE_TOKEN: token,
    GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_CONFIG_NOSYSTEM: "1",
    GIT_TERMINAL_PROMPT: "0",
  });
  const cli = (who: keyof typeof tokens, ...args: string[]) => run(cliBinary, args, { env: cliEnv(tokens[who]), cwd: dir });
  const cliJSON = <T>(who: keyof typeof tokens, ...args: string[]) => JSON.parse(cli(who, ...args, "-json")) as T;

  cli("alice", "repo", "create", REPO);
  await alice.call("PATCH", `/api/repos/${REPO}`, { description: "Coastal survey data and charts" });
  const access = await alice.call<{ members: { userId: number; email?: string }[] }>("GET", `/api/repos/${REPO}/access`);
  for (const email of ["bob@acme.example", "carol@acme.example"]) {
    const member = access.members.find((m) => m.email === email) ?? missing(`${email} is not listed as a workspace member`);
    await alice.call("PUT", `/api/repos/${REPO}/access/grants/${member.userId}`, { permission: "write" });
  }
  const detail = await alice.call<{ id: number; clone: { http: string } }>("GET", `/api/repos/${REPO}`);

  const work = join(dir, "work", REPO);
  mkdirSync(work, { recursive: true });
  const gitEnv = {
    ...cliEnv(tokens.alice),
    GIT_AUTHOR_NAME: "Alice Martin",
    GIT_AUTHOR_EMAIL: "alice@acme.example",
    GIT_COMMITTER_NAME: "Alice Martin",
    GIT_COMMITTER_EMAIL: "alice@acme.example",
    DEMO_TOKEN: tokens.alice,
  };
  const git = (...args: string[]) =>
    run("git", ["-C", work, "-c", "commit.gpgsign=false", "-c", "credential.helper=", "-c", 'credential.helper=!f() { echo username=unbottle; echo "password=$DEMO_TOKEN"; }; f', ...args], { env: gitEnv });
  git("init", "-q", "-b", "main");
  for (const [path, content] of Object.entries(files)) {
    mkdirSync(dirname(join(work, path)), { recursive: true });
    writeFileSync(join(work, path), content);
  }
  git("add", "-A");
  git("commit", "-qm", "Start the coastal atlas");
  git("remote", "add", "unbottle", detail.clone.http);
  git("push", "-q", "unbottle", "main");
  git("checkout", "-q", "-b", "field-notes");
  mkdirSync(join(work, "notes"), { recursive: true });
  writeFileSync(join(work, "notes/unchecked.md"), "# Field notes\n\nUnchecked readings from the last trip; not for publication.\n");
  git("add", "-A");
  git("commit", "-qm", "Keep unchecked field notes");
  git("push", "-q", "unbottle", "field-notes");
  await alice.call("POST", `/api/repos/${REPO}/protections`, { pattern: "main", requirePullRequest: false, requiredChecks: ["tests"] });

  const changeDir = (name: string) => join(dir, "agents", name);
  const landed = cliJSON<{ id: string }>("bob", "change", "create", REPO, "-title", "Add the survey contacts", "-description", "Who to call about each stretch of coast.");
  cli("bob", "change", "checkout", REPO, landed.id, changeDir("landed"), "README.md");
  mkdirSync(join(changeDir("landed"), "docs"), { recursive: true });
  writeFileSync(join(changeDir("landed"), "docs/contacts.md"), "# Contacts\n\n- North coast: Bob Rivera\n- South coast: Carol Nguyen\n");
  cli("bob", "change", "save", changeDir("landed"), "-m", "Contacts");
  cli("bob", "check", "report", "-dir", changeDir("landed"), "-name", "tests", "-status", "passed", "-summary", "9 tests passed", "-agent", "test-runner");
  cli("bob", "change", "land", changeDir("landed"));

  await alice.call("PUT", `/api/repos/${REPO}/access/visibility`, { visibility: "public", confirm: REPO });
  const refs = await alice.call<{ branches: { name: string; publication: { revision: { id: string } } | null }[] }>("GET", `/api/repos/${REPO}/refs`);
  if (!refs.branches.find((b) => b.name === "main")?.publication) missing("main was not published when atlas was made public");

  let reviewed = "";
  for (const [i, w] of agentWork.entries()) {
    const c = cliJSON<{ id: string }>(w.owner, "change", "create", REPO, "-title", w.title, ...(w.description ? ["-description", w.description] : []));
    const d = changeDir(`agent-${String(i + 1).padStart(2, "0")}`);
    cli(w.owner, "change", "checkout", REPO, c.id, d, w.path in files ? w.path : "README.md");
    mkdirSync(dirname(join(d, w.path)), { recursive: true });
    writeFileSync(join(d, w.path), w.content);
    cli(w.owner, "change", "save", d, "-m", w.title);
    if (w.review) reviewed = c.id;
  }

  const carolApi = async <T>(method: string, path: string, body?: unknown) => {
    const res = await fetch(`${url}${path}`, { method, headers: { Authorization: `Bearer ${tokens.carol}`, "Content-Type": "application/json" }, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${text}`);
    return JSON.parse(text) as T;
  };
  const before = await carolApi<{ head: string }>("GET", `/api/repos/${REPO}/changes/${reviewed}`);
  const asked = await carolApi<{ change: { review: { revision: { id: string } } } }>("POST", `/api/repos/${REPO}/changes/${reviewed}/review`, { expectedHead: before.head });
  const revision = asked.change.review.revision.id;
  cli("carol", "check", "report", "-repo", REPO, "-commit", revision, "-name", "tests", "-status", "passed", "-summary", "18 tests passed", "-agent", "test-runner");
  const findings = join(dir, "lint-findings.json");
  writeFileSync(findings, JSON.stringify([{ path: "src/rivers.ts", startLine: 4, level: "failure", title: "Unchecked length", message: "The Fal is 30 km on this sheet and 18 km on the 2024 chart; confirm which survey is right before this lands." }]));
  cli("carol", "check", "report", "-repo", REPO, "-commit", revision, "-name", "survey-lint", "-status", "failed", "-summary", "1 finding in src/rivers.ts", "-agent", "survey-linter", "-annotations", findings);

  const secrets = join(dir, "secrets");
  mkdirSync(join(secrets, "config"), { recursive: true });
  writeFileSync(join(secrets, "config/.env"), "CHART_TILES_KEY=demo-not-a-real-key-7f3a\n");
  cli("alice", "secrets", "push", REPO, "-dir", secrets, "config/.env");
  rmSync(secrets, { recursive: true, force: true });

  state.repoId = detail.id;
  state.publicUrl = `${url}/public/repos/${detail.id}`;
  state.bobToken = tokens.bob;
}

function writeEnvFile(state: Story) {
  const work = join(state.dir, "tour");
  mkdirSync(work, { recursive: true });
  const values: [string, string][] = [
    ["UNBOTTLE_URL", state.url],
    ["UNBOTTLE_TOKEN", state.bobToken],
    ["DEMO_WORK", work],
    ["DEMO_PUBLIC_PAGE", state.publicUrl],
    ["DEMO_PUBLIC_GIT", `${state.url}/public/git/${state.repoId}.git`],
    ["DEMO_REPO_ID", String(state.repoId)],
    ["DEMO_IDENTITY_URL", state.workos],
    ["DEMO_GITHUB_URL", state.github],
  ];
  const file = join(state.dir, "env.sh");
  writeFileSync(`${file}.tmp`, [...values.map(([name, value]) => `export ${name}=${shellQuote(value)}`), `export PATH=${shellQuote(state.cliDir)}:"$PATH"`, ""].join("\n"), { mode: 0o600 });
  renameSync(`${file}.tmp`, file);
  return file;
}

function summary(state: Story, envFile: string) {
  const width = Math.max(...people.map((p) => p.email.length));
  console.log(
    [
      "",
      `Unbottle demo is running at ${state.url} (loopback only)`,
      "",
      "Sign-in uses a fake identity provider made for this demo: choose Sign in, then click one of these people.",
      ...people.map((p) => `  ${p.email.padEnd(width)}  ${p.name}, ${p.role}`),
      "",
      `Public page, no sign-in needed: ${state.publicUrl}`,
      `In a second terminal, load the CLI as Bob with: . ${shellQuote(envFile)}`,
      `The tour:                      ${join(root, "docs/tour.md")}`,
      `Data and logs:                 ${state.dir}`,
      "",
      "This stays in the foreground. Press Ctrl-C here to stop the demo and remove its directory.",
      "",
    ].join("\n"),
  );
}

async function stop(children: ChildProcess[]) {
  await Promise.all(
    children.map(
      (child) =>
        new Promise<void>((done) => {
          if (child.pid === undefined || child.exitCode !== null || child.signalCode !== null) return done();
          const force = setTimeout(() => child.kill("SIGKILL"), 6_000);
          child.once("exit", () => {
            clearTimeout(force);
            done();
          });
          child.kill("SIGTERM");
        }),
    ),
  );
}

async function up() {
  const dir = demoDir();
  const host = loopbackHost();
  claim(dir);
  console.log(`The demo keeps everything it writes in ${dir}. ${OUTSIDE}`);
  const children: ChildProcess[] = [];
  let stopping = false;
  let finished = () => {};
  const done = new Promise<void>((resolve) => (finished = resolve));
  const shutDown = async (code: number, message?: string) => {
    if (stopping) return;
    stopping = true;
    if (message) console.error(`demo: ${message}`);
    await stop(children);
    rmSync(dir, { recursive: true, force: true });
    console.log(`Stopped the demo and removed ${dir}.`);
    finished();
    process.exit(code);
  };
  for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"] as const) process.on(signal, () => void shutDown(0));

  const logs = join(dir, "logs");
  try {
    mkdirSync(logs);
    const { paths, web } = build(dir);
    const scope = `demo-${process.pid}`;
    const [ghPort, workosPort, appPort] = [await allocatePort({ scope }), await allocatePort({ scope }), await allocatePort({ scope })];
    const github = `http://${host}:${ghPort}`;
    const workos = `http://${host}:${workosPort}`;
    const url = `http://${host}:${appPort}`;
    const env: NodeJS.ProcessEnv = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(UNBOTTLE_|GITHUB_|GH_|GIT_)/.test(key)));
    Object.assign(env, {
      ...scratchEnv(dir),
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_NOSYSTEM: "1",
      GIT_TERMINAL_PROMPT: "0",
      UNBOTTLE_ADDR: `${host}:${appPort}`,
      UNBOTTLE_PUBLIC_URL: url,
      UNBOTTLE_DATA_DIR: join(dir, "data"),
      UNBOTTLE_WEB_DIR: web,
      UNBOTTLE_AUTH_MODE: "workos",
      UNBOTTLE_WORKOS_API_KEY: "sk_test_demo",
      UNBOTTLE_WORKOS_CLIENT_ID: CLIENT,
      UNBOTTLE_WORKOS_BASE_URL: workos,
      UNBOTTLE_WORKOS_TENANTS: "acme=org_acme01",
      UNBOTTLE_SECRET: randomBytes(32).toString("hex"),
      UNBOTTLE_GITHUB_API_URL: `${github}/api/v3`,
      UNBOTTLE_GITHUB_WEB_URL: github,
      GITHUB_TOKEN: "tok-demo",
      UNBOTTLE_CHANGES: "on",
      UNBOTTLE_REPO_VISIBILITY: "on",
      UNBOTTLE_PUBLIC_REPOS: "on",
      UNBOTTLE_SECRET_FILES: "on",
      UNBOTTLE_CONTINUOUS_POC: "on",
    });
    const launch = (binary: string, args: string[], log: string, port: number) => {
      if (stopping) throw new Error("the demo is stopping");
      const fd = openSync(join(logs, log), "a");
      const child = spawn(binary, args, { env, stdio: ["ignore", fd, fd, ...handOver(port)], detached: true });
      closeSync(fd);
      children.push(child);
      child.once("error", (err) => void shutDown(1, `${binary} could not start: ${err.message}`));
      child.once("exit", (code, signal) => void shutDown(1, `${binary} stopped (${signal ?? `exit ${code}`}):\n${lastLines(join(logs, log))}\n(full log: ${join(logs, log)}, removed with the demo's directory)`));
    };
    launch(paths["unbottle-fakegh"], ["-addr", `${host}:${ghPort}`], "github.log", ghPort);
    await ready(`${github}/api/v3/user`, join(logs, "github.log"), () => stopping);
    launch(paths["unbottle-fakeworkos"], ["-addr", `${host}:${workosPort}`, "-client", CLIENT, ...people.flatMap((p) => ["-member", `${p.id}=${p.email}:org_acme01:member:${p.name}`])], "workos.log", workosPort);
    await ready(`${workos}/sso/jwks/${CLIENT}`, join(logs, "workos.log"), () => stopping);
    launch(paths["unbottle-server"], [], "server.log", appPort);
    await ready(`${url}/readyz`, join(logs, "server.log"), () => stopping);
    console.log("seeding the story");
    const state: Story = { url, workos, github, dir, cliDir: dirname(paths.unbottle), repoId: 0, publicUrl: "", bobToken: "" };
    await seed(state, paths.unbottle, dir);
    if (stopping) return done;
    summary(state, writeEnvFile(state));
  } catch (err) {
    await shutDown(1, `the demo did not come up: ${err instanceof Error ? err.message : String(err)}`);
  }
  return done;
}

if (process.argv[2] === "up") await up();
else fail("usage: deploy/demo/demo.sh up");
