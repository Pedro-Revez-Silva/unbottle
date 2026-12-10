import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState, type ReactNode } from "react";
import { ApiError, api, type BranchRef, type HistoryCommit, type Publication, type PublishPreview, type Refs, type RepoInfo, type Visibility } from "../lib/api";
import { Icon, type IconName } from "../components/Icons";
import { ago, short } from "../lib/util";

export const visibilityWords: Record<Visibility, string> = {
  private: "Private",
  workspace: "Readable by the workspace",
  public: "Public",
};

const VISIBILITY_ICON: Record<Visibility, IconName> = { private: "lock", workspace: "users", public: "globe" };

export function VisibilityBadge({ visibility, published }: { visibility?: Visibility; published?: boolean }) {
  if (!visibility) return null;
  return (
    <>
      <span className={`tag vis-tag vis-${visibility}`} data-visibility={visibility}>
        <Icon name={VISIBILITY_ICON[visibility]} size={11} strokeWidth={2} />
        {visibilityWords[visibility]}
      </span>
      {published && <span className="tag vis-tag">published view</span>}
    </>
  );
}

const reasonOf = (e: unknown) => (e instanceof ApiError ? (e.data.reason as string | undefined) : undefined);

function names(list: string[]) {
  if (list.length <= 1) return list.join("");
  return `${list.slice(0, -1).join(", ")} and ${list[list.length - 1]}`;
}

export function refusal(r: RepoInfo, e: unknown, branch: string): ReactNode {
  const reason = reasonOf(e);
  const data = e instanceof ApiError ? e.data : {};
  switch (reason) {
    case "publication_conflict":
      return (
        <>
          Nothing changed. Git can't hold both <code>{String(data.conflictsWith)}</code> and <code>{branch}</code> as published branches, because one name is a
          folder of the other. Withdraw <code>{String(data.conflictsWith)}</code> first, then publish <code>{branch}</code>.
        </>
      );
    case "published_commit_missing": {
      const pubs = ((data.publications as string[] | undefined) ?? []).map(String);
      if (pubs.length === 1)
        return (
          <>
            Nothing changed. The published commit of <code>{pubs[0]}</code> is no longer in the repository (someone pruned it), so the published copy can't be
            rebuilt. Withdraw <code>{pubs[0]}</code>, or publish it again at a commit the repository has, then try again.
          </>
        );
      return (
        <>
          Nothing changed. The published commits of <code>{names(pubs)}</code> are no longer in the repository (someone pruned them), so the published copy
          can't be rebuilt, and withdrawing or publishing one of them alone would still need the others. Push those commits back from a clone that has them, or{" "}
          {r.canAdmin ? (
            <Link to="/repos/$name/access" params={{ name: r.name }}>
              make the repository private on the Access page
            </Link>
          ) : (
            "ask an administrator to make the repository private"
          )}
          , which removes every publication; then make it readable again and publish what you need.
        </>
      );
    }
    case "not_workspace_visible":
      return (
        <>
          Nothing changed. This repository is private, so nothing can be published.{" "}
          {r.canAdmin ? (
            <Link to="/repos/$name/access" params={{ name: r.name }}>
              Make it readable by the workspace on the Access page
            </Link>
          ) : (
            "An administrator can make it readable by the workspace on the Access page."
          )}
          .
        </>
      );
    case "repo_visibility_disabled":
      return <>Nothing changed. Publishing is turned off on this server. Ask whoever runs Unbottle to turn on repository visibility.</>;
    case "revision_not_found":
      return (
        <>
          Nothing changed. <code>{branch}</code> no longer exists, so it can't be published.
        </>
      );
    case "not_published":
      return (
        <>
          <code>{branch}</code> isn't published any more; someone withdrew it already.
        </>
      );
  }
  return <>Nothing changed. {e instanceof Error ? e.message : String(e)}</>;
}

export function PublicationStatus({ b }: { b: BranchRef }) {
  if (!b.publication) return <span className="tag pub-tag pub-none">not published</span>;
  return (
    <span className="tag pub-tag pub-yes" title={`Published ${ago(b.publication.publishedAt)}`}>
      published at <code>{short(b.publication.revision.id)}</code>
      {b.publication.moved && <span className="pub-moved"> · branch moved since</span>}
    </span>
  );
}

function CommitLine({ c }: { c: HistoryCommit }) {
  return (
    <li className="pub-commit">
      <span className="pub-subject">{c.subject}</span>
      <span className="muted small">
        {c.authorName} · <time dateTime={c.authorDate}>{new Date(c.authorDate).toLocaleDateString()}</time> · <code>{short(c.sha)}</code>
      </span>
    </li>
  );
}

