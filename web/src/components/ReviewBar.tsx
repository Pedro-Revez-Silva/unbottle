import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { ApiError, api, owns, type Check, type Comment, type NativeMergeMethod, type NativeMergeStatus, type PR, type Status } from "../lib/api";
import { short } from "../lib/util";
import { useKeepOnScreen } from "../lib/util";
import { useRevisionBinding, type RevisionBinding } from "../lib/revisionBinding";
import { LandPopover, ReviewedChange, RevisionMoved } from "./ReviewedChange";

// Merge-readiness in the header: reviewers, CI, blockers, and the review/merge actions.
// canMerge: write access (merging, auto-merge and branch updates all need it).
type Verdict = "COMMENT" | "APPROVE" | "REQUEST_CHANGES";
type Draft = { body: string; event: Verdict };
const emptyDraft: Draft = { body: "", event: "COMMENT" };

type ReviewBarProps = { pr: PR; me: number; comments: Comment[]; canMerge: boolean; shown: string | null };

export function ReviewBar({ pr, me, comments, canMerge, shown }: ReviewBarProps) {
  const status = useQuery({ queryKey: ["status", pr.id], queryFn: () => api.status(pr.id), refetchInterval: (q) => (q.state.data?.checkSummary.pending ? 15_000 : false) });
  const [open, setOpen] = useState<Pop | null>(null);
  const [landed, setLanded] = useState<string | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const verdictRevision = useRevisionBinding(pr.headSha, shown, false);
  const startVerdict = () => {
    if (open === "review") return;
    if (draft.body === emptyDraft.body && draft.event === emptyDraft.event) verdictRevision.clear();
    verdictRevision.start();
  };
  const pending = comments.filter((c) => c.pending && owns(me, c.authorId)).length;
  const st = status.data;
  const ref = useRef<HTMLDivElement>(null);
  const triggers = useRef<Partial<Record<Pop, HTMLButtonElement | null>>>({});
  // Escape and finishing close the popover and return focus to the button that opened it;
  // a click elsewhere leaves focus where the click put it.
  const close = (refocus: boolean) => {
    if (refocus && open) triggers.current[open]?.focus();
    setOpen(null);
  };
  useEffect(() => {
    if (!open) return;
    const down = (e: MouseEvent) => ref.current && !ref.current.contains(e.target as Node) && setOpen(null);
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      triggers.current[open]?.focus();
      setOpen(null);
    };
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [open]);
  const toggle = (p: Pop) => setOpen(open === p ? null : p);

  return (
    <div className="review-bar" ref={ref}>
      {pr.change && <ReviewedChange pr={pr} change={pr.change} landed={landed} canClose={canMerge} />}
      {st && <Reviewers st={st} />}
      {st && st.checkSummary.total > 0 && (
        <span className="popover-anchor">
          <button
            ref={(b) => void (triggers.current.checks = b)}
            className={`checks-pill ${checkTone(st)}`}
            aria-expanded={open === "checks"}
            aria-controls={open === "checks" ? "checks-popover" : undefined}
            onClick={() => toggle("checks")}
          >
            {checkIcon(st)} {st.checkSummary.passed}/{st.checkSummary.total} checks
            {st.checkSummary.failed > 0 && ` · ${st.checkSummary.failed} failing`}
            {st.checkSummary.pending > 0 && ` · ${st.checkSummary.pending} running`}
          </button>
          {open === "checks" && <ChecksPopover checks={st.checks} error={st.checksError} />}
        </span>
      )}
      {st && st.unresolved > 0 && <span className="muted small">{st.unresolved} unresolved</span>}
      {pr.state === "open" && (
        <span className="popover-anchor">
          <button
            ref={(b) => void (triggers.current.review = b)}
            className={pending ? "primary" : ""}
            aria-expanded={open === "review"}
            aria-controls={open === "review" ? "review-popover" : undefined}
            onClick={() => (startVerdict(), toggle("review"))}
          >
            {owns(me, pr.authorId) ? "Comment" : "Review"}
            {pending > 0 && (
              <span className="badge" aria-label={`, ${pending} pending`}>
                {pending}
              </span>
            )}
          </button>
          {open === "review" && (
            <ReviewPopover
              pr={pr}
              me={me}
              pending={pending}
              draft={draft}
              setDraft={setDraft}
              revision={verdictRevision}
              onDone={() => {
                setDraft(emptyDraft);
                verdictRevision.clear();
                close(true);
              }}
            />
          )}
        </span>
      )}
      {/* GitHub PRs merge on GitHub; PRs in hosted repositories merge here (status.native). */}
      {pr.state === "open" && canMerge && (pr.githubNumber > 0 || !!st?.native) && (
        <span className="popover-anchor">
          <button
            ref={(b) => void (triggers.current.merge = b)}
            className={st?.canMerge && !st.blockers.length ? "merge-btn" : ""}
            aria-expanded={open === "merge"}
            aria-controls={open === "merge" ? "merge-popover" : undefined}
            onClick={() => toggle("merge")}
          >
            {st?.autoMerge?.enabled ? "Auto-merge on ⏱" : pr.change ? "Land…" : "Merge…"}
          </button>
          {open === "merge" && st && (st.native ? (pr.change ? <LandPopover pr={pr} change={pr.change} n={st.native} shown={shown} onLanded={setLanded} onDone={() => close(true)} /> : <NativeMergePopover pr={pr} n={st.native} onDone={() => close(true)} />) : <MergePopover pr={pr} st={st} onDone={() => close(true)} />)}
        </span>
      )}
      {pr.state === "merged" && <span className="state state-merged">Merged</span>}
    </div>
  );
}

