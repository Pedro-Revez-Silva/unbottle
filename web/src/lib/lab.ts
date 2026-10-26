// Continuous Lab (experimental): a separate content history attached to a repository hosted
// by Unbottle. It never reads or writes the repository's Git branches. Types follow the
// server's lab API contract v1; the server enforces every permission and privacy rule, and
// these only decide which controls to show.
import { ApiError, req } from "./api";

export type LabRevisionId = { backend: "lab"; id: string };
export type Person = { id: number; name: string };
export type Channel = { name: string; version: number; revision: LabRevisionId; updatedAt: string };
export type PolicyRef = { version: number; hash: string };

export type Capability = {
  enabled: boolean;
  apiVersion: number;
  backend?: "lab";
  limits?: {
    maxFiles: number;
    maxFileBytes: number;
    maxTotalBytes: number;
    maxOperations: number;
    maxPathBytes: number;
    maxSegmentBytes: number;
    maxRules: number;
    maxRequestBytes: number;
    maxCandidateInputs: number;
  };
  ruleKinds?: string[];
  exports?: string[];
  workflows?: Workflow[];
};
// Fixed when a lab is created: "integration" (shared development head, the default) or
// "checkpoints" (candidates composed from selected shared revisions, the first POC flow).
export type Workflow = "integration" | "checkpoints";

// A revision's or change's base: the release channel (v1) or a development integration
// version (v2). Exactly one of the versions is present, matching kind.
export type Base = { kind?: "channel" | "integration"; channelVersion?: number; integrationVersion?: number; revision: LabRevisionId };
export type IntegrationHead = { version: number; revision: LabRevisionId; updatedAt: string };
export type IntegrationEntry = {
  version: number;
  revision: LabRevisionId;
  source: { change: string; revision: LabRevisionId } | null;
  author: Person | null;
  integratedBy: Person | null;
  at: string;
};
export type IntegrationConflict = {
  integrationVersion: number;
  base: LabRevisionId;
  current: LabRevisionId;
  proposed: LabRevisionId;
  conflicts: Conflict[];
  unresolved?: string[];
};
export type Resolution = { path: string; choice: "current" | "proposed" | "custom" | "delete"; content?: string; contentBase64?: string; mode?: FileMode };

export type Lab = {
  repo: string;
  createdAt: string;
  createdBy: Person;
  channel: Channel;
  policy: { version: number; hash: string; ruleCount: number };
  latestRelease: Release | null;
  permission: "read" | "write" | "admin";
  // v2: the shared development head (absent on a v1 server).
  integration?: IntegrationHead;
  workflow?: Workflow;
};

// Which workflow a lab follows (servers before v2.1 don't say: development if they have it).
export function workflowOf(lab: Lab): Workflow {
  return lab.workflow ?? (lab.integration ? "integration" : "checkpoints");
}

export type RevisionSummary = {
  id: LabRevisionId;
  kind: "channel" | "workspace" | "save" | "adopt" | "candidate" | "integration" | "rebase";
  change: string | null;
  base: Base | null;
  manifestHash: string;
  fileCount: number;
  totalBytes: number;
  message: string;
  createdBy: Person;
  createdAt: string;
  shared: boolean;
  sharedAt: string | null;
};
export type Revision = RevisionSummary & {
  parents: LabRevisionId[];
  dependencies: { change: string; revision: LabRevisionId }[];
};

export type Share = { revision: LabRevisionId; sharedAt: string; title: string; description: string };
export type Change = {
  id: string;
  owner: Person;
  isOwner: boolean;
  title: string;
  description: string;
  createdAt: string;
  base: Base;
  // Owner view only: the private workspace head.
  head?: LabRevisionId;
  headSavedAt?: string;
  revisions: RevisionSummary[];
  shared: Share[];
  dependencies?: { change: string; revision: LabRevisionId }[];
};

export type FileMode = "file" | "executable";
export type ManifestEntry = { path: string; mode: FileMode; size: number; sha256: string };
export type Manifest = { revision: LabRevisionId; manifestHash: string; entries: ManifestEntry[] };
export type LabFile = { revision: LabRevisionId; path: string; mode: FileMode; size: number; sha256: string; encoding: "utf8" | "base64"; content: string };
export type DiffFile = { path: string; status: "added" | "modified" | "deleted" | "mode_changed"; oldSha256?: string; newSha256?: string; oldMode?: FileMode; newMode?: FileMode };
export type LabDiff = { from: LabRevisionId; to: LabRevisionId; files: DiffFile[] };

