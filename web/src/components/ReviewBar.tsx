import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { api, owns, type Check, type Comment, type PR, type Status } from "../lib/api";

// Merge-readiness in the header: reviewers, CI, blockers, and the review/merge actions.
export function ReviewBar({ pr, me, comments }: { pr: PR; me: number; comments: Comment[] }) {
  const status = useQuery({ queryKey: ["status", pr.id], queryFn: () => api.status(pr.id), refetchInterval: (q) => (q.state.data?.checkSummary.pending ? 15_000 : false) });
  const [open, setOpen] = useState<"review" | "checks" | "merge" | null>(null);
  const pending = comments.filter((c) => c.pending && owns(me, c.authorId)).length;
  const st = status.data;
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => ref.current && !ref.current.contains(e.target as Node) && setOpen(null);
    const key = (e: KeyboardEvent) => e.key === "Escape" && setOpen(null);
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", key);
    };
  }, [open]);

  return (
    <div className="review-bar" ref={ref}>
      {st && <Reviewers st={st} />}
      {st && st.checkSummary.total > 0 && (
        <button className={`checks-pill ${checkTone(st)}`} aria-expanded={open === "checks"} onClick={() => setOpen(open === "checks" ? null : "checks")}>
          {checkIcon(st)} {st.checkSummary.passed}/{st.checkSummary.total} checks
          {st.checkSummary.failed > 0 && ` · ${st.checkSummary.failed} failing`}
          {st.checkSummary.pending > 0 && ` · ${st.checkSummary.pending} running`}
        </button>
      )}
      {st && st.unresolved > 0 && <span className="muted small">{st.unresolved} unresolved</span>}
      {pr.state === "open" && (
        <button className={pending ? "primary" : ""} aria-expanded={open === "review"} onClick={() => setOpen(open === "review" ? null : "review")}>
          {owns(me, pr.authorId) ? "Comment" : "Review"}
          {pending > 0 && <span className="badge">{pending}</span>}
        </button>
      )}
      {pr.state === "open" && pr.githubNumber > 0 && (
        <button className={st?.canMerge && !st.blockers.length ? "merge-btn" : ""} aria-expanded={open === "merge"} onClick={() => setOpen(open === "merge" ? null : "merge")}>
          {st?.autoMerge?.enabled ? "Auto-merge on ⏱" : "Merge…"}
        </button>
      )}
      {pr.state === "merged" && <span className="state state-merged">Merged</span>}
      {open === "checks" && st && <ChecksPopover checks={st.checks} error={st.checksError} />}
      {open === "review" && <ReviewPopover pr={pr} me={me} pending={pending} onDone={() => setOpen(null)} />}
      {open === "merge" && st && <MergePopover pr={pr} st={st} onDone={() => setOpen(null)} />}
    </div>
  );
}

function Reviewers({ st }: { st: Status }) {
  if (!st.reviewers.length) return <span className="muted small">No reviews yet</span>;
  return (
    <div className="reviewers">
      {st.reviewers.map((r, i) => (
        <span key={r.authorId ? `user:${r.authorId}` : `external:${i}`} className={`reviewer rv-${r.state.toLowerCase()} ${r.stale ? "stale" : ""}`} title={`${r.state.replace("_", " ").toLowerCase()}${r.stale ? " on an older push" : ""}`}>
          {r.state === "APPROVED" ? "✓" : r.state === "CHANGES_REQUESTED" ? "✕" : "💬"} {r.user}
        </span>
      ))}
    </div>
  );
}

function checkTone(st: Status) {
  if (st.checkSummary.failed) return "bad";
  if (st.checkSummary.pending) return "running";
  return "good";
}
function checkIcon(st: Status) {
  return st.checkSummary.failed ? "✕" : st.checkSummary.pending ? "◌" : "✓";
}

function ChecksPopover({ checks, error }: { checks: Check[]; error?: string }) {
  const sorted = [...checks].sort((a, b) => rank(a) - rank(b));
  return (
    <div className="popover checks-pop">
      {error && <p className="warn small">{error}</p>}
      {sorted.map((c, i) => (
        <div key={i} className="check-row">
          <span className={`check-dot ${c.status !== "completed" ? "running" : ok(c) ? "good" : "bad"}`} />
          <a href={c.url} target="_blank" rel="noreferrer">
            {c.name}
          </a>
          <span className="muted small">{c.status !== "completed" ? c.status.replace("_", " ") : c.conclusion}</span>
          {c.summary && <span className="muted small ellipsis">{c.summary}</span>}
          {!!c.annotations?.length && <span className="tag">{c.annotations.length} in diff</span>}
        </div>
      ))}
    </div>
  );
}
const ok = (c: Check) => ["success", "neutral", "skipped"].includes(c.conclusion);
const rank = (c: Check) => (c.status !== "completed" ? 1 : ok(c) ? 2 : 0);

