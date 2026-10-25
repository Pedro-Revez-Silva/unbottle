import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useState } from "react";
import { AppBar } from "../components/AppBar";
import { RepoTabs } from "./Repo";
import { ApiError, api, getCSRF, type RepoAccess, type RepoGrant, type RepoPermission, type WorkspaceMember } from "../lib/api";

// Repository access settings: who decides access (GitHub or Unbottle), Unbottle's grants,
// and whose GitHub credentials copy review work. Everything is enforced by the server;
// this page only shows what the caller may change.
export function RepoAccessPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  const access = useQuery({ queryKey: ["repos", name, "access"], queryFn: () => api.repoAccess(name) });
  const a = access.data;
  return (
    <>
      <AppBar />
      <main className="new-pr repo-access">
        <p className="small">
          <Link to="/">← Home</Link>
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
function Confirm({ name, label, danger, pending, onConfirm }: { name: string; label: string; danger?: boolean; pending: boolean; onConfirm: (typed: string) => void }) {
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
      <button className={danger ? "danger" : "primary"} disabled={typed !== name || pending}>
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
