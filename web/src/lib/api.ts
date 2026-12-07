import { endView } from "./identity";
export type Repo = {
  id: number;
  name: string;
  source: string;
  githubOwner: string;
  githubRepo: string;
  lastFetched: string;
  // Who decides access: each person's GitHub permission, or Unbottle's own grants.
  authority: "github" | "local";
  // Whose GitHub credentials copy review work to GitHub.
  transport: "user" | "bot";
  // Hosted by Unbottle only; branches arrive as git bundles.
  native: boolean;
  visibility?: Visibility;
  visibilityInEffect?: Visibility;
  view?: RepoView;
  importState?: "importing" | "error";
  importError?: string;
};

export type Visibility = "private" | "workspace" | "public";
export type RepoView = "full" | "published";

export type RepoPermission = "read" | "write" | "admin";
export type RepoGrant = { userId: number; name: string; login?: string; email?: string; permission: RepoPermission; grantedBy?: number; active: boolean };
export type WorkspaceMember = { userId: number; name: string; login?: string; email?: string };
export type RepoAccess = {
  repo: string;
  authority: Repo["authority"];
  transport: Repo["transport"];
  native: boolean;
  github: boolean;
  githubRepo: string;
  permission: RepoPermission;
  canAdmin: boolean;
  botAvailable: boolean;
  devMode: boolean;
  visibility?: Visibility;
  visibilityAvailable?: boolean;
  publicAvailable?: boolean;
  grants?: RepoGrant[];
  members?: WorkspaceMember[];
  activeAdmins?: number;
};
export type InventoryRepo = {
  name: string;
  authority: Repo["authority"];
  transport: Repo["transport"];
  native: boolean;
  githubRepo?: string;
  activeAdmins: number;
  identityConflict?: boolean;
};

export type Commit = { sha: string; author: string; date: string; subject: string };
export type Revision = { headSha: string; baseSha: string; seenAt: string };

export type PR = {
  id: number;
  repo: string;
  title: string;
  body: string;
  author: string;
  // The author's stable account; absent for PRs nobody in Unbottle owns.
  authorId?: number;
  baseRef: string;
  headRef: string;
  baseSha: string;
  headSha: string;
  mergeBase: string;
  state: string;
  draft: boolean;
  githubLinked?: boolean;
  githubNumber: number;
  githubUrl: string;
  createdAt: string;
  updatedAt: string;
  textRevision: number;
  stats?: { files: number; adds: number; dels: number; comments: number; media: number };
  revisions?: Revision[];
  commits?: Commit[];
  lastReviewed?: string;
  meta: PRMeta;
  // The viewer's repository permission (detail response only). It decides which controls
  // to show; the server checks every change itself.
  permission?: "read" | "triage" | "write" | "admin";
  sync?: PRSync;
  change?: PRChange;
};

export type PRChange = { id: string; state: "open" | "landed" | "abandoned"; target: string; changeHead: string; moved: boolean; newerSaves: number };

// How far an Unbottle change has got to GitHub. Everything here is already saved in Unbottle.
export type SyncState = {
  state: "queued" | "syncing" | "blocked" | "synced" | "local";
  error?: string;
  reason?: "auth" | "denied" | "rejected" | "conflict";
  job?: number;
  attempts?: number;
  nextAttempt?: string;
};
export type SyncJob = {
  id: number;
  kind: string;
  entity?: string;
  actor: string;
  actorId?: number;
  state: "queued" | "syncing" | "blocked" | "held";
  error?: string;
  reason?: SyncState["reason"];
  attempts: number;
  nextAttempt?: string;
  createdAt: string;
  updatedAt: string;
  waiting?: boolean;
};
export type PRSync = {
  mirrored: boolean;
  queued: number;
  syncing: number;
  blocked: number;
  // Review work saved for GitHub, copied once the PR is opened there.
  held: number;
  lastError?: string;
  lastPushedAt?: string;
  pulledAt?: string;
  pullError?: string;
  githubDown?: boolean;
  publish?: SyncState;
  jobs: SyncJob[];
};
export type SyncOverview = {
  githubConfigured: boolean;
  githubDown: boolean;
  githubError?: string;
  githubErrorAt?: string;
  githubOkAt?: string;
  githubSessionStale?: boolean;
  accessVerifiedAt?: string;
  accessGraceHours: number;
  mine: { pending: number; blocked: number };
};

