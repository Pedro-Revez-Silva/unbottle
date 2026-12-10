import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { api, owns, type PR, type SyncJob, type SyncState } from "../lib/api";
import { ago, useFocusDialog, useKeepOnScreen } from "../lib/util";
import { Icon, type IconName } from "./Icons";

// Unbottle saves review work first and copies it to GitHub in the background. These views
// say where a change is on that path, without implying it failed or was lost.

const reasonText: Record<string, string> = {
  auth: "needs its author to sign in again",
  denied: "GitHub refused access",
  rejected: "GitHub rejected it",
  conflict: "conflicts with GitHub",
};

function when(iso?: string) {
  if (!iso) return "";
  const s = Math.round((new Date(iso).getTime() - Date.now()) / 1000);
  if (s <= 0) return "soon";
  if (s < 60) return `in ${s}s`;
  if (s < 3600) return `in ${Math.round(s / 60)}m`;
  return `in ${Math.round(s / 3600)}h`;
}

function useSyncActions(prId: number) {
  const qc = useQueryClient();
  const done = () => {
    qc.invalidateQueries({ queryKey: ["sync", prId] });
    qc.invalidateQueries({ queryKey: ["comments", prId] });
    qc.invalidateQueries({ queryKey: ["reviews", prId] });
  };
  const retry = useMutation({ mutationFn: (job: number) => api.retrySync(job), onSuccess: done });
  const discard = useMutation({ mutationFn: (job: number) => api.discardSync(job), onSuccess: done });
  return { retry, discard };
}

// SyncBadge marks one comment or review. Synced and Unbottle-only items stay quiet.
export function SyncBadge({ s, prId, mine }: { s?: SyncState; prId: number; mine: boolean }) {
  const { retry } = useSyncActions(prId);
  if (!s || s.state === "synced" || s.state === "local") return null;
  if (s.state === "blocked") {
    return (
      <span className="sync-tag sync-blocked" role="status" title={s.error}>
        Saved in Unbottle · not on GitHub: {reasonText[s.reason ?? ""] ?? "sync stopped"}
        {mine && s.job && (
          <button className="link small" disabled={retry.isPending} onClick={() => retry.mutate(s.job!)}>
            {retry.isPending ? "Retrying…" : "Retry"}
          </button>
        )}
        {retry.error && <span className="warn small"> {retry.error.message}</span>}
      </span>
    );
  }
  const title = s.error ? `${s.error}${s.nextAttempt ? ` · next attempt ${when(s.nextAttempt)}` : ""}` : "Saved in Unbottle; GitHub's copy follows shortly";
  return (
    <span className="sync-tag" role="status" title={title}>
      {s.state === "syncing" ? "Syncing to GitHub…" : "Saved · waiting to sync to GitHub"}
    </span>
  );
}

const kindText: Record<string, string> = {
  "comment.create": "Comment",
  "comment.edit": "Comment edit",
  "comment.delete": "Comment deletion",
  "thread.resolve": "Thread resolution",
  "review.submit": "Review",
  "viewed.set": "Viewed files",
  "pr.publish": "Opening the PR",
  "pr.text": "Title/description",
  "pr.state": "Open/closed state",
  "pr.meta": "Reviewers and labels",
};

