export type Repo = {
  id: number;
  name: string;
  source: string;
  githubOwner: string;
  githubRepo: string;
  lastFetched: string;
};

export type Commit = { sha: string; author: string; date: string; subject: string };
export type Revision = { headSha: string; baseSha: string; seenAt: string };

export type PR = {
  id: number;
  repo: string;
  title: string;
  body: string;
  author: string;
  baseRef: string;
  headRef: string;
  baseSha: string;
  headSha: string;
  mergeBase: string;
  state: string;
  draft: boolean;
  githubNumber: number;
  githubUrl: string;
  createdAt: string;
  updatedAt: string;
  stats?: { files: number; adds: number; dels: number; comments: number; media: number };
  revisions?: Revision[];
  commits?: Commit[];
  lastReviewed?: string;
  meta: PRMeta;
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
export type Proposal = { id: number; author: string; rationale?: string; sections: ProposalSection[]; headSha: string; stale: boolean; createdAt: string };

export type Comment = {
  id: number;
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
  createdAt: string;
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
  createdAt: string;
};

export type TranscriptSegment = { start: number; end: number; text: string };
export type TranscriptHit = { mediaId: number; title: string; start: number; end: number; text: string };

export type Review = { id: number; author: string; state: string; body?: string; commitSha: string; githubUrl?: string; submittedAt: string };
export type Annotation = { path: string; startLine: number; endLine: number; level: "notice" | "warning" | "failure"; title?: string; message: string };
export type Check = {
  name: string;
  status: string;
  conclusion: string;
  url: string;
  summary?: string;
  startedAt?: string;
  completedAt?: string;
  annotations?: Annotation[];
};
export type Status = {
  reviewers: { user: string; state: string; commitSha: string; stale: boolean }[];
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
};

export type Me = {
  user: string;
  profile: { id: number; login: string; name: string; avatarUrl: string };
  github: boolean;
  storage: boolean;
  auth: boolean;
  csrf: string;
};
export type APIToken = { id: number; name: string; prefix: string; createdAt: string; lastUsedAt?: string };

// Set from /api/me; sent on every write so cookie sessions are CSRF-safe.
let csrf = "";
export function setCSRF(v: string) {
  csrf = v;
}
export function getCSRF() {
  return csrf;
}

export class ApiError extends Error {
  constructor(public status: number, message: string) {
    super(message);
  }
}

async function req<T>(method: string, path: string, body?: unknown): Promise<T> {
  const init: RequestInit = { method, headers: method === "GET" ? {} : { "X-CSRF-Token": csrf } };
  if (body instanceof FormData) {
    init.body = body;
  } else if (body !== undefined) {
    init.body = JSON.stringify(body);
    (init.headers as Record<string, string>)["Content-Type"] = "application/json";
  }
  const res = await fetch(path, init);
  if (res.status === 401 && path !== "/api/me") {
    window.location.href = `/auth/login?return_to=${encodeURIComponent(location.pathname + location.search)}`;
  }
  if (!res.ok) {
    let msg = res.statusText;
    try {
      msg = (await res.json()).error ?? msg;
    } catch {}
    throw new ApiError(res.status, msg);
  }
  if (res.status === 204) return undefined as T;
  return res.json();
}

const q = (params: Record<string, string | undefined>) => {
  const s = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v) s.set(k, v);
  const str = s.toString();
  return str ? `?${str}` : "";
};

export type Range = { since?: string };

