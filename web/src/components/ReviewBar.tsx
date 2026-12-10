import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { ApiError, api, owns, type Check, type Comment, type NativeMergeMethod, type NativeMergeStatus, type PR, type Status } from "../lib/api";
import { short, useFocusDialog, useKeepOnScreen } from "../lib/util";
import { useRevisionBinding, type ContentProblem, type RevisionBinding, type ShownContent } from "../lib/revisionBinding";
import { LandPopover, ReviewedChange, RevisionMoved, StatusBehind, type StatusCheck } from "./ReviewedChange";
import { ChecksList } from "./Checks";
import { Icon, type IconName } from "./Icons";
import { RefusedChecks, RequiredChecksList, refusedBlockers, requiredChecksBlocker } from "./RequiredChecks";

type Verdict = "COMMENT" | "APPROVE" | "REQUEST_CHANGES";
type Draft = { body: string; event: Verdict };
const emptyDraft: Draft = { body: "", event: "COMMENT" };

type ReviewBarProps = { pr: PR; me: number; comments: Comment[]; canMerge: boolean; content: ShownContent; onUnresolved: () => void };

export function ReviewBar({ pr, me, comments, canMerge, content, onUnresolved }: ReviewBarProps) {
  const shown = content.head;
  const status = useQuery({ queryKey: ["status", pr.id], queryFn: () => api.status(pr.id), refetchInterval: (q) => (q.state.data?.checkSummary.pending ? 15_000 : false) });
  const [open, setOpen] = useState<Pop | null>(null);
  const [landed, setLanded] = useState<string | null>(null);
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const verdictRevision = useRevisionBinding(pr.headSha, shown, false);
  const acting = open === "review" || open === "merge";
  const problem = content.problem && <ContentProblemNote problem={content.problem} />;
  const { wantLines } = content;
  useEffect(() => {
    wantLines(acting);
    return () => wantLines(false);
  }, [acting, wantLines]);
  const startVerdict = () => {
    if (open === "review") return;
    if (draft.body === emptyDraft.body && draft.event === emptyDraft.event) verdictRevision.clear();
    verdictRevision.start();
  };
  const pending = comments.filter((c) => c.pending && owns(me, c.authorId)).length;
  const st = status.data;
  const statusCheck: StatusCheck = { error: status.error, checking: status.isFetching, check: () => void status.refetch() };

  const checkSt = st && content.revision && st.headSha === content.revision ? st : undefined;
  const canReview = pr.state === "open";
  const offersMerge = pr.state === "open" && canMerge && (pr.githubNumber > 0 || !!st?.native);
  const reviewShown = canReview && open === "review";
  const mergeShown = offersMerge && open === "merge" && !!st;
  const ref = useRef<HTMLDivElement>(null);
  const triggers = useRef<Partial<Record<Pop, HTMLButtonElement | null>>>({});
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
      <span className="rb-status">
        {pr.state === "merged" && <span className="state state-merged">Merged</span>}
        {checkSt && checkSt.checks.length > 0 && (
          <span className="popover-anchor">
            <button
              ref={(b) => void (triggers.current.checks = b)}
              className={`pill checks-pill ${checkTone(checkSt)}`}
              aria-expanded={open === "checks"}
              aria-controls={open === "checks" ? "checks-popover" : undefined}
              onClick={() => toggle("checks")}
            >
              <Icon name={checkIcon(checkSt)} size={15} />
              <span>
                {checkSt.checkSummary.total > 0 ? (
                  <>
                    {checkSt.checkSummary.passed}/{checkSt.checkSummary.total}
                    <span className="dock-word"> checks</span>
                  </>
                ) : (
                  "no checks on this revision"
                )}
                <span className="dock-word">
                  {checkSt.checkSummary.failed > 0 && ` · ${checkSt.checkSummary.failed} failing`}
                  {checkSt.checkSummary.pending > 0 && ` · ${checkSt.checkSummary.pending} running`}
                  {earlierCount(checkSt) > 0 && ` · ${earlierCount(checkSt)} earlier`}
                </span>
              </span>
            </button>
            {open === "checks" && (
              <ChecksPopover
                checks={checkSt.checks}
                error={checkSt.checksError}
                labelled={pr.githubNumber > 0 || !!pr.githubUrl}
                required={pr.change && checkSt.native ? (checkSt.native.protection?.requiredChecks ?? []) : undefined}
              />
            )}
          </span>
        )}
        {st && st.unresolved > 0 && (
          <button className="pill unresolved-jump" title="Go to the next unresolved thread (u)" onClick={onUnresolved}>
            <Icon name="message-square" size={14} />
            {st.unresolved}
            <span className="dock-word"> unresolved</span>
          </button>
        )}
        {st && <Reviewers st={st} />}
      </span>
      <span className="rb-cta">
        {canReview && (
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
            {reviewShown && (
              <ReviewPopover
                pr={pr}
                me={me}
                pending={pending}
                draft={draft}
                setDraft={setDraft}
                revision={verdictRevision}
                notice={problem}
                onDone={() => {
                  setDraft(emptyDraft);
                  verdictRevision.clear();
                  close(true);
                }}
              />
            )}
          </span>
        )}
        {offersMerge && (
          <span className="popover-anchor">
            <button
              ref={(b) => void (triggers.current.merge = b)}
              className={!pr.change && st?.canMerge && !st.blockers.length ? "merge-btn" : ""}
              aria-expanded={open === "merge"}
              aria-controls={open === "merge" ? "merge-popover" : undefined}
              onClick={() => toggle("merge")}
            >
              {st?.autoMerge?.enabled ? (
                <>
                  <Icon name="timer" size={14} />
                  Auto-merge on
                </>
              ) : pr.change ? "Land…" : "Merge…"}
            </button>
            {mergeShown && st && (st.native ? (pr.change ? <LandPopover pr={pr} change={pr.change} n={st.native} shown={shown} notice={problem} onLanded={setLanded} onDone={() => close(true)} /> : <NativeMergePopover pr={pr} n={st.native} shown={shown} notice={problem} status={statusCheck} onDone={() => close(true)} />) : <MergePopover pr={pr} st={st} shown={shown} notice={problem} status={statusCheck} onDone={() => close(true)} />)}
          </span>
        )}
      </span>
      <div className="rb-notes">
        {pr.change && <ReviewedChange pr={pr} change={pr.change} landed={landed} canClose={canMerge} />}
        {pr.state === "open" && canMerge && !st && status.isError && (
          <p className="status-failed warn small" role="alert">
            Couldn't load the merge status: {status.error.message}. {pr.change ? "Landing" : "Merging"} waits for it.{" "}
            <button type="button" className="small" disabled={statusCheck.checking} onClick={statusCheck.check}>
              {statusCheck.checking ? "Checking…" : "Check again"}
            </button>
          </p>
        )}
        {!(reviewShown || mergeShown) && problem}
      </div>
    </div>
  );
}