const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? "" : "s"}`;

// PRSyncIndicator summarises the PR's GitHub copy in the header, with a panel listing what
// is waiting and actions for anything that stopped. Outgoing (Unbottle -> GitHub) and
// incoming (what Unbottle last read from GitHub) are reported separately: having nothing
// left to send doesn't mean what's shown from GitHub is current.
export function PRSyncIndicator({ pr, me }: { pr: PR; me: number }) {
  const q = useQuery({ queryKey: ["sync", pr.id], queryFn: () => api.prSync(pr.id), initialData: pr.sync, refetchInterval: (query) => {
    const d = query.state.data;
    // While work waits for a retry or GitHub can't be read, re-check occasionally even
    // without events.
    return d && (d.queued + d.syncing > 0 || d.githubDown || d.pullError) ? 30_000 : false;
  } });
  const [open, setOpen] = useState(false);
  const wrap = useRef<HTMLSpanElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop, open);
  useFocusDialog(pop, open);
  useEffect(() => {
    if (!open) return;
    const down = (e: MouseEvent) => wrap.current && !wrap.current.contains(e.target as Node) && setOpen(false);
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      setOpen(false);
      button.current?.focus();
    };
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [open]);
  const { retry, discard } = useSyncActions(pr.id);
  const s = q.data;
  if (!s || (!s.mirrored && !s.held)) return null;
  const pending = s.queued + s.syncing;
  let label: string;
  let cls = "sync-indicator";
  let icon: IconName = "cloud-upload";
  if (s.blocked > 0) {
    label = `Saved in Unbottle · ${plural(s.blocked, "change")} not copied to GitHub`;
    cls += " sync-blocked";
    icon = "cloud-alert";
  } else if (pr.githubNumber === 0 && !s.publish) {
    label = `Saved in Unbottle · ${plural(s.held, "review change")} copied when the PR is opened on GitHub`;
  } else if (s.publish && pr.githubNumber === 0) {
    label = s.githubDown ? "Saved in Unbottle · GitHub unreachable, will open the PR there when it's back" : "Saved in Unbottle · opening on GitHub…";
  } else if (pending > 0) {
    label = s.githubDown
      ? `Saved in Unbottle · GitHub unreachable, ${plural(pending, "change")} waiting to sync`
      : `Saved in Unbottle · ${plural(pending, "change")} syncing to GitHub`;
  } else {
    label = "All changes copied to GitHub";
    cls += " sync-ok";
    icon = "cloud-check";
  }
  // Incoming freshness, only for PRs that exist on GitHub.
  let incoming = "";
  if (pr.githubNumber > 0 && (s.githubDown || s.pullError)) {
    const last = s.pulledAt ? `last read ${ago(s.pulledAt)}` : "not read yet";
    incoming = s.githubDown ? `GitHub unreachable · GitHub details ${last}` : `Couldn't read GitHub · details ${last}`;
  }
  const detail = [s.lastPushedAt && `last change sent ${ago(s.lastPushedAt)}`, s.pulledAt && `GitHub read ${ago(s.pulledAt)}`, s.pullError && `last read failed: ${s.pullError}`]
    .filter(Boolean)
    .join(" · ");
  return (
    <span className="sync-wrap" ref={wrap}>
      <button ref={button} className={`link small ${cls}`} aria-expanded={open} aria-controls={open ? "sync-popover" : undefined} onClick={() => setOpen(!open)} title={detail || undefined}>
        <Icon name={icon} size={15} />
        <span className="sync-text">{label}</span>
      </button>
      {incoming && (
        <span className="sync-incoming small" role="status" title={s.pullError || undefined}>
          {incoming}
        </span>
      )}
      {open && (
        <div ref={pop} className="sync-pop" id="sync-popover" role="dialog" aria-label="GitHub sync" tabIndex={-1}>
          <p className="muted small">
            Everything below is saved in Unbottle. GitHub's copy is updated in the background{detail ? ` (${detail})` : ""}. Merging and branch updates still go to GitHub directly.
          </p>
          {incoming && (
            <p className="small warn">
              Comments, reviews and status from GitHub are shown as Unbottle last read them{s.pulledAt ? ` (${ago(s.pulledAt)})` : ""}; they may be out of date until GitHub can be read again.
            </p>
          )}
          {s.jobs.length === 0 && <p className="small">Nothing waiting.</p>}
          <ul>
            {s.jobs.map((j: SyncJob) => (
              <li key={j.id} className={`sync-job sync-${j.state}`}>
                <span>
                  <strong>{kindText[j.kind] ?? j.kind}</strong> by @{j.actor} ·{" "}
                  {j.state === "blocked"
                    ? `stopped: ${reasonText[j.reason ?? ""] ?? "needs attention"}`
                    : j.state === "held"
                      ? "copied when the PR is opened on GitHub"
                      : j.state === "syncing"
                      ? "syncing…"
                      : j.waiting
                        ? "waiting for an earlier change"
                        : j.nextAttempt
                          ? `retrying ${when(j.nextAttempt)}`
                          : "queued"}
                </span>
                {j.error && <span className="muted small sync-error">{j.error}</span>}
                {j.state !== "syncing" && (
                  <span className="row-end">
                    {j.state !== "held" && (
                      <button className="link small" disabled={retry.isPending} onClick={() => retry.mutate(j.id)}>
                        Retry now
                      </button>
                    )}
                    {(j.state === "blocked" || j.state === "held") && (
                      <button
                        className="link small danger"
                        disabled={discard.isPending}
                        onClick={() => confirm("Stop copying this change to GitHub? It stays in Unbottle.") && discard.mutate(j.id)}
                      >
                        Keep in Unbottle only
                      </button>
                    )}
                  </span>
                )}
              </li>
            ))}
          </ul>
          {(retry.error || discard.error) && <p className="warn small">{(retry.error ?? discard.error)!.message}</p>}
          {s.jobs.some((j) => j.reason === "auth" && owns(me, j.actorId)) && (
            <p className="small">
              <SignInAgain /> to resume your changes.
            </p>
          )}
        </div>
      )}
    </span>
  );
}