export type Operation =
  | { op: "put"; path: string; mode: FileMode; content: string }
  | { op: "put"; path: string; mode: FileMode; contentBase64: string }
  | { op: "delete"; path: string };
export type SaveResult = { revision: Revision; change: Change; replayed: boolean };

export type JsonSide = { path: string; pointer: string };
export type Rule =
  | { id: string; kind: "required_path"; path: string }
  | { id: string; kind: "json_valid"; path: string }
  | { id: string; kind: "json_pointer_equal"; left: JsonSide; right: JsonSide }
  | { id: string; kind: "blob_hash"; path: string; sha256: string };
export type Policy = { version: number; hash: string; rules: Rule[]; updatedAt?: string; updatedBy?: Person };

export type RuleResult = { rule: string; kind: Rule["kind"]; status: "passed" | "failed" | "error"; message: string };
export type Validation = {
  id: string;
  candidate: string;
  manifestHash: string;
  policy: PolicyRef;
  status: "passed" | "failed" | "error";
  results: RuleResult[];
  receipt: string;
  startedAt: string;
  completedAt: string;
  runBy: Person;
  scope: string;
};
export type Candidate = {
  id: string;
  revision: LabRevisionId;
  base: { channelVersion: number; revision: LabRevisionId };
  inputs: { change: string; revision: LabRevisionId; title: string }[];
  // v2: a frozen development integration snapshot (then inputs is empty).
  integration?: { version: number; revision: LabRevisionId } | null;
  manifestHash: string;
  policy: PolicyRef;
  status: "pending" | "passed" | "failed" | "promoted";
  latestValidation: Validation | null;
  release: string | null;
  createdBy: Person;
  createdAt: string;
};
export type Release = {
  id: string;
  number: number;
  candidate: string;
  revision: LabRevisionId;
  channel: { name: string; version: number };
  manifestHash: string;
  validation: string;
  policy: PolicyRef;
  artifact: { format: string; sha256: string; size: number };
  previousRelease: string | null;
  promotedBy: Person;
  promotedAt: string;
};
export type ChannelHistory = { channel: Channel; history: { version: number; revision: LabRevisionId; release: string | null; at: string }[] };
export type Conflict = { path: string; kind: "both_modified" | "modify_delete" | "delete_modify" | "add_add" | "path_collision"; inputs?: string[] };

const enc = encodeURIComponent;
const lab = (repo: string, rest = "") => `/api/repos/${enc(repo)}/lab${rest}`;
const rev = (repo: string, id: string, rest = "") => lab(repo, `/revisions/${enc(id)}${rest}`);
const qs = (params: Record<string, string | undefined>) => {
  const s = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== undefined) s.set(k, v);
  const str = s.toString();
  return str ? `?${str}` : "";
};