export type Label = { name: string; color: string };
export type StackLayer = {
  id: number;
  title: string;
  state: string;
  draft: boolean;
  headRef: string;
  baseRef: string;
  githubNumber: number;
  author: string;
  approvals: number;
  changesRequested: number;
  needsRebase: boolean;
  current: boolean;
};
export type Stack = { layers: StackLayer[]; trunk: string };
export type InboxItem = PR & {
  reason: string;
  waitingOn?: "reviewers" | "me" | "merge";
  myReview?: string;
  updatedSinceReview: boolean;
  approvals: number;
  changesRequested: number;
  openThreads: number;
};
export type Inbox = { reviewRequested: InboxItem[]; mine: InboxItem[]; updatedSinceReview: InboxItem[]; assigned: InboxItem[]; recent: InboxItem[] };
export type PRMeta = { reviewers: string[]; teamReviewers: string[]; assignees: string[]; labels: Label[]; draft: boolean; baseRef: string };
export type Candidate = { login: string; avatarUrl?: string; team?: boolean; name?: string };

// m is the ID of the moved block a line belongs to; the hunk's moves describe it.
export type Line = { k: " " | "+" | "-"; o?: number; n?: number; t: string; noeol?: boolean; m?: number };

// dir "to": these deleted lines (old numbers start..end) moved to path:line in the new file.
// dir "from": these added lines (new numbers start..end) came from path:line in the old file.
export type MoveRef = {
  id: number;
  dir: "to" | "from";
  start: number;
  end: number;
  path: string;
  line: number;
  hunk: string;
  exact?: boolean;
  reindent?: boolean;
};

export type Hunk = {
  id: string;
  oldStart: number;
  oldLines: number;
  newStart: number;
  newLines: number;
  header: string;
  adds: number;
  dels: number;
  count: number;
  moves?: MoveRef[];
  lines?: Line[];
};

export type FileDiff = {
  path: string;
  oldPath?: string;
  status: "added" | "deleted" | "modified" | "renamed";
  binary?: boolean;
  generated?: boolean;
  adds: number;
  dels: number;
  hunks: Hunk[];
};

export type DiffManifest = { from: string; to: string; adds: number; dels: number; lines: number; files: FileDiff[] };

export type HunkRef = { file: string; hunkId: string };
export type Section = { key: string; id?: number; title: string; body: string; auto: boolean; hunks: HunkRef[] };
export type Walkthrough = { mode: "authored" | "auto"; sections: Section[]; orphaned: number; remapped: number; viewed: string[] };

export type ProposalSection = { title: string; body?: string; hunks: string[] };
export type Proposal = { id: number; author: string; authorId?: number; rationale?: string; sections: ProposalSection[]; headSha: string; stale: boolean; createdAt: string };

export type Comment = {
  id: number;
  // The author's stable account; absent for content nobody in Unbottle owns.
  authorId?: number;
  parentId?: number;
  pending?: boolean;
  editedAt?: string;
  deleted?: boolean;
  appliedSha?: string;
  suggestions?: { index: number; text: string }[];
  author: string;
  body: string;
  filePath?: string;
  line?: number;
  side?: "LEFT" | "RIGHT";
  hunkId?: string;
  commitSha?: string;
  resolved: boolean;
  githubId?: number;
  githubUrl?: string;
  syncError?: string;
  reviewId?: number;
  sync?: SyncState;
  placement?: Placement;
  createdAt: string;
};

export type Placement = {
  revision: string;
  path?: string;
  line?: number;
  side?: "RIGHT";
  reason?: "changed" | "file_gone" | "left_side" | "not_placed" | "unavailable";
  writtenText?: string;
};

export type Chapter = { startSec: number; title: string; sectionKey?: string; filePath?: string; line?: number };

export type DiagramStep = {
  title: string;
  caption?: string;
  source: string;
  duration?: number;
  sectionKey?: string;
  filePath?: string;
  line?: number;
};