function RevisionGate({ revision, what, verb, onConfirm }: { revision: RevisionBinding; what: string; verb: string; onConfirm: () => void }) {
  if (revision.moved) return <RevisionMoved what={what} binding={revision} onConfirm={onConfirm} />;
  if (revision.waiting) return <p className="muted small">{verb} is available once every changed line of {short(revision.latest)} is on screen.</p>;
  return null;
}

function ContentProblemNote({ problem }: { problem: ContentProblem }) {
  return (
    <p className="content-problem warn small" role="alert">
      {problem.message} Reviewing, merging and landing wait until they load.{" "}
      <button type="button" className="small" disabled={problem.retrying} onClick={problem.retry}>
        {problem.retrying ? "Retrying…" : "Retry"}
      </button>
    </p>
  );
}

type Pop = "review" | "checks" | "merge";

function Reviewers({ st }: { st: Status }) {
  if (!st.reviewers.length) return <span className="muted small no-reviews">No reviews yet</span>;
  return (
    <div className="reviewers">
      {st.reviewers.map((r, i) => {
        const verdict = `${r.state.replace("_", " ").toLowerCase()}${r.stale ? " on an older push" : ""}`;
        return (
          <span key={r.authorId ? `user:${r.authorId}` : `external:${i}`} className={`reviewer rv-${r.state.toLowerCase()} ${r.stale ? "stale" : ""}`} title={`${r.user}: ${verdict}`}>
            <span className="reviewer-initial" aria-hidden>
              {r.user.replace(/^@/, "").slice(0, 1).toUpperCase()}
            </span>
            <span className="sr-only">
              {r.user} {verdict}
            </span>
          </span>
        );
      })}
    </div>
  );
}

