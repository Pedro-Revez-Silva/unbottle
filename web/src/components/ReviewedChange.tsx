import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useRef, useState, type ReactNode } from "react";
import { ApiError, api, type NativeMergeStatus, type PR, type PRChange, type RequiredCheck } from "../lib/api";
import { changesApi } from "../lib/changes";
import { RequiredChecksList, requiredCheckWords, requiredChecksBlocker } from "./RequiredChecks";
import { useRevisionBinding, type RevisionBinding } from "../lib/revisionBinding";
import { short, useKeepOnScreen } from "../lib/util";

function newerSaves(change: PRChange) {
  const n = change.newerSaves;
  if (n === 0) return "The change has moved since this revision.";
  return `${n.toLocaleString()} ${n === 1 ? "save" : "saves"} newer than this revision.`;
}

function useRefreshReview(pr: PR) {
  const qc = useQueryClient();
  return () => {
    qc.invalidateQueries({ queryKey: ["pr", pr.id] });
    qc.invalidateQueries({ queryKey: ["status", pr.id] });
    qc.invalidateQueries({ queryKey: ["prs"] });
    qc.invalidateQueries({ queryKey: ["repos", pr.repo] });
    qc.invalidateQueries({ queryKey: ["changes", pr.repo] });
  };
}

export function ReviewedHead({ pr, change }: { pr: PR; change: PRChange }) {
  const title = useQuery({
    queryKey: ["changes", pr.repo, "change", change.id],
    queryFn: () => changesApi.change(pr.repo, change.id),
    select: (c) => c.title,
    retry: false,
    staleTime: 30_000,
  });
  return (
    <>
      change{" "}
      <Link to="/repos/$name/changes/$change" params={{ name: pr.repo, change: change.id }} className="reviewed-head">
        {title.data ?? change.id}
      </Link>
    </>
  );
}

function closedNote(change: PRChange) {
  if (change.state === "open") return "This review is closed; the change stays open, and asking for its review again reopens it.";
  return `This review is closed, and the change is now ${change.state}.`;
}

type ReviewedChangeProps = { pr: PR; change: PRChange; landed: string | null; canClose: boolean };

export function ReviewedChange({ pr, change, landed, canClose }: ReviewedChangeProps) {
  return (
    <span className="reviewed-change small" aria-label="Reviewed change">
      Reviews change{" "}
      <Link to="/repos/$name/changes/$change" params={{ name: pr.repo, change: change.id }}>
        <code>{change.id}</code>
      </Link>{" "}
      into <code>{change.target}</code>
      {landed ? (
        <>
          , landed as{" "}
          <Link to="/repos/$name/history" params={{ name: pr.repo }} search={{ rev: landed }} className="sha">
            {short(landed)}
          </Link>
        </>
      ) : (
        change.state !== "open" && <> ({change.state})</>
      )}
      {pr.state === "open" && change.moved && <span className="warn"> · {newerSaves(change)}</span>}
      {pr.state === "closed" && <span className="muted"> · {closedNote(change)}</span>}
      {pr.state === "open" && canClose && <CloseReview pr={pr} />}
    </span>
  );
}

function CloseReview({ pr }: { pr: PR }) {
  const [confirming, setConfirming] = useState(false);
  const refresh = useRefreshReview(pr);
  const close = useMutation({ mutationFn: () => api.updatePR(pr.id, { state: "closed" }), onSuccess: refresh });
  if (!confirming)
    return (
      <>
        {" "}
        <button type="button" className="link" onClick={() => (close.reset(), setConfirming(true))}>
          Close review…
        </button>
      </>
    );
  return (
    <span className="close-review" role="group" aria-label="Close this review">
      Close this review? The change stays open.{" "}
      <button type="button" className="danger-btn small" autoFocus disabled={close.isPending} onClick={() => close.mutate()}>
        {close.isPending ? "Closing…" : "Close review"}
      </button>{" "}
      <button type="button" className="link" onClick={() => setConfirming(false)}>
        Cancel
      </button>
      {close.error && (
        <span className="field-error" role="alert">
          {" "}
          Not closed: {close.error.message}
        </span>
      )}
    </span>
  );
}

function landRefusal(e: Error, target: string) {
  if (!(e instanceof ApiError)) return `Couldn't land: ${e.message}`;
  const untouched = `${target} was not changed.`;
  const list = (key: string) => ((e.data[key] as string[] | undefined) ?? []).join(", ");
  switch (e.data.reason) {
    case "conflict":
      return `It conflicts with ${target} in ${list("conflicts") || "some files"}; the change has to be synced and its review updated. ${untouched}`;
    case "nothing_to_land":
      return `${target} already has everything this change does. ${untouched}`;
    case "review_outdated":
      return `The change was saved after this revision; its owner has to update the review first. ${untouched}`;
    case "review_not_ready":
      return `${list("blockers") || e.message}. ${untouched}`;
    case "checks_required":
      return `${checksRefusal(e)} ${untouched}`;
    case "review_changed":
      return `The review changed while it was landing; the page now shows it. Check it, then land again. ${untouched}`;
    case "head_changed":
      return `A newer revision of the review was asked for meanwhile. Review it first. ${untouched}`;
    case "stale_head":
      return `The change was saved again while it was landing. ${untouched}`;
    case "target_moving":
    case "busy":
      return `${target} is busy right now. Try again in a moment. ${untouched}`;
  }
  return `${e.message}. ${untouched}`;
}

