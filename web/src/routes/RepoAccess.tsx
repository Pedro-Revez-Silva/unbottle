import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useState, type ReactNode } from "react";
import { AppBar } from "../components/AppBar";
import { Icon } from "../components/Icons";
import { CopyField, RepoTabs, useRepo } from "./Repo";
import { VisibilityBadge, visibilityWords } from "./Publications";
import { ApiError, api, getCSRF, type RepoAccess, type RepoGrant, type VisibilityPreview, type RepoPermission, type Visibility as VisibilityLevel, type WorkspaceMember } from "../lib/api";
import { endView } from "../lib/identity";
import { short, useTitle } from "../lib/util";

// Repository access settings: who decides access (GitHub or Unbottle), Unbottle's grants,
// and whose GitHub credentials copy review work. Everything is enforced by the server;
// this page only shows what the caller may change.
export function RepoAccessPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  useTitle(`${name} · access · Unbottle`);
  const access = useQuery({ queryKey: ["repos", name, "access"], queryFn: () => api.repoAccess(name) });
  const a = access.data;
  return (
    <>
      <AppBar />
      <main className="new-pr repo-access" id="main-content" tabIndex={-1}>
        <p className="small">
          <Link to="/" className="back-link" aria-label="← Home">
            <Icon name="arrow-left" size={13} />
            Home
          </Link>
        </p>
        <h1>{name} · access</h1>
        <RepoTabs name={name} tab="access" />
        {access.isLoading && <span className="spinner" aria-label="Loading" />}
        {access.error && (
          <div className="empty-card" role="alert">
            <strong>{access.error instanceof ApiError && access.error.status === 404 ? "Repository not found" : "Couldn't load access settings"}</strong>
            <span>
              {access.error instanceof ApiError && access.error.status === 404
                ? "It doesn't exist in this workspace, or you don't have access to it."
                : access.error.message}
            </span>
            {!(access.error instanceof ApiError && access.error.status === 404) && (
              <button onClick={() => access.refetch()} disabled={access.isFetching}>
                {access.isFetching ? "Retrying…" : "Try again"}
              </button>
            )}
          </div>
        )}
        {a && (
          <>
            <Summary a={a} />
            <Visibility name={name} a={a} />
            {a.canAdmin && <Authority name={name} a={a} />}
            {a.canAdmin && a.authority === "local" && <Grants name={name} a={a} />}
            {a.canAdmin && a.github && <Transport name={name} a={a} />}
            {a.native && a.permission !== "read" && <BundleUpload name={name} />}
          </>
        )}
      </main>
    </>
  );
}