function checkTone(st: Status) {
  if (st.checkSummary.failed) return "bad";
  if (st.checkSummary.pending) return "running";
  if (!st.checkSummary.total) return "earlier";
  return "good";
}
const earlierCount = (st: Status) => st.checks.filter((c) => !!c.revisionsAgo).length;
function checkIcon(st: Status): IconName {
  return st.checkSummary.failed ? "circle-x" : st.checkSummary.pending ? "circle-dashed" : st.checkSummary.total ? "circle-check" : "circle";
}

function ChecksPopover({ checks, error, labelled, required }: { checks: Check[]; error?: string; labelled: boolean; required?: string[] }) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  useFocusDialog(pop);
  return (
    <div ref={pop} className="popover checks-pop" id="checks-popover" role="dialog" aria-label="Checks" tabIndex={-1}>
      {error && <p className="warn small">{error}</p>}
      <ChecksList checks={checks} unit="revision" labelled={labelled} required={required} />
    </div>
  );
}
const movedRefusal = (what: string, e: Error) =>
  `${what}: the pull request moved to ${short(String((e as ApiError).data.actual ?? ""))} after the version on screen. Check it, then try again.`;

const headMoved = (e: unknown) => e instanceof ApiError && e.data.reason === "head_changed";

type ReviewPopoverProps = { pr: PR; me: number; pending: number; draft: Draft; setDraft: (d: Draft) => void; revision: RevisionBinding; notice: ReactNode; onDone: () => void };