export type Media = {
  id: number;
  kind: "video" | "image" | "diagram" | "html" | "compare";
  title: string;
  contentType: string;
  size: number;
  duration: number;
  status: "processing" | "ready" | "failed";
  error?: string;
  headSha: string;
  url?: string;
  posterUrl?: string;
  beforeUrl?: string;
  group?: string;
  transcript?: "processing" | "none" | "ready" | "failed";
  transcriptError?: string;
  captionsUrl?: string;
  diagram?: { steps: DiagramStep[] };
  chapters: Chapter[];
  stale: boolean;
  staleFiles?: string[];
  placement?: MediaPlacement;
  sectionPlacement?: SectionPlacement;
  createdAt: string;
};

export type MediaList = { media: Media[]; checkedHead: string | null };
export type MediaPlacement = { place: "overview"; position: number };
export type SectionPlacement = { sectionId?: number; position: number };

export type TranscriptSegment = { start: number; end: number; text: string };
export type TranscriptHit = { mediaId: number; title: string; start: number; end: number; text: string };

export type Review = { id: number; author: string; authorId?: number; state: string; body?: string; commitSha: string; githubUrl?: string; submittedAt: string; sync?: SyncState };
export type Annotation = { path: string; startLine: number; endLine: number; level: "notice" | "warning" | "failure"; title?: string; message: string; side?: "left" | "right" };
export type Check = {
  name: string;
  status: string;
  conclusion: string;
  url: string;
  summary?: string;
  startedAt?: string;
  completedAt?: string;
  annotations?: Annotation[];
  source?: "github" | "unbottle";
  commitSha?: string;
  revisionsAgo?: number;
  annotationCount?: number;
  reporter?: string;
  agent?: string;
  details?: string;
};
export type Status = {
  reviewers: { user: string; authorId?: number; state: string; commitSha: string; stale: boolean }[];
  approvals: number;
  changesRequested: number;
  checks: Check[];
  checksError?: string;
  checkSummary: { total: number; passed: number; failed: number; pending: number };
  merge?: { mergeable: boolean | null; mergeableState: string; draft: boolean; merged: boolean; state: string; headSha: string };
  autoMerge?: { enabled: boolean; method?: string; enabledBy?: string; commitTitle?: string };
  canMerge: boolean;
  blockers: string[];
  unresolved: number;
  headSha: string;
  mergeError?: string;
  syncPending: number;
  syncBlocked: number;
  // PRs in repositories hosted by Unbottle: merged here, under the base branch's protection.
  native?: NativeMergeStatus;
};

export type AuthMode = "workos" | "github-compat" | "dev";
export type Me = {
  user: string;
  userId: number;
  // How this user's comments and reviews are labelled (GitHub login, else name). Display
  // only: ownership is decided by userId (see owns).
  handle?: string;
  profile: { id: number; login: string; name: string; avatarUrl: string; email?: string };
  github: boolean;
  storage: boolean;
  auth: boolean;
  mode: AuthMode;
  csrf: string;
  tenant: { slug: string; name: string; role: string };
  tenants?: { slug: string; name: string }[];
  // installUrl: the optional GitHub App's install page (advanced mode); empty when not configured.
  githubLink: { linked: boolean; login: string; stale: boolean; required: boolean; canLink: boolean; installUrl?: string };
  identity?: { verifiedAt: string; degraded: boolean; leaseHours: number };
  accessLeaseHours: number;
  accessVerifiedAt?: string;
  tokenExpiresAt?: string;
};
// A repository the signed-in person can reach on GitHub, read with their own linked account.
export type GitHubRepoChoice = { id: number; fullName: string; private: boolean; permission: RepoPermission; registered: boolean };
export type GitHubRepoPage = { repositories: GitHubRepoChoice[]; nextPage: number; partial?: boolean };
export type APIToken = { id: number; name: string; prefix: string; createdAt: string; lastUsedAt?: string; expiresAt: string };