type Pop = "review" | "checks" | "merge";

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
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  const sorted = [...checks].sort((a, b) => rank(a) - rank(b));
  return (
    <div ref={pop} className="popover checks-pop" id="checks-popover" role="dialog" aria-label="Checks">
      {error && <p className="warn small">{error}</p>}
      {sorted.map((c, i) => (
        <div key={i} className="check-row">
          <span className={`check-dot ${c.status !== "completed" ? "running" : ok(c) ? "good" : "bad"}`} aria-hidden />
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
const headMoved = (e: unknown) => e instanceof ApiError && e.data.reason === "head_changed";

const ok = (c: Check) => ["success", "neutral", "skipped"].includes(c.conclusion);
const rank = (c: Check) => (c.status !== "completed" ? 1 : ok(c) ? 2 : 0);

type ReviewPopoverProps = { pr: PR; me: number; pending: number; draft: Draft; setDraft: (d: Draft) => void; revision: RevisionBinding; onDone: () => void };

function ReviewPopover({ pr, me, pending, draft, setDraft, revision, onDone }: ReviewPopoverProps) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  const qc = useQueryClient();
  const { body, event } = draft;
  const setBody = (b: string) => setDraft({ ...draft, body: b });
  const setEvent = (e: Verdict) => setDraft({ ...draft, event: e });
  const own = owns(me, pr.authorId);
  const submit = useMutation({
    mutationFn: () => api.submitReview(pr.id, event, body, revision.bound!),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["comments", pr.id] });
      qc.invalidateQueries({ queryKey: ["status", pr.id] });
      qc.invalidateQueries({ queryKey: ["pr", pr.id] });
      onDone();
    },
    onError: (e) => {
      if (!headMoved(e)) return;
      qc.invalidateQueries({ queryKey: ["status", pr.id] });
      qc.invalidateQueries({ queryKey: ["pr", pr.id] });
    },
  });
  return (
    <div ref={pop} className="popover review-pop" id="review-popover" role="dialog" aria-labelledby="review-pop-title">
      <strong id="review-pop-title">Finish your review</strong>
      <textarea rows={4} autoFocus aria-label="Review summary" placeholder="Summary (Markdown)" value={body} onChange={(e) => setBody(e.target.value)} />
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
        <button className="primary" disabled={!revision.ready || submit.isPending} onClick={() => submit.mutate()}>
          {submit.isPending ? "Submitting…" : "Submit review"}
        </button>
      </div>
      {revision.ready && <p className="muted small">Applies to {short(revision.bound!)}, the revision on screen.</p>}
      {revision.waiting && <p className="muted small">Submit is available once the diff of {short(revision.latest)} is on screen.</p>}
      {revision.moved && <RevisionMoved what="This draft" binding={revision} onConfirm={() => (submit.reset(), revision.rebind())} />}
      {submit.error && (
        <p className="field-error" role="alert">
          {headMoved(submit.error)
            ? `Not submitted: the pull request moved to ${short(String((submit.error as ApiError).data.actual ?? ""))} after the version you reviewed. The page now shows it; look it over, then submit again.`
            : `Couldn't submit: ${submit.error.message}`}
        </p>
      )}
    </div>
  );
}

function MergePopover({ pr, st, onDone }: { pr: PR; st: Status; onDone: () => void }) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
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
    <div ref={pop} className="popover merge-pop" id="merge-popover" role="dialog" aria-label="Merge">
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
            {update.isPending ? "Updating…" : update.isSuccess ? "Update requested" : "Update branch"}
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
      {method === "squash" && <input aria-label="Squash commit title" value={title} onChange={(e) => setTitle(e.target.value)} />}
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
      {merge.error && (
        <p className="field-error" role="alert">
          Couldn't merge: {merge.error.message}
        </p>
      )}
      {update.error && (
        <p className="field-error" role="alert">
          Couldn't update the branch: {update.error.message}
        </p>
      )}
    </div>
  );
}

const METHOD_LABEL: Record<NativeMergeMethod, string> = { merge: "Merge commit", squash: "Squash", "fast-forward": "Fast-forward" };