export function checksRefusal(e: ApiError) {
  const checks = (e.data.requiredChecks as RequiredCheck[] | undefined) ?? [];
  const unmet = checks.filter((c) => c.state !== "passed");
  if (!unmet.length) return `${e.message}.`;
  return `Its protection rule requires checks that haven't passed: ${unmet.map((c) => `${c.name} ${requiredCheckWords(c)}`).join("; ")}.`;
}

export type StatusCheck = { error: Error | null; checking: boolean; check: () => void };

export function StatusBehind({ pr, status, revision, check }: { pr: PR; status: string; revision: RevisionBinding; check: StatusCheck }) {
  if (!revision.ready || status === revision.bound) return null;
  const pageBehind = !(pr.revisions ?? []).some((r) => r.headSha === status);
  if (pageBehind)
    return (
      <p className="muted small status-behind">
        The status is for {short(status)}, a newer revision than this page shows ({short(revision.bound!)}). Press Refresh at the top of the page to load it.
      </p>
    );
  return (
    <p className="muted small status-behind">
      The status is for {short(status)}, an earlier revision than the one shown ({short(revision.bound!)}).
      {check.error && ` It couldn't be refreshed: ${check.error.message}.`}{" "}
      <button type="button" className="link" disabled={check.checking} onClick={check.check}>
        {check.checking ? "Checking…" : "Check again"}
      </button>
    </p>
  );
}

type LandProps = { pr: PR; change: PRChange; n: NativeMergeStatus; shown: string | null; notice: ReactNode; onLanded: (sha: string) => void; onDone: () => void };

export function LandPopover({ pr, change, n, shown, notice, onLanded, onDone }: LandProps) {
  const pop = useRef<HTMLDivElement>(null);
  useKeepOnScreen(pop);
  const refresh = useRefreshReview(pr);
  const revision = useRevisionBinding(pr.headSha, shown, true);
  const statusAgrees = revision.ready && n.headSha === revision.bound;
  const land = useMutation({
    mutationFn: () => api.landReview(pr.id, revision.bound!),
    onSuccess: (a) => {
      onLanded(a.sha);
      refresh();
      onDone();
    },
    onError: (e) => e instanceof ApiError && e.status === 409 && refresh(),
  });
  return (
    <div ref={pop} className="popover merge-pop" id="merge-popover" role="dialog" aria-labelledby="land-review-title">
      <strong id="land-review-title">Land on {change.target}</strong>
      {n.blockers.length === 0 ? (
        <p className="good-text">Ready to land.</p>
      ) : (
        n.blockers.some((b) => !requiredChecksBlocker(b)) && (
          <ul className="blockers" aria-label="Blocking the land">
            {n.blockers.filter((b) => !requiredChecksBlocker(b)).map((b) => (
              <li key={b}>{b}</li>
            ))}
          </ul>
        )
      )}
      <RequiredChecksList checks={n.requiredChecks} commit={n.headSha} />
      <div className="row-end">
        <span className="muted small spacer">
          {revision.ready ? (
            <>
              Lands {short(revision.bound!)}, the revision shown, through the change queue: one commit on {change.target}'s tip.
            </>
          ) : (
            `Land is available once every changed line of ${short(revision.latest)} is on screen.`
          )}
        </span>
        <button className="primary" disabled={!n.canMerge || !statusAgrees || land.isPending} onClick={() => land.mutate()}>
          {land.isPending ? "Landing…" : `Land on ${change.target}`}
        </button>
      </div>
      {revision.moved && <RevisionMoved what="This confirmation" binding={revision} onConfirm={() => (land.reset(), revision.rebind())} />}
      {notice}
      {revision.ready && n.headSha !== revision.bound && (
        <p className="muted small">
          The status is for {short(n.headSha)}, not the revision shown.{" "}
          <button type="button" className="link" onClick={refresh}>
            Check again
          </button>
        </p>
      )}
      {land.error && (
        <p className="field-error" role="alert">
          Not landed. {landRefusal(land.error, change.target)}
        </p>
      )}
    </div>
  );
}

export function RevisionMoved({ what, binding, onConfirm }: { what: string; binding: RevisionBinding; onConfirm: () => void }) {
  const latest = short(binding.latest);
  return (
    <div className="revision-moved warn small" role="status">
      {what} is for {short(binding.target!)}; the review has moved to {latest}.{" "}
      <button type="button" className="small" disabled={!binding.newerShown} onClick={onConfirm}>
        {binding.newerShown ? `Continue with ${latest}` : `Loading ${latest}…`}
      </button>
    </div>
  );
}