// Code browsing and repository management. Every read pins one immutable revision and
// reports it; see the server's repository API.
export type RevisionId = { backend: "git"; id: string };
export type BranchProtection = {
  id: number;
  pattern: string;
  requirePullRequest: boolean;
  requiredApprovals: number;
  blockOnChangesRequested: boolean;
  requireResolvedThreads: boolean;
  allowForcePush: boolean;
  allowDeletion: boolean;
  requiredChecks?: string[];
  updatedAt?: string;
};
export type RequiredCheckState = "passed" | "missing" | "running" | "failed" | "neutral" | "skipped";
export type RequiredCheck = { name: string; state: RequiredCheckState; commit?: string };
export type ProtectionInput = Omit<BranchProtection, "id" | "updatedAt">;
export type RepoInfo = Repo & {
  description: string;
  defaultBranch: string;
  head: RevisionId | null;
  empty: boolean;
  // GitHub mirrors: browsing only; Git writes and branch administration happen on GitHub.
  readOnly: boolean;
  permission: RepoPermission;
  canWrite: boolean;
  canAdmin: boolean;
  clone: { http: string | null; enabled: boolean; publicHttp?: string };
  protections?: BranchProtection[];
  githubUrl?: string;
};
export type TreeEntry = { name: string; path: string; type: "tree" | "blob" | "symlink" | "submodule"; mode: string; oid: string; size?: number };
export type Tree = { revision: RevisionId; ref: string | null; path: string; entries: TreeEntry[]; truncated: boolean };
export type RepoBlob = {
  revision: RevisionId;
  ref: string | null;
  path: string;
  name: string;
  oid: string;
  mode: string;
  size: number;
  kind: "text" | "binary" | "symlink" | "submodule";
  text?: string;
  truncated?: boolean;
  target?: string;
  rawUrl?: string;
};
export type HistoryCommit = { sha: string; parents: string[]; authorName: string; authorDate: string; subject: string };
export type History = {
  revision: RevisionId;
  ref: string | null;
  path: string;
  commits: HistoryCommit[];
  nextCursor: string | null;
};
export type Publication = { revision: RevisionId; moved: boolean; publishedBy: number; publishedAt: string };
export type BranchRef = {
  name: string;
  ref: string;
  revision: RevisionId;
  default: boolean;
  protected: boolean;
  protectionId?: number;
  updatedAt?: string;
  published?: boolean;
  publication?: Publication | null;
};
export type TagRef = { name: string; ref: string; revision: RevisionId };
export type Refs = {
  defaultBranch: string;
  head: RevisionId | null;
  branches: BranchRef[];
  tags: TagRef[];
  truncated: boolean;
  publishedWithoutBranch?: { name: string; ref: string; publication: Publication }[];
};
export type PublishPreview = {
  name: string;
  revision: RevisionId;
  publication: (PublishedBranch & { moved?: boolean }) | null;
  level: Visibility;
  audience: Visibility;
  conflictsWith: string | null;
  wholeHistory: number;
  becomesReadable: { total: number; commits: HistoryCommit[]; oldest: HistoryCommit | null };
};
export type VisibilityPreview = {
  level: Visibility;
  audience: Visibility;
  target: Visibility;
  firstPublication: { branch: string; revision: RevisionId } | null;
  published: string[];
};
export type PublishedBranch = { name: string; ref: string; revision: RevisionId; published: boolean; publishedBy: number; publishedAt: string };
export type NativeMergeMethod = "merge" | "squash" | "fast-forward";
export type NativeMergeStatus = {
  methods: NativeMergeMethod[];
  fastForward: boolean;
  conflicts: boolean;
  baseRef: string;
  baseSha: string;
  headSha: string;
  protection: BranchProtection | null;
  requiredApprovals: number;
  approvalsAtHead: number;
  changesRequested: number;
  unresolvedThreads: number;
  requiredChecks?: RequiredCheck[];
  canMerge: boolean;
  blockers: string[];
};

// owns reports whether something belongs to the viewer, by stable account ID only: never by
// a name or login (two people can share one), and never for unowned content (no ID). The
// server enforces ownership on every change; this only decides which controls to show.
export function owns(viewer: number, authorId: number | undefined) {
  return viewer > 0 && authorId === viewer;
}

// Who the signed-in person is, for display: their GitHub login when linked, else their name.
export function displayName(m: Me) {
  return m.user ? `@${m.user}` : m.profile.name || m.profile.email || "you";
}

// Set from /api/me; sent on every write so cookie sessions are CSRF-safe.
let csrf = "";
export function setCSRF(v: string) {
  csrf = v;
}
export function getCSRF() {
  return csrf;
}

export class ApiError extends Error {
  constructor(public status: number, message: string, public data: Record<string, unknown> = {}) {
    super(message);
  }
}