function Summary({ a }: { a: RepoAccess }) {
  return (
    <section className="card">
      <p>
        {a.authority === "github" ? (
          <>
            Access follows each person's own <strong>GitHub permissions</strong> on <code>{a.githubRepo}</code>. Linking GitHub is needed to see it.
          </>
        ) : a.native ? (
          <>
            Hosted by Unbottle. Access is granted here by the repository's administrators; no GitHub account is needed.
          </>
        ) : (
          <>
            Access is managed by <strong>Unbottle permissions</strong> granted here; GitHub permissions on <code>{a.githubRepo}</code> no longer decide
            who sees it.
          </>
        )}
      </p>
      <p className="muted small">
        Your permission: <strong>{a.permission}</strong>
        {a.github && (
          <>
            {" "}
            · GitHub copies are sent by {a.transport === "bot" ? <strong>the Unbottle GitHub bot</strong> : <strong>each person's own GitHub account</strong>}
          </>
        )}
        {a.devMode && <> · development mode: every repository is fully accessible to the local user</>}
      </p>
    </section>
  );
}

// Confirm asks for the repository name before a consequential change.
function Confirm({
  name,
  label,
  danger,
  pending,
  blocked,
  onConfirm,
}: {
  name: string;
  label: string;
  danger?: boolean;
  pending: boolean;
  blocked?: boolean;
  onConfirm: (typed: string) => void;
}) {
  const [typed, setTyped] = useState("");
  return (
    <form
      className="row"
      onSubmit={(e) => {
        e.preventDefault();
        if (typed === name) onConfirm(typed);
      }}
    >
      <input value={typed} aria-label={`Type ${name} to confirm`} placeholder={`Type ${name} to confirm`} onChange={(e) => setTyped(e.target.value)} />
      <button className={danger ? "danger" : "primary"} disabled={typed !== name || pending || blocked}>
        {pending ? "Saving…" : label}
      </button>
    </form>
  );
}

function Authority({ name, a }: { name: string; a: RepoAccess }) {
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const to = a.authority === "github" ? "local" : "github";
  const change = useMutation({
    mutationFn: (confirm: string) => api.setAuthority(name, to, confirm),
    onSuccess: () => {
      setOpen(false);
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
  });
  if (a.native) return null;
  return (
    <section className="mt">
      <h2>Who decides access</h2>
      {a.authority === "github" ? (
        <p className="muted">
          Switching to Unbottle permissions makes you its first administrator. Everyone else, including GitHub collaborators, then needs a grant from
          an administrator here. Workspace administrators get no access from their role. GitHub's own permissions, branch protection and required
          reviews still apply on GitHub.
        </p>
      ) : (
        <p className="muted">Switching back removes every Unbottle grant; access follows each person's GitHub permission again.</p>
      )}
      {open ? (
        <Confirm
          name={name}
          danger={to === "github"}
          label={to === "local" ? "Use Unbottle permissions" : "Use GitHub permissions"}
          pending={change.isPending}
          onConfirm={(c) => change.mutate(c)}
        />
      ) : (
        <button onClick={() => setOpen(true)}>{to === "local" ? "Switch to Unbottle permissions…" : "Switch back to GitHub permissions…"}</button>
      )}
      {change.error && (
        <p className="warn" role="alert">
          {change.error.message}
        </p>
      )}
    </section>
  );
}

const reasonOf = (e: unknown) => (e instanceof ApiError ? (e.data.reason as string | undefined) : undefined);

function visibilityRefusal(e: Error) {
  const reason = e instanceof ApiError ? (e.data.reason as string | undefined) : undefined;
  if (reason === "repo_visibility_disabled") return "Nothing changed: repository visibility is turned off on this server.";
  if (reason === "first_publication_changed")
    return "Nothing changed: switching now would publish a different branch or commit than the confirmation named. Check what it shows now and confirm again.";
  if (reason === "public_repos_disabled") return "Nothing changed: public repositories are turned off on this server.";
  if (e instanceof ApiError && e.status === 409) return `Nothing changed: ${e.message}. Reload the page to see its current visibility.`;
  return `Nothing changed: ${e.message}`;
}

const actionWords: Record<VisibilityLevel, string> = {
  private: "Make private",
  workspace: "Make readable by the workspace",
  public: "Make public",
};

function Consequences({ name, preview, at }: { name: string; preview: VisibilityPreview; at: number }) {
  const { level: from, audience, target: to, firstPublication: first } = preview;
  const published = [...preview.published].sort();
  const names = published.length ? (
    <>
      {" "}(
      {published.map((n, i) => (
        <span key={n}>
          {i > 0 && ", "}
          <code className="branch-name">{n}</code>
        </span>
      ))}
      )
    </>
  ) : null;
  const firstPublication = first ? (
    <li>
      <code className="branch-name">{first.branch}</code> is published at <code>{short(first.revision.id)}</code>, with its whole history up to that commit,
      including the names and email addresses of its authors. Other branches stay unpublished until a writer publishes them.
    </li>
  ) : (
    <li>No branch is published yet, because the default branch has no commits. Writers can publish branches once they are pushed.</li>
  );
  const invisible = <li>Unpublished branches and commits, pull requests, changes, comments and media stay invisible to people without a grant.</li>;
  const pushing = <li>Pushing never publishes: writers publish again to show newer commits, and can withdraw a branch.</li>;
  const snapshot = (
    <p className="muted small" data-testid="as-of">
      As of opening this dialog ({new Date(at).toLocaleTimeString()}).{" "}
      {first ? (
        <>
          Switching publishes only <code className="branch-name">{first.branch}</code> at <code>{short(first.revision.id)}</code>; the rest is how things stood
          then.
        </>
      ) : (
        "This is how things stood then."
      )}
    </p>
  );
  return (
    <>
      <Consequence name={name} from={from} audience={audience} to={to} names={names} firstPublication={firstPublication} invisible={invisible} pushing={pushing} />
      {snapshot}
    </>
  );
}

function Consequence({
  name,
  from,
  audience,
  to,
  names,
  firstPublication,
  invisible,
  pushing,
}: {
  name: string;
  from: VisibilityLevel;
  audience: VisibilityLevel;
  to: VisibilityLevel;
  names: ReactNode;
  firstPublication: ReactNode;
  invisible: ReactNode;
  pushing: ReactNode;
}) {
  if (to === "private")
    return (
      <>
        <p>
          Make <strong>{name}</strong> private again? Only people with a grant can then read it.
        </p>
        <ul className="small">
          {from !== audience && (
            <li>
              It is recorded as {visibilityWords[from].toLowerCase()}, but this server doesn't allow that now, so{" "}
              {audience === "workspace" ? "only members of the workspace read its published branches" : "nobody without a grant reads it"} today.
            </li>
          )}
          <li>
            Every publication{names} is removed;{" "}
            {audience === "public"
              ? "people without a grant, inside the workspace or not,"
              : audience === "workspace"
                ? "members of the workspace without a grant"
                : "people without a grant"}{" "}
            lose access from their next request.
          </li>
          <li>What they already cloned or downloaded can't be recalled.</li>
        </ul>
      </>
    );
  if (to === "workspace" && from === "public" && audience !== "public")
    return (
      <>
        <p>
          Record <strong>{name}</strong> as readable by the workspace? It is recorded as public, but public repositories are turned off on this server, so only
          members of the workspace read its published branches now. This keeps it that way when public repositories are turned on again.
        </p>
        <ul className="small">
          <li>Nobody loses access. The publications{names} stay as they are.</li>
        </ul>
      </>
    );
  if (to === "workspace" && from === "public")
    return (
      <>
        <p>
          Make <strong>{name}</strong> readable by the workspace only? Members of the workspace keep reading its published branches; nobody else can.
        </p>
        <ul className="small">
          <li>People outside the workspace, with or without an account, lose access from their next request. The publications{names} stay as they are.</li>
          <li>What they already cloned or downloaded can't be recalled.</li>
        </ul>
      </>
    );
  if (to === "workspace")
    return (
      <>
        <p>
          Make <strong>{name}</strong> readable by the workspace? Every member of the workspace, including people without a grant, can then list it and read and
          clone its published branches.
        </p>
        <ul className="small">
          {firstPublication}
          {invisible}
          {pushing}
        </ul>
      </>
    );
  return (
    <>
      <p>
        Make <strong>{name}</strong> public? Anyone, with or without an account, can then read and clone its published branches, including the names and email
        addresses of the authors and committers of every published commit.
      </p>
      <ul className="small">
        {from === "private" ? firstPublication : <li>The branches published now{names} become public as they are; nothing new is published.</li>}
        <li>Members of the workspace keep their access; people outside it read only the published branches, through its address. Nothing lists or searches public repositories.</li>
        {invisible}
        {pushing}
      </ul>
    </>
  );
}

function Visibility({ name, a }: { name: string; a: RepoAccess }) {
  const qc = useQueryClient();
  const [target, setTarget] = useState<VisibilityLevel>();
  const stored = a.visibility ?? "private";
  const current: VisibilityLevel = !a.visibilityAvailable ? "private" : stored === "public" && !a.publicAvailable ? "workspace" : stored;
  const detail = useRepo(name).data;
  const publicAddress = detail?.view === "full" && detail.visibilityInEffect === "public" && current === "public" ? `${location.origin}/public/repos/${detail.id}` : "";
  const [opening, setOpening] = useState(0);
  const [refusedAt, setRefusedAt] = useState(0);
  const preview = useQuery({
    queryKey: ["visibility-preview", name, target, opening],
    queryFn: ({ signal }) => api.visibilityPreview(name, target!, signal),
    retry: false,
    enabled: !!target,
    staleTime: Infinity,
    gcTime: 0,
    refetchOnWindowFocus: false,
  });
  const change = useMutation({
    mutationFn: ({ to, confirm, seen }: { to: VisibilityLevel; confirm: string; seen: VisibilityPreview }) =>
      api.setVisibility(
        name,
        to,
        confirm,
        { branch: seen.firstPublication?.branch ?? "", revision: seen.firstPublication?.revision.id ?? "" },
      ),
    onSuccess: () => {
      setTarget(undefined);
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
    onError: () => {
      setRefusedAt(Date.now());
      void preview.refetch();
      void qc.invalidateQueries({ queryKey: ["repos", name] });
    },
  });
  const fresh = !!preview.data && !preview.isFetching && !preview.isError && preview.dataUpdatedAt > refusedAt;
  if (target && target === stored) setTarget(undefined);
  const eligible = a.native && a.authority === "local";
  const why = (to: VisibilityLevel) =>
    !a.visibilityAvailable
      ? "Repository visibility is turned off on this server, so every repository is private."
      : to !== "private" && !eligible
        ? "Only repositories hosted by Unbottle with Unbottle permissions can be made readable by the workspace."
        : to === "public" && !a.publicAvailable
          ? "Public repositories are turned off on this server."
          : "";
  const targets = (["workspace", "public", "private"] as const).filter((v) => v !== stored);
  const reasons = [...new Set(targets.map(why).filter(Boolean))];
  return (
    <section className="mt visibility" aria-labelledby="visibility-title">
      <h2 id="visibility-title">Who can read it</h2>
      <p>
        <VisibilityBadge visibility={current} />{" "}
        {current === "private"
          ? "Only people with a grant on this repository can read it."
          : current === "public"
            ? "Anyone, also without an account, can read and clone its published branches, each at the exact commit a writer published. Everything else stays visible only to people with a grant."
            : "Every member of the workspace can list it and read and clone its published branches, each at the exact commit a writer published. Everything else stays visible only to people with a grant."}
      </p>
      {publicAddress && (
        <div className="public-address">
          <CopyField label="Public address" value={publicAddress} />
          {detail?.clone.publicHttp && <CopyField label="Public Git address" value={detail.clone.publicHttp} />}
          <p className="muted small">Anyone can open this address, with or without an account, and read the published branches.</p>
        </div>
      )}
      {stored !== current && (
        <p className="muted small">
          It is recorded as {visibilityWords[stored].toLowerCase()}; that takes effect again when {stored === "public" && a.visibilityAvailable ? "public repositories are" : "repository visibility is"}{" "}
          turned on on this server.
        </p>
      )}
      {a.canAdmin &&
        (target ? (
          <div className="inline-panel visibility-confirm">
            {preview.isPending && <span className="spinner" aria-label="Working out what switching does" />}
            {change.error && (
              <p className="warn" role="alert">
                {visibilityRefusal(change.error)}
                {!fresh && !preview.isError && " Loading what switching does now…"}
              </p>
            )}
            {preview.error && (
              <p className="warn" role="alert">
                {preview.data ? "Couldn't load what switching does now, so nothing can be switched until it loads. " : ""}
                {!(change.error && reasonOf(change.error) === reasonOf(preview.error)) && visibilityRefusal(preview.error)}{" "}
                <button className="link small" onClick={() => void preview.refetch()} disabled={preview.isFetching}>
                  Try again
                </button>
              </p>
            )}
            {preview.data && <Consequences name={name} preview={preview.data} at={preview.dataUpdatedAt} />}
            <Confirm
              name={name}
              danger={target === "private"}
              label={actionWords[target]}
              pending={change.isPending}
              blocked={!fresh}
              onConfirm={(c) => preview.data && change.mutate({ to: target, confirm: c, seen: preview.data })}
            />
            <button className="link small" onClick={() => setTarget(undefined)}>
              Cancel
            </button>
          </div>
        ) : (
          <>
            <div className="row">
              {targets.map((to) => (
                <button key={to} disabled={!!why(to)} aria-describedby={why(to) ? "visibility-why" : undefined} onClick={() => (change.reset(), setRefusedAt(0), setOpening(opening + 1), setTarget(to))}>
                  {actionWords[to]}…
                </button>
              ))}
            </div>
            {reasons.length > 0 && (
              <p className="muted small" id="visibility-why">
                {reasons.join(" ")}
              </p>
            )}
          </>
        ))}
      {a.canAdmin && !target && change.error && (
        <p className="warn" role="alert">
          {visibilityRefusal(change.error)}
        </p>
      )}
    </section>
  );
}

const perms: RepoPermission[] = ["read", "write", "admin"];

function who(m: { name: string; login?: string; email?: string; userId: number }) {
  return m.name || (m.login ? `@${m.login}` : "") || m.email || `user ${m.userId}`;
}

function Grants({ name, a }: { name: string; a: RepoAccess }) {
  const qc = useQueryClient();
  const refresh = () => qc.invalidateQueries({ queryKey: ["repos", name, "access"] });
  const set = useMutation({ mutationFn: ({ uid, p }: { uid: number; p: RepoPermission }) => api.setGrant(name, uid, p), onSuccess: refresh });
  const revoke = useMutation({ mutationFn: (uid: number) => api.revokeGrant(name, uid), onSuccess: refresh });
  const grants = a.grants ?? [];
  const granted = new Set(grants.map((g) => g.userId));
  const candidates = (a.members ?? []).filter((m) => !granted.has(m.userId));
  const error = set.error ?? revoke.error;
  return (
    <section className="mt">
      <h2>People with access</h2>
      <p className="muted small">
        Read: view and review. Write: also open and change PRs and import branches. Admin: also manage access. At least one active administrator
        always remains ({a.activeAdmins ?? 0} now).
      </p>
      <ul className="token-list" aria-label="Grants">
        {grants.map((g) => (
          <GrantRow
            key={g.userId}
            g={g}
            soleAdmin={g.permission === "admin" && g.active && (a.activeAdmins ?? 0) <= 1}
            pending={set.isPending || revoke.isPending}
            onSet={(p) => set.mutate({ uid: g.userId, p })}
            onRevoke={() => revoke.mutate(g.userId)}
          />
        ))}
      </ul>
      <AddGrant candidates={candidates} pending={set.isPending} onAdd={(uid, p) => set.mutate({ uid, p })} />
      {error && (
        <p className="warn" role="alert">
          {error.message}
        </p>
      )}
    </section>
  );
}

// The only active administrator can't be removed (the server refuses it too); appoint
// another administrator first.
function GrantRow({
  g,
  soleAdmin,
  pending,
  onSet,
  onRevoke,
}: {
  g: RepoGrant;
  soleAdmin: boolean;
  pending: boolean;
  onSet: (p: RepoPermission) => void;
  onRevoke: () => void;
}) {
  const hint = `grant-hint-${g.userId}`;
  return (
    <li>
      <span className="grant-who">
        <strong>{who(g)}</strong>
        {g.login && g.name && <span className="muted small"> @{g.login}</span>}
        {!g.active && <span className="tag">not an active member</span>}
        {soleAdmin && (
          <span className="tag" id={hint} title="Give someone else admin before changing or removing this person's access">
            only administrator
          </span>
        )}
      </span>
      <span className="spacer" />
      <select aria-label={`Permission for ${who(g)}`} aria-describedby={soleAdmin ? hint : undefined} value={g.permission} disabled={pending} onChange={(e) => onSet(e.target.value as RepoPermission)}>
        {perms.map((p) => (
          <option key={p}>{p}</option>
        ))}
      </select>
      <button
        className="link danger"
        disabled={pending || soleAdmin}
        aria-describedby={soleAdmin ? hint : undefined}
        title={soleAdmin ? "The only administrator can't be removed. Make someone else an admin first." : undefined}
        onClick={() => confirm(`Remove ${who(g)}'s access?`) && onRevoke()}
      >
        Remove
      </button>
    </li>
  );
}

function AddGrant({ candidates, pending, onAdd }: { candidates: WorkspaceMember[]; pending: boolean; onAdd: (uid: number, p: RepoPermission) => void }) {
  const [uid, setUid] = useState(0);
  const [p, setP] = useState<RepoPermission>("read");
  if (candidates.length === 0) return <p className="muted small">Every active member of the workspace already has access.</p>;
  return (
    <form
      className="row"
      onSubmit={(e) => {
        e.preventDefault();
        if (uid) onAdd(uid, p);
        setUid(0);
      }}
    >
      <select aria-label="Member" value={uid} onChange={(e) => setUid(Number(e.target.value))}>
        <option value={0}>Add a workspace member…</option>
        {candidates.map((m) => (
          <option key={m.userId} value={m.userId}>
            {who(m)}
            {m.email && m.name ? ` (${m.email})` : ""}
          </option>
        ))}
      </select>
      <select aria-label="Permission" value={p} onChange={(e) => setP(e.target.value as RepoPermission)}>
        {perms.map((x) => (
          <option key={x}>{x}</option>
        ))}
      </select>
      <button className="primary" disabled={!uid || pending}>
        Grant
      </button>
    </form>
  );
}

function Transport({ name, a }: { name: string; a: RepoAccess }) {
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const to = a.transport === "bot" ? "user" : "bot";
  const change = useMutation({
    mutationFn: (confirm: string) => api.setTransport(name, to, confirm),
    onSuccess: () => {
      setOpen(false);
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
  });
  return (
    <section className="mt">
      <h2>Copies on GitHub</h2>
      <p className="muted">
        {a.transport === "bot" ? "The Unbottle GitHub bot" : "Each person's own linked GitHub account"} copies PRs, comments and reviews to{" "}
        <code>{a.githubRepo}</code>. The choice never changes who can access the repository, and changes already saved keep the account they were
        saved for.
      </p>
      <ul className="muted small">
        <li>Through the bot, each copy names its Unbottle author. People without a GitHub account can take part.</li>
        <li>
          The bot posts verdicts as comments stating the Unbottle verdict. They <strong>don't count as GitHub approvals</strong> and don't satisfy
          required reviews or branch protection.
        </li>
        <li>Viewed files stay in Unbottle. Merges, suggestion commits and branch updates always use your own GitHub account.</li>
      </ul>
      {open ? (
        <Confirm name={name} label={to === "bot" ? "Send through the bot" : "Send as each person"} pending={change.isPending} onConfirm={(c) => change.mutate(c)} />
      ) : (
        <button onClick={() => setOpen(true)} disabled={to === "bot" && !a.botAvailable} title={to === "bot" && !a.botAvailable ? "The server's GitHub App or bot can't reach this repository" : ""}>
          {to === "bot" ? "Send copies through the bot…" : "Send copies as each person…"}
        </button>
      )}
      {to === "bot" && !a.botAvailable && <p className="muted small">The server's GitHub App isn't installed on this repository.</p>}
      {change.error && (
        <p className="warn" role="alert">
          {change.error.message}
        </p>
      )}
    </section>
  );
}

// BundleUpload imports branches into a repository hosted by Unbottle.
function BundleUpload({ name }: { name: string }) {
  const qc = useQueryClient();
  const [file, setFile] = useState<File | null>(null);
  const upload = useMutation({
    mutationFn: async () => {
      const res = await fetch(`/api/repos/${encodeURIComponent(name)}/bundle`, { method: "POST", headers: { "X-CSRF-Token": getCSRF() }, body: file });
      if (res.status === 401) {
        endView();
        throw new Error("sign in required");
      }
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error ?? res.statusText);
      return data as { branches: string[]; refreshed: number };
    },
    onSuccess: () => qc.invalidateQueries({ queryKey: ["repos"] }),
  });
  return (
    <section className="mt">
      <h2>Import branches</h2>
      <p className="muted small">
        Push with Git to the clone URL on the{" "}
        <Link to="/repos/$name" params={{ name }}>
          Code
        </Link>{" "}
        tab, or create a bundle in your checkout with <code>git bundle create {name}.bundle main my-branch</code> (or run <code>unbottle repo push</code>) and
        upload it. Each branch is updated like a Git push: protection rules apply and branches that moved elsewhere are refused; open PRs pick up new commits.
      </p>
      <form
        className="row"
        onSubmit={(e) => {
          e.preventDefault();
          if (file) upload.mutate();
        }}
      >
        <input type="file" className="file-input" accept=".bundle,application/octet-stream" aria-label="Git bundle" onChange={(e) => (setFile(e.target.files?.[0] ?? null), upload.reset())} />
        <button className="primary" disabled={!file || upload.isPending}>
          {upload.isPending ? "Importing…" : "Import"}
        </button>
      </form>
      {upload.data && (
        <p className="small" role="status">
          Imported {upload.data.branches.join(", ")}; {upload.data.refreshed} open PR{upload.data.refreshed === 1 ? "" : "s"} updated.{" "}
          <Link to="/new" search={{ repo: name }}>
            Open a pull request
          </Link>
        </p>
      )}
      {upload.error && (
        <p className="warn" role="alert">
          {upload.error.message}
        </p>
      )}
    </section>
  );
}