// GitHubNotice tells the signed-in user when Unbottle is working from what it last knew:
// GitHub isn't answering, their repository access is the stored (last verified) one, or
// their GitHub session couldn't be refreshed. Shown on the inbox and PR pages; it only
// re-checks periodically while one of these applies (sync events refresh it otherwise).
export function GitHubNotice({ refreshOn }: { refreshOn?: unknown }) {
  const qc = useQueryClient();
  const q = useQuery({
    queryKey: ["syncOverview"],
    queryFn: api.syncOverview,
    staleTime: 15_000,
    refetchInterval: (query) => {
      const d = query.state.data;
      return d && (d.githubError || d.accessVerifiedAt || d.githubSessionStale) ? 60_000 : false;
    },
  });
  // Access is checked when the page's data loads, so look again once it has.
  useEffect(() => {
    if (refreshOn !== undefined) qc.invalidateQueries({ queryKey: ["syncOverview"] });
  }, [refreshOn, qc]);
  const s = q.data;
  if (!s || !s.githubConfigured) return null;
  const lines: string[] = [];
  if (s.githubError) {
    lines.push(
      `GitHub isn't answering${s.githubErrorAt ? ` (since ${ago(s.githubErrorAt)})` : ""}. Your work is saved in Unbottle and copied when it's back; checks, merge state and activity from GitHub are as last read${s.githubOkAt ? ` (GitHub last answered ${ago(s.githubOkAt)})` : ""}.`,
    );
  }
  if (s.accessVerifiedAt) {
    const days = Math.round(s.accessGraceHours / 24);
    lines.push(
      `Using your repository access as GitHub last confirmed it ${ago(s.accessVerifiedAt)}. It's checked again when GitHub answers; stored access is honoured for up to ${days} day${days === 1 ? "" : "s"}.`,
    );
  }
  if (s.githubSessionStale) {
    lines.push("Your GitHub session couldn't be refreshed. You stay signed in here; your changes wait until GitHub accepts it again.");
  }
  if (lines.length === 0) return null;
  return (
    <div className="gh-notice" role="status" aria-live="polite">
      <strong>Working from last known GitHub state.</strong>
      {lines.map((l) => (
        <span key={l}>{l}</span>
      ))}
      {s.mine.pending + s.mine.blocked > 0 && (
        <span className="muted">
          Your changes not yet on GitHub: {s.mine.pending} waiting{s.mine.blocked ? `, ${s.mine.blocked} stopped` : ""}.
        </span>
      )}
    </div>
  );
}

// SignInAgain points to what restores GitHub credentials: linking the GitHub account again
// (WorkOS mode) or signing in again (GitHub sign-in).
function SignInAgain() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  if (me.data?.mode === "workos") return <a href="/settings">Link your GitHub account again in Settings</a>;
  return <a href={`/auth/login?return_to=${encodeURIComponent(location.pathname)}`}>Sign in again</a>;
}