async function send(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<Response> {
  const init: RequestInit = { method, headers: method === "GET" ? {} : { "X-CSRF-Token": csrf }, signal };
  if (body instanceof FormData) {
    init.body = body;
  } else if (body !== undefined) {
    init.body = JSON.stringify(body);
    (init.headers as Record<string, string>)["Content-Type"] = "application/json";
  }
  const res = await fetch(path, init);
  if (res.status === 401 && path !== "/api/me") {
    // Signed out or access revoked: drop this identity's cached data and show why.
    endView();
  }
  if (!res.ok) {
    let msg = res.statusText;
    let data: Record<string, unknown> = {};
    try {
      data = await res.json();
      msg = (data.error as string) ?? msg;
    } catch {}
    throw new ApiError(res.status, msg, data);
  }
  return res;
}

export async function req<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const res = await send(method, path, body, signal);
  if (res.status === 204) return undefined as T;
  return res.json();
}

const q = (params: Record<string, string | undefined>) => {
  const s = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v) s.set(k, v);
  const str = s.toString();
  return str ? `?${str}` : "";
};

export type Range = { since?: string; from?: string; to?: string };

const span = (r: Range) => ({ from: r.from ?? r.since, to: r.to });

export const api = {
  me: async () => {
    const m = await req<Me>("GET", "/api/me");
    setCSRF(m.csrf);
    return m;
  },
  logout: () => req<{ logoutUrl?: string }>("POST", "/auth/logout"),
  linkGitHub: (returnTo: string) => req<{ url: string }>("POST", "/api/me/github/link", { returnTo }),
  unlinkGitHub: () => req<void>("POST", "/api/me/github/disconnect"),
  switchTenant: (tenant: string) => req<void>("POST", "/api/me/tenant", { tenant }),
  tokens: () => req<APIToken[]>("GET", "/api/tokens"),
  createToken: (name: string) => req<{ token: string }>("POST", "/api/tokens", { name }),
  revokeToken: (id: number) => req<void>("DELETE", `/api/tokens/${id}`),
  repos: () => req<Repo[]>("GET", "/api/repos"),
  githubRepos: (page: number, query?: string, signal?: AbortSignal) =>
    req<GitHubRepoPage>("GET", `/api/github/repos${q({ page: String(page), q: query?.trim() || undefined })}`, undefined, signal),
  addRepo: (source: string, name?: string) => req<Repo>("POST", "/api/repos", { source, name }),
  fetchRepo: (name: string) => req<{ refreshed: number }>("POST", `/api/repos/${encodeURIComponent(name)}/fetch`),
  importRepo: (name: string) => req<{ imported: number; open: number }>("POST", `/api/repos/${encodeURIComponent(name)}/import`),
  branches: (name: string) => req<string[]>("GET", `/api/repos/${encodeURIComponent(name)}/branches`),
  repo: (name: string) => req<RepoInfo>("GET", `/api/repos/${encodeURIComponent(name)}`),
  updateRepo: (name: string, body: { description?: string; defaultBranch?: string }) => req<RepoInfo>("PATCH", `/api/repos/${encodeURIComponent(name)}`, body),
  refs: (name: string) => req<Refs>("GET", `/api/repos/${encodeURIComponent(name)}/refs`),
  tree: (name: string, revision: string, path: string) => req<Tree>("GET", `/api/repos/${encodeURIComponent(name)}/tree${q({ revision, path })}`),
  blob: (name: string, revision: string, path: string) => req<RepoBlob>("GET", `/api/repos/${encodeURIComponent(name)}/blob${q({ revision, path })}`),
  history: (name: string, revision: string, path: string, cursor?: string) =>
    req<History>("GET", `/api/repos/${encodeURIComponent(name)}/history${q({ revision, path, cursor })}`),
  createBranch: (name: string, branch: string, revision: string) => req<BranchRef>("POST", `/api/repos/${encodeURIComponent(name)}/branches`, { name: branch, revision }),
  // Names the commit the person saw: a branch that moved since is not deleted (409 stale_ref).
  deleteBranch: (name: string, branch: string, expectedRevision: string) =>
    req<void>("DELETE", `/api/repos/${encodeURIComponent(name)}/branches/${branch.split("/").map(encodeURIComponent).join("/")}${q({ expectedRevision })}`),
  protections: (name: string) => req<BranchProtection[]>("GET", `/api/repos/${encodeURIComponent(name)}/protections`),
  createProtection: (name: string, p: ProtectionInput) => req<BranchProtection>("POST", `/api/repos/${encodeURIComponent(name)}/protections`, p),
  updateProtection: (name: string, id: number, p: ProtectionInput) => req<BranchProtection>("PUT", `/api/repos/${encodeURIComponent(name)}/protections/${id}`, p),
  deleteProtection: (name: string, id: number) => req<void>("DELETE", `/api/repos/${encodeURIComponent(name)}/protections/${id}`),
  createHostedRepo: (name: string) => req<Repo>("POST", "/api/repos/native", { name }),
  repoAccess: (name: string) => req<RepoAccess>("GET", `/api/repos/${encodeURIComponent(name)}/access`),
  setGrant: (name: string, userId: number, permission: RepoPermission) =>
    req<void>("PUT", `/api/repos/${encodeURIComponent(name)}/access/grants/${userId}`, { permission }),
  revokeGrant: (name: string, userId: number) => req<void>("DELETE", `/api/repos/${encodeURIComponent(name)}/access/grants/${userId}`),
  setAuthority: (name: string, authority: Repo["authority"], confirm: string) =>
    req<void>("PUT", `/api/repos/${encodeURIComponent(name)}/access/authority`, { authority, confirm }),
  visibilityPreview: (name: string, to: Visibility, signal?: AbortSignal) =>
    req<VisibilityPreview>("GET", `/api/repos/${encodeURIComponent(name)}/access/visibility/preview${q({ to })}`, undefined, signal),
  setVisibility: (name: string, visibility: Visibility, confirm: string, named?: { branch: string; revision: string }) =>
    req<void>("PUT", `/api/repos/${encodeURIComponent(name)}/access/visibility`, {
      visibility,
      confirm,
      expectedBranch: named?.branch,
      expectedRevision: named?.revision,
    }),
  publishPreview: (name: string, branch: string, signal?: AbortSignal) =>
    req<PublishPreview>("GET", `/api/repos/${encodeURIComponent(name)}/published-branches/preview${q({ name: branch })}`, undefined, signal),
  publishBranch: (name: string, branch: string, expectedRevision: string) =>
    req<PublishedBranch>("POST", `/api/repos/${encodeURIComponent(name)}/published-branches`, { name: branch, expectedRevision }),
  withdrawBranch: (name: string, branch: string) =>
    req<void>("DELETE", `/api/repos/${encodeURIComponent(name)}/published-branches/${branch.split("/").map(encodeURIComponent).join("/")}`),
  setTransport: (name: string, transport: Repo["transport"], confirm: string) =>
    req<void>("PUT", `/api/repos/${encodeURIComponent(name)}/access/transport`, { transport, confirm }),
  inventory: () => req<{ repos: InventoryRepo[]; members: WorkspaceMember[] }>("GET", "/api/admin/repos"),
  recoverAdmin: (name: string, userId: number, confirm: string) =>
    req<void>("POST", `/api/admin/repos/${encodeURIComponent(name)}/recover-admin`, { userId, confirm }),

  prs: (state = "open") => req<PR[]>("GET", `/api/prs${q({ state })}`),
  inbox: () => req<Inbox>("GET", "/api/inbox"),
  stack: (id: number) => req<Stack>("GET", `/api/prs/${id}/stack`),
  pr: (id: number) => req<PR>("GET", `/api/prs/${id}`),
  createPR: (body: {
    repo: string;
    title: string;
    body: string;
    baseRef: string;
    headRef: string;
    publish: boolean;
    draft: boolean;
    reviewers?: string[];
    labels?: string[];
  }) =>
    req<PR>("POST", "/api/prs", body),
  updatePR: (id: number, body: Partial<Pick<PR, "title" | "body" | "state">> & { expectedTextRevision?: number }) => req<PR>("PATCH", `/api/prs/${id}`, body),
  refreshPR: (id: number) => req<{ changed: boolean }>("POST", `/api/prs/${id}/refresh`),
  publishPR: (id: number, draft = false) => req<PR>("POST", `/api/prs/${id}/publish`, { draft }),
  updateMeta: (
    id: number,
    body: Partial<{ addReviewers: string[]; removeReviewers: string[]; addAssignees: string[]; removeAssignees: string[]; labels: string[]; draft: boolean; baseRef: string }>,
  ) => req<PRMeta>("PATCH", `/api/prs/${id}/meta`, body),
  candidates: (id: number) => req<{ people: Candidate[]; labels: Label[]; org?: string }>("GET", `/api/prs/${id}/candidates`),

  diff: (id: number, r: Range) => req<DiffManifest>("GET", `/api/prs/${id}/diff${q(span(r))}`),
  hunks: (id: number, ids: string[], r: Range) =>
    req<Record<string, Line[]>>("GET", `/api/prs/${id}/hunks${q({ ids: ids.join(","), ...span(r) })}`),
  context: (id: number, rev: string, path: string, start: number, end: number) =>
    req<{ start: number; lines: string[] }>(
      "GET",
      `/api/prs/${id}/context${q({ rev, path, start: String(start), end: String(end) })}`,
    ),
  walkthrough: (id: number, r: Range) => req<Walkthrough>("GET", `/api/prs/${id}/walkthrough${q(span(r))}`),
  saveWalkthrough: (id: number, sections: { id?: number; title: string; body: string; hunks: string[] }[]) =>
    req<Walkthrough>("PUT", `/api/prs/${id}/walkthrough`, { sections }),
  proposals: (id: number) => req<Proposal[]>("GET", `/api/prs/${id}/walkthrough/proposals`),
  acceptProposal: (id: number, pid: number) => req<Walkthrough>("POST", `/api/prs/${id}/walkthrough/proposals/${pid}/accept`),
  dismissProposal: (id: number, pid: number) => req<void>("DELETE", `/api/prs/${id}/walkthrough/proposals/${pid}`),
  setViewed: (id: number, hunks: string[], viewed: boolean) => req<void>("PUT", `/api/prs/${id}/viewed`, { hunks, viewed }),
  markReviewed: (id: number) => req<{ headSha: string }>("POST", `/api/prs/${id}/reviewed`),

  comments: (id: number) => req<Comment[]>("GET", `/api/prs/${id}/comments`),
  addComment: (
    id: number,
    body: { body: string; filePath?: string; line?: number; side?: string; hunkId?: string; parentId?: number; pending?: boolean; expectedHeadSha?: string },
  ) => req<Comment>("POST", `/api/prs/${id}/comments`, body),
  resolveComment: (cid: number, resolved: boolean) => req<void>("PATCH", `/api/comments/${cid}`, { resolved }),
  editComment: (cid: number, body: string) => req<void>("PATCH", `/api/comments/${cid}`, { body }),
  deleteComment: (cid: number) => req<void>("DELETE", `/api/comments/${cid}`),
  applySuggestions: (id: number, items: { commentId: number; index: number }[], message?: string) =>
    req<{ sha: string }>("POST", `/api/prs/${id}/apply-suggestions`, { items, message }),
  reviews: (id: number) => req<Review[]>("GET", `/api/prs/${id}/reviews`),
  submitReview: (id: number, event: "APPROVE" | "REQUEST_CHANGES" | "COMMENT", body: string, headSha: string) =>
    req<Review>("POST", `/api/prs/${id}/reviews`, { event, body, headSha }),
  status: (id: number) => req<Status>("GET", `/api/prs/${id}/status`),
  merge: (id: number, method: "merge" | "squash" | "rebase", expectedHeadSha: string, title?: string, message?: string) =>
    req<{ sha: string }>("POST", `/api/prs/${id}/merge`, { method, title, message, expectedHeadSha }),
  // Merges exactly the head and base the person saw; either moving refuses it (409).
  mergeNative: (id: number, body: { method: NativeMergeMethod; expectedHeadSha: string; expectedBaseSha: string; title?: string }) =>
    req<{ sha: string; method: NativeMergeMethod; baseRef: string; previousBaseSha: string; headSha: string; pr: PR }>("POST", `/api/prs/${id}/merge`, body),
  landReview: (id: number, expectedHeadSha: string) =>
    req<{ sha: string; change: { id: string; target: string; landedCommit?: string } }>("POST", `/api/prs/${id}/merge`, { method: "land", expectedHeadSha }),
  setAutoMerge: (id: number, enabled: boolean, method?: string, title?: string, expectedHeadSha?: string) =>
    req<{ enabled: boolean; method?: string; enabledBy?: string }>("PUT", `/api/prs/${id}/auto-merge`, { enabled, method, title, expectedHeadSha }),
  updateBranch: (id: number) => req<{ status: string }>("POST", `/api/prs/${id}/update-branch`),
  syncComments: (id: number) => req<{ imported: number }>("POST", `/api/prs/${id}/sync-comments`),
  prSync: (id: number) => req<PRSync>("GET", `/api/prs/${id}/sync`),
  syncOverview: () => req<SyncOverview>("GET", "/api/sync"),
  retrySync: (job: number) => req<void>("POST", `/api/sync/jobs/${job}/retry`),
  discardSync: (job: number) => req<void>("POST", `/api/sync/jobs/${job}/discard`),

  media: async (id: number): Promise<MediaList> => {
    const res = await send("GET", `/api/prs/${id}/media`);
    return { media: await res.json(), checkedHead: res.headers.get("Unbottle-Checked-Head") };
  },
  createDiagram: (id: number, title: string, steps: DiagramStep[]) => req<Media>("POST", `/api/prs/${id}/diagrams`, { title, steps }),
  updateMedia: (mid: number, body: { title?: string; steps?: DiagramStep[]; rebase?: boolean }) =>
    req<Media>("PATCH", `/api/media/${mid}`, body),
  deleteMedia: (mid: number) => req<void>("DELETE", `/api/media/${mid}`),
  setChapters: (mid: number, chapters: Chapter[]) => req<Media>("PUT", `/api/media/${mid}/chapters`, chapters),
  placeMedia: (mid: number, place: MediaPlacement["place"]) => req<MediaPlacement>("PUT", `/api/media/${mid}/placement`, { place }),
  unplaceMedia: (mid: number) => req<void>("DELETE", `/api/media/${mid}/placement`),
  placeInSection: (mid: number, sectionId: number) => req<SectionPlacement>("PUT", `/api/media/${mid}/section-placement`, { sectionId }),
  unplaceFromSection: (mid: number, seen: SectionPlacement) => req<void>("DELETE", `/api/media/${mid}/section-placement${q({ sectionId: String(seen.sectionId ?? 0) })}`),
  transcript: (mid: number) => req<TranscriptSegment[]>("GET", `/api/media/${mid}/transcript`),
  searchMedia: (id: number, text: string) => req<TranscriptHit[]>("GET", `/api/prs/${id}/media/search${q({ q: text })}`),
  createCompare: (id: number, body: { before: number; after: number; title?: string; group?: string }) =>
    req<Media>("POST", `/api/prs/${id}/compare`, body),
};