// Merges a PR of a repository hosted by Unbottle: exactly the head and base shown here. If
// either moved, nothing is merged and the status refreshes. Protection rules have no bypass.
function NativeMergePopover({ pr, n, onDone }: { pr: PR; n: NativeMergeStatus; onDone: () => void }) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  const qc = useQueryClient();
  const all: NativeMergeMethod[] = ["merge", "squash", "fast-forward"];
  const [method, setMethod] = useState<NativeMergeMethod>(() => (n.methods.includes("merge") ? "merge" : n.methods[0] ?? "merge"));
  const defaultTitle = (m: NativeMergeMethod) => (m === "squash" ? `${pr.title} (PR #${pr.id})` : `Merge PR #${pr.id}: ${pr.title}`);
  const [title, setTitle] = useState("");
  const refresh = () => {
    qc.invalidateQueries({ queryKey: ["pr", pr.id] });
    qc.invalidateQueries({ queryKey: ["status", pr.id] });
    qc.invalidateQueries({ queryKey: ["prs"] });
    qc.invalidateQueries({ queryKey: ["repos", pr.repo] });
  };
  const merge = useMutation({
    mutationFn: () =>
      api.mergeNative(pr.id, {
        method,
        expectedHeadSha: n.headSha,
        expectedBaseSha: n.baseSha,
        title: method === "fast-forward" ? undefined : title.trim() || defaultTitle(method),
      }),
    onSuccess: () => {
      refresh();
      onDone();
    },
    onError: (e) => e instanceof ApiError && e.status === 409 && refresh(),
  });
  const available = n.methods.includes(method);
  const why = (m: NativeMergeMethod) =>
    n.conflicts && m !== "fast-forward"
      ? "conflicts with the base branch"
      : m === "fast-forward" && !n.fastForward
        ? `${n.baseRef} has moved on since this branch started`
        : "";
  const err = merge.error instanceof ApiError ? merge.error : null;
  const reason = err?.data.reason as string | undefined;
  return (
    <div ref={pop} className="popover merge-pop" id="merge-popover" role="dialog" aria-labelledby="native-merge-title">
      <strong id="native-merge-title">Merge into {n.baseRef}</strong>
      {n.blockers.length > 0 ? (
        <ul className="blockers" aria-label="Blocking the merge">
          {n.blockers.map((b) => (
            <li key={b}>{b}</li>
          ))}
        </ul>
      ) : (
        <p className="good-text">Ready to merge.</p>
      )}
      {n.protection && (
        <p className="muted small">
          {n.baseRef} is protected
          {n.requiredApprovals > 0 && (
            <>
              : {n.approvalsAtHead} of {n.requiredApprovals} required approval{n.requiredApprovals === 1 ? "" : "s"} on the latest commit
            </>
          )}
          {n.changesRequested > 0 && <>, {n.changesRequested} reviewer{n.changesRequested === 1 ? "" : "s"} requested changes</>}
          {n.unresolvedThreads > 0 && <>, {n.unresolvedThreads} unresolved thread{n.unresolvedThreads === 1 ? "" : "s"}</>}.
        </p>
      )}
      <fieldset className="merge-methods">
        <legend className="small muted">Method</legend>
        {all.map((m) => (
          <label key={m} className={`check ${n.methods.includes(m) ? "" : "disabled"}`}>
            <input type="radio" name="native-merge-method" checked={method === m} disabled={!n.methods.includes(m)} onChange={() => (setMethod(m), merge.reset())} />{" "}
            {METHOD_LABEL[m]}
            {!n.methods.includes(m) && why(m) && <span className="muted small"> ({why(m)})</span>}
          </label>
        ))}
      </fieldset>
      {method !== "fast-forward" && (
        <input aria-label="Commit title" value={title} placeholder={defaultTitle(method)} onChange={(e) => setTitle(e.target.value)} />
      )}
      <div className="row-end">
        <span className="muted small spacer">
          Merges exactly {short(n.headSha)} into {n.baseRef} at {short(n.baseSha)}.
        </span>
        <button className="primary" disabled={!n.canMerge || !available || merge.isPending} onClick={() => merge.mutate()}>
          {merge.isPending ? "Merging…" : "Merge"}
        </button>
      </div>
      {n.conflicts && <p className="muted small">The branch conflicts with {n.baseRef}. Merge or rebase it in a checkout and push again.</p>}
      {merge.error && (
        <p className="field-error" role="alert">
          {reason === "head_changed"
            ? `Nothing was merged: new commits were pushed to ${pr.headRef} (now ${short(String(err?.data.actual ?? ""))}). Review them first; the status above is refreshed.`
            : reason === "base_changed" || reason === "stale_ref"
              ? `Nothing was merged: ${n.baseRef} moved meanwhile. The status above is refreshed; check it and merge again.`
              : reason === "merge_blocked"
                ? `Nothing was merged: ${((err?.data.blockers as string[] | undefined) ?? [merge.error.message]).join("; ")}.`
                : `Couldn't merge: ${merge.error.message}`}
        </p>
      )}
    </div>
  );
}