export const labApi = {
  capability: () => req<Capability>("GET", "/api/continuous"),
  lab: (repo: string) => req<Lab>("GET", lab(repo)),
  createLab: (repo: string, workflow?: Workflow) => req<Lab>("POST", lab(repo), workflow ? { workflow } : {}),
  channel: (repo: string) => req<ChannelHistory>("GET", lab(repo, "/channel")),
  changes: (repo: string) => req<{ changes: Change[] }>("GET", lab(repo, "/changes")),
  change: (repo: string, id: string) => req<Change>("GET", lab(repo, `/changes/${enc(id)}`)),
  createChange: (repo: string, body: { title: string; description: string; baseChannelVersion?: number; baseIntegrationVersion?: number }) =>
    req<Change>("POST", lab(repo, "/changes"), body),
  integration: (repo: string, before?: number) =>
    req<{ integration: IntegrationHead; history: IntegrationEntry[] }>("GET", lab(repo, `/integration${qs({ before: before === undefined ? undefined : String(before) })}`)),
  integrate: (repo: string, body: { revision: string; idempotencyKey: string }) =>
    req<{ integration: IntegrationHead; entry: IntegrationEntry; sharedNow: boolean; replayed: boolean }>("POST", lab(repo, "/integrate"), body),
  rebase: (repo: string, change: string, body: { expectedHead: string; targetIntegrationVersion: number; idempotencyKey: string; resolutions: Resolution[] }) =>
    req<SaveResult>("POST", lab(repo, `/changes/${enc(change)}/rebase`), body),
  save: (repo: string, change: string, body: { expectedHead: string; idempotencyKey: string; message: string; operations: Operation[] }) =>
    req<SaveResult>("POST", lab(repo, `/changes/${enc(change)}/saves`), body),
  share: (repo: string, change: string, revision: string) => req<Share>("POST", lab(repo, `/changes/${enc(change)}/shares`), { revision }),
  adopt: (repo: string, change: string, body: { revision: string; expectedHead: string; idempotencyKey: string }) =>
    req<SaveResult>("POST", lab(repo, `/changes/${enc(change)}/adopt`), body),
  revision: (repo: string, id: string) => req<Revision>("GET", rev(repo, id)),
  manifest: (repo: string, id: string) => req<Manifest>("GET", rev(repo, id, "/manifest")),
  file: (repo: string, id: string, path: string) => req<LabFile>("GET", rev(repo, id, `/file${qs({ path })}`)),
  rawUrl: (repo: string, id: string, path: string) => rev(repo, id, `/raw${qs({ path })}`),
  diff: (repo: string, id: string, from?: string) => req<LabDiff>("GET", rev(repo, id, `/diff${qs({ from })}`)),
  policy: (repo: string, version?: number) => req<Policy>("GET", lab(repo, `/policy${qs({ version: version === undefined ? undefined : String(version) })}`)),
  setPolicy: (repo: string, expectedVersion: number, rules: Rule[]) => req<Policy>("PUT", lab(repo, "/policy"), { expectedVersion, rules }),
  candidates: (repo: string) => req<{ candidates: Candidate[] } | Candidate[]>("GET", lab(repo, "/candidates")).then(list("candidates")),
  candidate: (repo: string, id: string) => req<Candidate>("GET", lab(repo, `/candidates/${enc(id)}`)),
  createCandidate: (repo: string, body: { baseChannelVersion: number; inputs?: string[]; integrationVersion?: number; idempotencyKey: string }) =>
    req<Candidate>("POST", lab(repo, "/candidates"), body),
  validate: (repo: string, id: string) => req<Validation>("POST", lab(repo, `/candidates/${enc(id)}/validate`), {}),
  validations: (repo: string, id: string) =>
    req<{ validations: Validation[] } | Validation[]>("GET", lab(repo, `/candidates/${enc(id)}/validations`)).then(list("validations")),
  promote: (repo: string, id: string, expectedChannelVersion: number) => req<Release>("POST", lab(repo, `/candidates/${enc(id)}/promote`), { expectedChannelVersion }),
  releases: (repo: string) => req<{ releases: Release[] } | Release[]>("GET", lab(repo, "/releases")).then(list("releases")),
  artifactUrl: (repo: string, id: string) => lab(repo, `/releases/${enc(id)}/artifact`),
  bundleUrl: (repo: string, id: string) => lab(repo, `/releases/${enc(id)}/git-bundle`),
};

// The contract lists collections as {"<name>": [...]}; tolerate a bare array too.
function list<K extends string>(key: K) {
  return <T,>(v: Record<K, T[]> | T[]): T[] => (Array.isArray(v) ? v : (v[key] ?? []));
}

// Human label for a base: "development v3" or "release main v1".
export function baseLabel(b: Base | null | undefined, channel = "main") {
  if (!b) return "nothing";
  if (b.kind === "integration" || (b.integrationVersion !== undefined && b.channelVersion === undefined)) return `development v${b.integrationVersion}`;
  return `release ${channel} v${b.channelVersion}`;
}

export const reasonOf = (e: unknown) => (e instanceof ApiError ? (e.data.reason as string | undefined) : undefined);

// A new retry key for one request body. Keys are never reused for a different body.
export function newKey() {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return `web-${Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("")}`;
}