// Uploads use XHR for progress events, which fetch() still lacks for request bodies.
export function uploadMedia(prId: number, file: Blob, name: string, title: string, onProgress: (f: number) => void): Promise<Media[]> {
  return new Promise((resolve, reject) => {
    const fd = new FormData();
    fd.append("title", title);
    fd.append("file", file, name);
    const xhr = new XMLHttpRequest();
    xhr.open("POST", `/api/prs/${prId}/media`);
    xhr.setRequestHeader("X-CSRF-Token", getCSRF());
    xhr.upload.onprogress = (e) => e.lengthComputable && onProgress(e.loaded / e.total);
    xhr.onload = () => {
      if (xhr.status === 401) {
        endView();
        reject(new ApiError(401, "sign in required"));
        return;
      }
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(JSON.parse(xhr.responseText));
        } catch {
          reject(new ApiError(xhr.status, "unexpected response from server"));
        }
      } else {
        let msg = xhr.statusText;
        try {
          msg = JSON.parse(xhr.responseText).error ?? msg;
        } catch {}
        reject(new ApiError(xhr.status, msg));
      }
    };
    xhr.onerror = () => reject(new ApiError(0, "network error"));
    xhr.onabort = () => reject(new ApiError(0, "upload cancelled"));
    xhr.ontimeout = () => reject(new ApiError(0, "upload timed out"));
    xhr.send(fd);
  });
}