export const api = {
  me: async () => {
    const m = await req<Me>("GET", "/api/me");
    setCSRF(m.csrf);
    return m;
  },
  logout: () => req<void>("POST", "/auth/logout"),
  tokens: () => req<APIToken[]>("GET", "/api/tokens"),
  createToken: (name: string) => req<{ token: string }>("POST", "/api/tokens", { name }),
  revokeToken: (id: number) => req<void>("DELETE", `/api/tokens/${id}`),
  repos: () => req<Repo[]>("GET", "/api/repos"),
  addRepo: (source: string, name?: string) => req<Repo>("POST", "/api/repos", { source, name }),
  fetchRepo: (name: string) => req<{ refreshed: number }>("POST", `/api/repos/${name}/fetch`),
  importRepo: (name: string) => req<{ imported: number; open: number }>("POST", `/api/repos/${name}/import`),
  branches: (name: string) => req<string[]>("GET", `/api/repos/${name}/branches`),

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
  updatePR: (id: number, body: Partial<Pick<PR, "title" | "body" | "state">>) => req<PR>("PATCH", `/api/prs/${id}`, body),
  refreshPR: (id: number) => req<{ changed: boolean }>("POST", `/api/prs/${id}/refresh`),
  publishPR: (id: number, draft = false) => req<PR>("POST", `/api/prs/${id}/publish`, { draft }),
  updateMeta: (
    id: number,
    body: Partial<{ addReviewers: string[]; removeReviewers: string[]; addAssignees: string[]; removeAssignees: string[]; labels: string[]; draft: boolean; baseRef: string }>,
  ) => req<PRMeta>("PATCH", `/api/prs/${id}/meta`, body),
  candidates: (id: number) => req<{ people: Candidate[]; labels: Label[]; org?: string }>("GET", `/api/prs/${id}/candidates`),

  diff: (id: number, r: Range) => req<DiffManifest>("GET", `/api/prs/${id}/diff${q({ since: r.since })}`),
  hunks: (id: number, ids: string[], r: Range) =>
    req<Record<string, Line[]>>("GET", `/api/prs/${id}/hunks${q({ ids: ids.join(","), since: r.since })}`),
  context: (id: number, rev: string, path: string, start: number, end: number) =>
    req<{ start: number; lines: string[] }>(
      "GET",
      `/api/prs/${id}/context${q({ rev, path, start: String(start), end: String(end) })}`,
    ),
  walkthrough: (id: number, r: Range) => req<Walkthrough>("GET", `/api/prs/${id}/walkthrough${q({ since: r.since })}`),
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
    body: { body: string; filePath?: string; line?: number; side?: string; hunkId?: string; parentId?: number; pending?: boolean },
  ) => req<Comment>("POST", `/api/prs/${id}/comments`, body),
  resolveComment: (cid: number, resolved: boolean) => req<void>("PATCH", `/api/comments/${cid}`, { resolved }),
  editComment: (cid: number, body: string) => req<void>("PATCH", `/api/comments/${cid}`, { body }),
  deleteComment: (cid: number) => req<void>("DELETE", `/api/comments/${cid}`),
  applySuggestions: (id: number, items: { commentId: number; index: number }[], message?: string) =>
    req<{ sha: string }>("POST", `/api/prs/${id}/apply-suggestions`, { items, message }),
  reviews: (id: number) => req<Review[]>("GET", `/api/prs/${id}/reviews`),
  submitReview: (id: number, event: "APPROVE" | "REQUEST_CHANGES" | "COMMENT", body: string) =>
    req<Review>("POST", `/api/prs/${id}/reviews`, { event, body }),
  status: (id: number) => req<Status>("GET", `/api/prs/${id}/status`),
  merge: (id: number, method: "merge" | "squash" | "rebase", title?: string, message?: string) =>
    req<{ sha: string }>("POST", `/api/prs/${id}/merge`, { method, title, message }),
  setAutoMerge: (id: number, enabled: boolean, method?: string, title?: string) =>
    req<{ enabled: boolean; method?: string; enabledBy?: string }>("PUT", `/api/prs/${id}/auto-merge`, { enabled, method, title }),
  updateBranch: (id: number) => req<{ status: string }>("POST", `/api/prs/${id}/update-branch`),
  syncComments: (id: number) => req<{ imported: number }>("POST", `/api/prs/${id}/sync-comments`),

  media: (id: number) => req<Media[]>("GET", `/api/prs/${id}/media`),
  createDiagram: (id: number, title: string, steps: DiagramStep[]) => req<Media>("POST", `/api/prs/${id}/diagrams`, { title, steps }),
  updateMedia: (mid: number, body: { title?: string; steps?: DiagramStep[]; rebase?: boolean }) =>
    req<Media>("PATCH", `/api/media/${mid}`, body),
  deleteMedia: (mid: number) => req<void>("DELETE", `/api/media/${mid}`),
  setChapters: (mid: number, chapters: Chapter[]) => req<Media>("PUT", `/api/media/${mid}/chapters`, chapters),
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
      if (xhr.status >= 200 && xhr.status < 300) resolve(JSON.parse(xhr.responseText));
      else {
        let msg = xhr.statusText;
        try {
          msg = JSON.parse(xhr.responseText).error ?? msg;
        } catch {}
        reject(new ApiError(xhr.status, msg));
      }
    };
    xhr.onerror = () => reject(new ApiError(0, "network error"));
    xhr.send(fd);
  });
}