// Short form of an opaque revision ID for display; the full one is in the title/copy text.
export function shortRev(id: string) {
  const i = id.indexOf("_");
  return i > 0 ? `${id.slice(0, i + 1)}${id.slice(i + 1, i + 9)}` : id.slice(0, 12);
}

export const ruleKindLabel: Record<Rule["kind"], string> = {
  required_path: "File must exist",
  json_valid: "File must be valid JSON",
  json_pointer_equal: "JSON values must match across files",
  blob_hash: "File must have this exact content (SHA-256)",
};

export function describeRule(r: Rule) {
  switch (r.kind) {
    case "required_path":
      return `${r.path} exists`;
    case "json_valid":
      return `${r.path} is valid JSON`;
    case "json_pointer_equal":
      return `${r.left.path} ${r.left.pointer} equals ${r.right.path} ${r.right.pointer}`;
    case "blob_hash":
      return `${r.path} has SHA-256 ${r.sha256.replace(/^sha256:/, "").slice(0, 12)}…`;
  }
}

// Checks a policy typed as JSON before sending it, with messages a person can act on. The
// server validates again; this only catches mistakes early.
export function parseRules(text: string): { rules?: Rule[]; error?: string } {
  let v: unknown;
  try {
    v = JSON.parse(text);
  } catch (e) {
    return { error: `Not valid JSON: ${(e as Error).message}` };
  }
  const arr = Array.isArray(v) ? v : v && typeof v === "object" && Array.isArray((v as { rules?: unknown }).rules) ? (v as { rules: unknown[] }).rules : undefined;
  if (!arr) return { error: 'Expected a list of rules: [{"id": "…", "kind": "…", …}]' };
  if (arr.length === 0) return { error: "Add at least one rule: validation and promotion need a real check." };
  const seen = new Set<string>();
  const str = (o: Record<string, unknown>, k: string) => typeof o[k] === "string" && (o[k] as string) !== "";
  for (const [i, raw] of arr.entries()) {
    const n = `Rule ${i + 1}`;
    if (!raw || typeof raw !== "object") return { error: `${n} must be an object.` };
    const r = raw as Record<string, unknown>;
    if (!str(r, "id") || !/^[a-z0-9._-]{1,64}$/.test(r.id as string)) return { error: `${n}: "id" must be 1–64 lower-case letters, digits, ".", "_" or "-".` };
    if (seen.has(r.id as string)) return { error: `${n}: the id "${r.id}" is used twice.` };
    seen.add(r.id as string);
    switch (r.kind) {
      case "required_path":
      case "json_valid":
        if (!str(r, "path")) return { error: `${n} (${r.id}): "path" is required.` };
        break;
      case "blob_hash":
        if (!str(r, "path")) return { error: `${n} (${r.id}): "path" is required.` };
        if (!/^sha256:[0-9a-f]{64}$/.test(String(r.sha256 ?? ""))) return { error: `${n} (${r.id}): "sha256" must look like "sha256:" followed by 64 hex digits.` };
        break;
      case "json_pointer_equal":
        for (const side of ["left", "right"] as const) {
          const s = r[side] as Record<string, unknown> | undefined;
          if (!s || typeof s !== "object" || !str(s, "path") || typeof s.pointer !== "string")
            return { error: `${n} (${r.id}): "${side}" needs {"path": "…", "pointer": "/…"}.` };
          if (s.pointer !== "" && !(s.pointer as string).startsWith("/")) return { error: `${n} (${r.id}): ${side} pointer must start with "/" (RFC 6901).` };
        }
        break;
      default:
        return { error: `${n} (${r.id}): unknown kind "${String(r.kind)}". Use required_path, json_valid, json_pointer_equal or blob_hash.` };
    }
  }
  return { rules: arr as Rule[] };
}

// The demonstration policy: the API schema and the UI client must agree on the API version.
export const demoRules: Rule[] = [
  { id: "api-schema-json", kind: "json_valid", path: "api/schema.json" },
  { id: "ui-client-json", kind: "json_valid", path: "web/client.json" },
  { id: "api-version-match", kind: "json_pointer_equal", left: { path: "api/schema.json", pointer: "/version" }, right: { path: "web/client.json", pointer: "/apiVersion" } },
];