function ReviewPopover({ pr, me, pending, draft, setDraft, revision, notice, onDone }: ReviewPopoverProps) {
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
      <fieldset className="review-verdicts">
        <legend className="sr-only">Review verdict</legend>
        <label className="radio">
          <input type="radio" name="review-verdict" checked={event === "COMMENT"} onChange={() => setEvent("COMMENT")} /> Comment
          <span className="muted small">General feedback without a verdict.</span>
        </label>
        <label className={`radio ${own ? "disabled" : ""}`}>
          <input type="radio" name="review-verdict" disabled={own} checked={event === "APPROVE"} onChange={() => setEvent("APPROVE")} /> Approve
          <span className="muted small">Ready to merge.</span>
        </label>
        <label className={`radio ${own ? "disabled" : ""}`}>
          <input type="radio" name="review-verdict" disabled={own} checked={event === "REQUEST_CHANGES"} onChange={() => setEvent("REQUEST_CHANGES")} /> Request changes
          <span className="muted small">Must be addressed before merging.</span>
        </label>
      </fieldset>
      <div className="row-end">
        <span className="muted small spacer">
          {pending} pending comment{pending === 1 ? "" : "s"} will be published{pr.githubNumber ? "; saved in Unbottle at once, then copied to GitHub" : ""}
        </span>
        <button className="primary" disabled={!revision.ready || submit.isPending} onClick={() => submit.mutate()}>
          {submit.isPending ? "Submitting…" : "Submit review"}
        </button>
      </div>
      {revision.ready && <p className="muted small">Applies to {short(revision.bound!)}, the revision on screen.</p>}
      {revision.waiting && <p className="muted small">Submit is available once every changed line of {short(revision.latest)} is on screen.</p>}
      {revision.moved && <RevisionMoved what="This draft" binding={revision} onConfirm={() => (submit.reset(), revision.rebind())} />}
      {notice}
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

type MergeProps = { pr: PR; shown: string | null; notice: ReactNode; status: StatusCheck; onDone: () => void };

function MergePopover({ pr, st, shown, notice, status, onDone }: MergeProps & { st: Status }) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  useFocusDialog(pop);
  const qc = useQueryClient();
  const [method, setMethod] = useState<"squash" | "merge" | "rebase">("squash");
  const [title, setTitle] = useState(`${pr.title} (#${pr.githubNumber})`);
  const refreshOnMove = (e: Error) => headMoved(e) && qc.invalidateQueries({ queryKey: ["status", pr.id] });
  const merge = useMutation({
    mutationFn: (head: string) => api.merge(pr.id, method, head, method === "squash" ? title : undefined),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["pr", pr.id] });
      qc.invalidateQueries({ queryKey: ["status", pr.id] });
      onDone();
    },
    onError: refreshOnMove,
  });
  const update = useMutation({ mutationFn: () => api.updateBranch(pr.id) });
  const auto = useMutation({
    mutationFn: ({ enabled, head }: { enabled: boolean; head?: string }) => api.setAutoMerge(pr.id, enabled, method, method === "squash" ? title : undefined, head),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["status", pr.id] }),
    onError: refreshOnMove,
  });
  const revision = useRevisionBinding(pr.headSha, shown, true);
  const seen = revision.ready && revision.bound === st.headSha;
  const am = st.autoMerge;
  const behind = st.merge?.mergeableState === "behind";
  return (
    <div ref={pop} className="popover merge-pop" id="merge-popover" role="dialog" aria-label="Merge" tabIndex={-1}>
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
      <fieldset className="merge-methods">
        <legend className="sr-only">Merge method</legend>
        {(["squash", "merge", "rebase"] as const).map((m) => (
          <label key={m} className="check">
            <input type="radio" name="merge-method" checked={method === m} onChange={() => setMethod(m)} /> {m}
          </label>
        ))}
      </fieldset>
      {method === "squash" && <input aria-label="Squash commit title" value={title} onChange={(e) => setTitle(e.target.value)} />}
      {am?.enabled ? (
        <div className="auto-merge on">
          <span>
            Auto-merge ({am.method?.toLowerCase()}) enabled by @{am.enabledBy}. GitHub merges when reviews and checks pass.
          </span>
          <button className="link danger" disabled={auto.isPending} onClick={() => auto.mutate({ enabled: false })}>
            Disable
          </button>
        </div>
      ) : (
        st.blockers.length > 0 && (
          <div className="auto-merge">
            <span className="small">Not ready yet? Let GitHub merge it when requirements are met.</span>
            <button className="small" disabled={auto.isPending || !seen} onClick={() => auto.mutate({ enabled: true, head: revision.bound! })}>
              Enable auto-merge
            </button>
          </div>
        )
      )}
      {auto.error && <p className="warn small">{headMoved(auto.error) ? movedRefusal("Auto-merge wasn't enabled", auto.error) : auto.error.message}</p>}
      <div className="row-end">
        <span className="muted small spacer">Merges exactly {st.headSha.slice(0, 7)}, the head you reviewed.</span>
        <button className={st.blockers.length ? "danger-btn" : "primary"} disabled={!st.canMerge || !seen || merge.isPending} onClick={() => merge.mutate(revision.bound!)}>
          {st.blockers.length ? "Merge anyway" : "Merge"}
        </button>
      </div>
      <RevisionGate revision={revision} what="This merge" verb="Merge" onConfirm={() => (merge.reset(), revision.rebind())} />
      {notice}
      <StatusBehind pr={pr} status={st.headSha} revision={revision} check={status} />
      {!st.canMerge && <p className="muted small">{st.mergeError ? `GitHub's merge state is unknown right now (${st.mergeError}).` : "GitHub won't accept a merge right now."}</p>}
      {st.syncPending + st.syncBlocked > 0 && (
        <p className="muted small">
          {st.syncPending + st.syncBlocked} review change{st.syncPending + st.syncBlocked === 1 ? " is" : "s are"} saved in Unbottle but not on GitHub yet; GitHub's merge rules don't count {st.syncPending + st.syncBlocked === 1 ? "it" : "them"} until synced.
        </p>
      )}
      {merge.error && (
        <p className="field-error" role="alert">
          {headMoved(merge.error) ? movedRefusal("Nothing was merged", merge.error) : `Couldn't merge: ${merge.error.message}`}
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

function NativeMergePopover({ pr, n, shown, notice, status, onDone }: MergeProps & { n: NativeMergeStatus }) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  useFocusDialog(pop);
  const qc = useQueryClient();
  const all: NativeMergeMethod[] = ["merge", "squash", "fast-forward"];
  const [method, setMethod] = useState<NativeMergeMethod>(() => (n.methods.includes("merge") ? "merge" : n.methods[0] ?? "merge"));
  const defaultTitle = (m: NativeMergeMethod) => (m === "squash" ? `${pr.title} (PR #${pr.id})` : `Merge PR #${pr.id}: ${pr.title}`);
  const [title, setTitle] = useState("");
  const revision = useRevisionBinding(pr.headSha, shown, true);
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
        expectedHeadSha: revision.bound!,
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
  const seen = revision.ready && revision.bound === n.headSha;
  const why = (m: NativeMergeMethod) =>
    n.conflicts && m !== "fast-forward"
      ? "conflicts with the base branch"
      : m === "fast-forward" && !n.fastForward
        ? `${n.baseRef} has moved on since this branch started`
        : "";
  const err = merge.error instanceof ApiError ? merge.error : null;
  const reason = err?.data.reason as string | undefined;
  return (
    <div ref={pop} className="popover merge-pop" id="merge-popover" role="dialog" aria-labelledby="native-merge-title" tabIndex={-1}>
      <strong id="native-merge-title">Merge into {n.baseRef}</strong>
      {n.blockers.length === 0 ? (
        <p className="good-text">Ready to merge.</p>
      ) : (
        n.blockers.some((b) => !requiredChecksBlocker(b)) && (
          <ul className="blockers" aria-label="Blocking the merge">
            {n.blockers.filter((b) => !requiredChecksBlocker(b)).map((b) => (
              <li key={b}>{b}</li>
            ))}
          </ul>
        )
      )}
      <RequiredChecksList checks={n.requiredChecks} target={n.baseRef} />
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
        <button className="primary" disabled={!n.canMerge || !available || !seen || merge.isPending} onClick={() => merge.mutate()}>
          {merge.isPending ? "Merging…" : "Merge"}
        </button>
      </div>
      <RevisionGate revision={revision} what="This merge" verb="Merge" onConfirm={() => (merge.reset(), revision.rebind())} />
      {notice}
      <StatusBehind pr={pr} status={n.headSha} revision={revision} check={status} />
      {n.conflicts && <p className="muted small">The branch conflicts with {n.baseRef}. Merge or rebase it in a checkout and push again.</p>}
      {merge.error && (
        <p className="field-error" role="alert">
          {reason === "head_changed"
            ? `Nothing was merged: new commits were pushed to ${pr.headRef} (now ${short(String(err?.data.actual ?? ""))}). Review them first; the status above is refreshed.`
            : reason === "base_changed" || reason === "stale_ref"
              ? `Nothing was merged: ${n.baseRef} moved meanwhile. The status above is refreshed; check it and merge again.`
              : reason === "merge_blocked"
                ? `Nothing was merged: ${refusedBlockers(err!).join("; ")}.`
                : `Couldn't merge: ${merge.error.message}`}
        </p>
      )}
      {merge.error && <RefusedChecks error={merge.error} />}
    </div>
  );
}