function ReviewPopover({ pr, me, pending, onDone }: { pr: PR; me: number; pending: number; onDone: () => void }) {
  const qc = useQueryClient();
  const [body, setBody] = useState("");
  const own = owns(me, pr.authorId);
  const [event, setEvent] = useState<"COMMENT" | "APPROVE" | "REQUEST_CHANGES">("COMMENT");
  const submit = useMutation({
    mutationFn: () => api.submitReview(pr.id, event, body),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["comments", pr.id] });
      qc.invalidateQueries({ queryKey: ["status", pr.id] });
      qc.invalidateQueries({ queryKey: ["pr", pr.id] });
      onDone();
    },
  });
  return (
    <div className="popover review-pop">
      <strong>Finish your review</strong>
      <textarea rows={4} autoFocus placeholder="Summary (Markdown)" value={body} onChange={(e) => setBody(e.target.value)} />
      <label className="radio">
        <input type="radio" checked={event === "COMMENT"} onChange={() => setEvent("COMMENT")} /> Comment
        <span className="muted small">General feedback without a verdict.</span>
      </label>
      <label className={`radio ${own ? "disabled" : ""}`}>
        <input type="radio" disabled={own} checked={event === "APPROVE"} onChange={() => setEvent("APPROVE")} /> Approve
        <span className="muted small">Ready to merge.</span>
      </label>
      <label className={`radio ${own ? "disabled" : ""}`}>
        <input type="radio" disabled={own} checked={event === "REQUEST_CHANGES"} onChange={() => setEvent("REQUEST_CHANGES")} /> Request changes
        <span className="muted small">Must be addressed before merging.</span>
      </label>
      <div className="row-end">
        <span className="muted small spacer">
          {pending} pending comment{pending === 1 ? "" : "s"} will be published{pr.githubNumber ? "; saved in Unbottle at once, then copied to GitHub" : ""}
        </span>
        <button className="primary" disabled={submit.isPending} onClick={() => submit.mutate()}>
          {submit.isPending ? "Submitting…" : "Submit review"}
        </button>
      </div>
      {submit.error && <p className="warn small">{submit.error.message}</p>}
    </div>
  );
}

function MergePopover({ pr, st, onDone }: { pr: PR; st: Status; onDone: () => void }) {
  const qc = useQueryClient();
  const [method, setMethod] = useState<"squash" | "merge" | "rebase">("squash");
  const [title, setTitle] = useState(`${pr.title} (#${pr.githubNumber})`);
  const merge = useMutation({
    mutationFn: () => api.merge(pr.id, method, method === "squash" ? title : undefined),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["pr", pr.id] });
      qc.invalidateQueries({ queryKey: ["status", pr.id] });
      onDone();
    },
  });
  const update = useMutation({ mutationFn: () => api.updateBranch(pr.id) });
  const auto = useMutation({
    mutationFn: (enabled: boolean) => api.setAutoMerge(pr.id, enabled, method, method === "squash" ? title : undefined),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["status", pr.id] }),
  });
  const am = st.autoMerge;
  const behind = st.merge?.mergeableState === "behind";
  return (
    <div className="popover merge-pop">
      {st.blockers.length > 0 ? (
        <ul className="blockers">
          {st.blockers.map((b) => (
            <li key={b}>{b}</li>
          ))}
        </ul>
      ) : (
        <p className="good-text">All set: approved and checks passing.</p>
      )}
      {behind && (
        <p className="small">
          Branch is behind {pr.baseRef}.{" "}
          <button className="link" disabled={update.isPending} onClick={() => update.mutate()}>
            {update.isSuccess ? "Updating…" : "Update branch"}
          </button>
        </p>
      )}
      <div className="row">
        {(["squash", "merge", "rebase"] as const).map((m) => (
          <label key={m} className="check">
            <input type="radio" checked={method === m} onChange={() => setMethod(m)} /> {m}
          </label>
        ))}
      </div>
      {method === "squash" && <input value={title} onChange={(e) => setTitle(e.target.value)} />}
      {am?.enabled ? (
        <div className="auto-merge on">
          <span>
            Auto-merge ({am.method?.toLowerCase()}) enabled by @{am.enabledBy}. GitHub merges when reviews and checks pass.
          </span>
          <button className="link danger" disabled={auto.isPending} onClick={() => auto.mutate(false)}>
            Disable
          </button>
        </div>
      ) : (
        st.blockers.length > 0 && (
          <div className="auto-merge">
            <span className="small">Not ready yet? Let GitHub merge it when requirements are met.</span>
            <button className="small" disabled={auto.isPending} onClick={() => auto.mutate(true)}>
              Enable auto-merge
            </button>
          </div>
        )
      )}
      {auto.error && <p className="warn small">{auto.error.message}</p>}
      <div className="row-end">
        <span className="muted small spacer">Merges exactly {st.headSha.slice(0, 7)}, the head you reviewed.</span>
        <button className={st.blockers.length ? "danger-btn" : "primary"} disabled={!st.canMerge || merge.isPending} onClick={() => merge.mutate()}>
          {st.blockers.length ? "Merge anyway" : "Merge"}
        </button>
      </div>
      {!st.canMerge && <p className="muted small">{st.mergeError ? `GitHub's merge state is unknown right now (${st.mergeError}).` : "GitHub won't accept a merge right now."}</p>}
      {st.syncPending + st.syncBlocked > 0 && (
        <p className="muted small">
          {st.syncPending + st.syncBlocked} review change{st.syncPending + st.syncBlocked === 1 ? " is" : "s are"} saved in Unbottle but not on GitHub yet; GitHub's merge rules don't count {st.syncPending + st.syncBlocked === 1 ? "it" : "them"} until synced.
        </p>
      )}
      {merge.error && <p className="warn small">{merge.error.message}</p>}
      {update.error && <p className="warn small">{update.error.message}</p>}
    </div>
  );
}