function asOf(at: number) {
  return new Date(at).toLocaleTimeString();
}

let openings = 0;

export function useOpening() {
  const [opening] = useState(() => ++openings);
  return opening;
}

export function PublishPanel({ r, b, onClose }: { r: RepoInfo; b: BranchRef; onClose: (done?: string) => void }) {
  const qc = useQueryClient();
  const opening = useOpening();
  const preview = useQuery({
    queryKey: ["publish-preview", r.name, b.name, opening],
    queryFn: ({ signal }) => api.publishPreview(r.name, b.name, signal),
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
  });
  const [refused, setRefused] = useState<{ seen: PublishPreview; at: number }>();
  const p = preview.data;
  const publish = useMutation({
    mutationFn: (seen: PublishPreview) => api.publishBranch(r.name, seen.name, seen.revision.id),
    onSuccess: async (_, seen) => {
      await qc.invalidateQueries({ queryKey: ["repos", r.name] });
      onClose(`Published ${seen.name} at ${short(seen.revision.id)}.`);
    },
    onError: (_, seen) => {
      setRefused({ seen, at: Date.now() });
      void preview.refetch();
      void qc.invalidateQueries({ queryKey: ["repos", r.name, "refs"] });
    },
  });
  const readable = p?.becomesReadable;
  const total = readable?.total ?? 0;
  const since = p?.publication?.revision.id;
  const fresh = !!p && !preview.isFetching && !preview.isError && (!refused || preview.dataUpdatedAt > refused.at);
  const ready = fresh && !p.conflictsWith;
  const hidden = readable ? total - readable.commits.length - (readable.oldest ? 1 : 0) : 0;
  const moved = refused && fresh && refused.seen.revision.id !== p.revision.id;
  const label = p ? `${p.publication ? "Publish the latest" : "Publish"} ${p.name}` : `Publish ${b.name}`;
  return (
    <form
      className="inline-panel pub-panel"
      aria-label={label}
      onSubmit={(e) => {
        e.preventDefault();
        if (p && ready) publish.mutate(p);
      }}
      onKeyDown={(e) => e.key === "Escape" && onClose()}
    >
      {moved && (
        <p className="warn" role="alert">
          Nothing was published: <code>{p.name}</code> moved to <code>{short(p.revision.id)}</code> since you opened this. Below is what publishing it now makes
          readable; check it and publish again.
        </p>
      )}
      {publish.error && !moved && (
        <p className="field-error" role="alert">
          {reasonOf(publish.error) === "stale_ref" ? (
            <>
              Nothing was published: <code>{refused?.seen.name}</code> moved since you opened this.
            </>
          ) : (
            refusal(r, publish.error, b.name)
          )}
          {!fresh && !preview.isError && " Loading what publishing does now…"}
        </p>
      )}
      {preview.isPending && <span className="spinner" aria-label="Working out what becomes readable" />}
      {preview.error && (
        <p className="field-error" role="alert">
          {p ? "Couldn't load what publishing does now, so nothing can be published until it loads. " : ""}
          {!(publish.error && reasonOf(publish.error) === reasonOf(preview.error)) && refusal(r, preview.error, b.name)}{" "}
          <button type="button" className="link" onClick={() => void preview.refetch()} disabled={preview.isFetching}>
            Try again
          </button>
        </p>
      )}
      {p && (
        <>
          <p>
            Publish <code className="branch-name">{p.name}</code> at <code>{short(p.revision.id)}</code>?{" "}
            {p.audience === "public" ? "Anyone, with or without an account," : "Every member of the workspace, including people without a grant,"} can then read
            and clone it at exactly this commit; later pushes stay unpublished until someone publishes again.
            {p.level !== p.audience && (
              <> The repository is recorded as {visibilityWords[p.level].toLowerCase()}, which this server doesn't allow now.</>
            )}
          </p>
          <p className="muted small" data-testid="as-of">
            As of opening this dialog ({asOf(preview.dataUpdatedAt)}). Only <code className="branch-name">{p.name}</code> at <code>{short(p.revision.id)}</code> is
            published; the rest is how things stood then.
          </p>
        </>
      )}
      {p?.conflictsWith && (
        <p className="field-error" role="alert">
          Git can't hold both <code>{p.conflictsWith}</code> and <code>{p.name}</code> as published branches, because one name is a folder of the other.
          Withdraw <code>{p.conflictsWith}</code> first, then publish <code>{p.name}</code>.
        </p>
      )}
      {p && readable && (
        <div className="pub-readable" aria-label="What becomes readable">
          {!since && (
            <p>
              The whole history of <code>{p.name}</code> at <code>{short(p.revision.id)}</code> becomes readable: {p.wholeHistory.toLocaleString()} commit
              {p.wholeHistory === 1 ? "" : "s"}
              {p.wholeHistory !== total && <>, of which {total.toLocaleString()} {total === 1 ? "is" : "are"} not readable yet</>}.
            </p>
          )}
          {total === 0 ? (
            <p>No new commits become readable: every commit up to this one is already published through another branch.</p>
          ) : (
            <>
              <p>
                <strong>
                  {total.toLocaleString()} commit{total === 1 ? "" : "s"}
                </strong>{" "}
                become{total === 1 ? "s" : ""} readable{since && <> since the published <code>{short(since)}</code></>}
                {readable.oldest ? ", from the newest to the oldest:" : ":"}
              </p>
              <ul className="pub-commits" aria-label="Commits that become readable">
                {readable.commits.map((c) => (
                  <CommitLine key={c.sha} c={c} />
                ))}
                {hidden > 0 && <li className="muted small pub-gap">… {hidden.toLocaleString()} more …</li>}
                {readable.oldest && <CommitLine c={readable.oldest} />}
              </ul>
            </>
          )}
          <p className="muted small">The names and email addresses of the authors and committers of these commits become readable too.</p>
        </div>
      )}
      <div className="row">
        <button className="primary" disabled={!ready || publish.isPending}>
          {publish.isPending ? "Publishing…" : p ? `Publish ${short(p.revision.id)}` : "Publish"}
        </button>
        <button type="button" className="link" onClick={() => onClose()}>
          Cancel
        </button>
      </div>
    </form>
  );
}

export function WithdrawPanel({ r, name, publication, onClose }: { r: RepoInfo; name: string; publication: Publication; onClose: (done?: string) => void }) {
  const qc = useQueryClient();
  const withdraw = useMutation({
    mutationFn: () => api.withdrawBranch(r.name, name),
    onSuccess: async () => {
      await qc.invalidateQueries({ queryKey: ["repos", r.name] });
      onClose(`Withdrew ${name}.`);
    },
    onError: () => void qc.invalidateQueries({ queryKey: ["repos", r.name, "refs"] }),
  });
  return (
    <form
      className="inline-panel pub-panel"
      aria-label={`Withdraw ${name}`}
      onSubmit={(e) => {
        e.preventDefault();
        withdraw.mutate();
      }}
      onKeyDown={(e) => e.key === "Escape" && onClose()}
    >
      <p>
        Withdraw <code className="branch-name">{name}</code>, published at <code>{short(publication.revision.id)}</code>? People without a grant lose access to it
        from their next request. What they already cloned or downloaded can't be recalled.
      </p>
      <div className="row">
        <button className="danger-btn" disabled={withdraw.isPending}>
          {withdraw.isPending ? "Withdrawing…" : "Withdraw"}
        </button>
        <button type="button" className="link" onClick={() => onClose()}>
          Cancel
        </button>
      </div>
      {withdraw.error && (
        <p className="field-error" role="alert">
          {refusal(r, withdraw.error, name)}
        </p>
      )}
    </form>
  );
}

export function PublishedWithoutBranch({ r, refs, writable }: { r: RepoInfo; refs?: Refs; writable: boolean }) {
  const [open, setOpen] = useState("");
  const [done, setDone] = useState("");
  const list = refs?.publishedWithoutBranch ?? [];
  if (list.length === 0 && !done) return null;
  return (
    <section aria-labelledby="orphans-title" className="pub-orphans">
      <h3 id="orphans-title">Published branches that no longer exist</h3>
      <p className="muted small">These stay readable at their published commit until someone withdraws them.</p>
      {done && (
        <p className="small ok-text" role="status">
          {done}
        </p>
      )}
      {list.length > 0 && <ul className="branch-list" aria-label="Published branches that no longer exist">
        {list.map((p) => (
          <li key={p.name}>
            <div className="branch-row">
              <span className="branch-name">{p.name}</span>
              <span className="tag pub-tag pub-yes">
                published at <code>{short(p.publication.revision.id)}</code>
              </span>
              <span className="muted small">branch deleted</span>
              <span className="spacer" />
              {writable && (
                <button className="small" aria-expanded={open === p.name} onClick={() => setOpen(open === p.name ? "" : p.name)}>
                  Withdraw…
                </button>
              )}
            </div>
            {open === p.name && (
              <WithdrawPanel
                r={r}
                name={p.name}
                publication={p.publication}
                onClose={(msg) => {
                  setOpen("");
                  if (msg) setDone(msg);
                }}
              />
            )}
          </li>
        ))}
      </ul>}
    </section>
  );
}
