import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useId, useRef, useState } from "react";
import { ApiError, api, type BranchProtection, type BranchRef, type ProtectionInput, type RepoInfo } from "../lib/api";
import { Icon } from "../components/Icons";
import { ago, short } from "../lib/util";
import { LoadError, RepoShell, exactly, useRefs } from "./Repo";
import { PublicationStatus, PublishPanel, PublishedWithoutBranch, WithdrawPanel } from "./Publications";

const notHosted = new ApiError(404, "not found");

// Branches of a repository. Everyone who can read sees them and their protection; on hosted
// repositories writers create and delete branches and administrators set protection rules.
// GitHub mirrors are read-only here: GitHub manages their branches. The server checks every
// change itself; these controls only follow the viewer's permission.
export function RepoBranchesPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  return (
    <RepoShell name={name} tab="branches">
      {(r) => (r.view === "published" ? <LoadError what="branches" error={notHosted} retry={() => {}} busy={false} /> : <Branches r={r} />)}
    </RepoShell>
  );
}

// Server refusals are lower-case phrases; show them as sentences.
function sentence(msg: string) {
  return msg ? msg[0].toUpperCase() + msg.slice(1) : msg;
}

const reason = (e: unknown) => (e instanceof ApiError ? (e.data.reason as string | undefined) : undefined);

function Branches({ r }: { r: RepoInfo }) {
  const refs = useRefs(r.name, !r.empty);
  const protections = useQuery({ queryKey: ["repos", r.name, "protections"], queryFn: () => api.protections(r.name), enabled: r.native });
  const writable = r.native && r.canWrite;
  const branches = refs.data?.branches ?? [];
  const level = r.visibilityInEffect ?? r.visibility;
  const publishing = level === "workspace" || level === "public";
  return (
    <>
      <section aria-labelledby="branches-title">
        <div className="section-head first">
          <h2 id="branches-title">Branches</h2>
        </div>
        {r.readOnly && (
          <p className="muted small" role="note">
            This mirror's branches are managed on GitHub; the list shows Unbottle's latest fetch.
            {r.githubUrl && (
              <>
                {" "}
                <a className="out-link" href={`${r.githubUrl}/branches`} target="_blank" rel="noopener noreferrer" aria-label="Manage them on GitHub ↗">
                  Manage them on GitHub
                  <Icon name="arrow-up-right" size={12} />
                </a>
              </>
            )}
          </p>
        )}
        {r.native && !r.canWrite && <p className="muted small" role="note">You have read access. Creating and deleting branches needs write access.</p>}
        {r.empty ? (
          <div className="empty-card">
            <strong>No branches yet</strong>
            <Link activeOptions={exactly} to="/repos/$name" params={{ name: r.name }}>
              See how to push the first branch
            </Link>
          </div>
        ) : (
          <>
            {writable && refs.data && <CreateBranch r={r} branches={branches} />}
            {refs.isPending && <span className="spinner" aria-label="Loading branches" />}
            {refs.error && <LoadError what="branches" error={refs.error} retry={() => refs.refetch()} busy={refs.isFetching} />}
            {branches.length > 0 && (
              <ul className="branch-list" aria-label="Branches">
                {branches.map((b) => (
                  <BranchRow
                    key={b.name}
                    r={r}
                    b={b}
                    writable={writable}
                    publishing={publishing}
                    rule={protections.data?.find((p) => p.id === b.protectionId)}
                  />
                ))}
              </ul>
            )}
            {publishing && <PublishedWithoutBranch r={r} refs={refs.data} writable={writable} />}
            {refs.data?.truncated && <p className="muted small">Only the 1000 most recently updated branches are listed.</p>}
          </>
        )}
      </section>
      {r.native && <Rules r={r} rules={protections.data} error={protections.error} retry={() => protections.refetch()} busy={protections.isFetching} />}
    </>
  );
}

function CreateBranch({ r, branches }: { r: RepoInfo; branches: BranchRef[] }) {
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [from, setFrom] = useState(r.defaultBranch);
  const [created, setCreated] = useState("");
  const nameId = useId();
  const errorId = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const source = branches.find((b) => b.name === from) ?? branches[0];
  const trimmed = name.trim();
  const create = useMutation({
    // The new branch starts at the commit shown in the list, even if the source moves meanwhile.
    mutationFn: () => api.createBranch(r.name, trimmed, source.revision.id),
    onSuccess: (b) => {
      setOpen(false);
      setName("");
      setCreated(b.name);
      qc.invalidateQueries({ queryKey: ["repos", r.name] });
      qc.invalidateQueries({ queryKey: ["branches", r.name] });
      requestAnimationFrame(() => trigger.current?.focus());
    },
  });
  const taken = branches.some((b) => b.name === trimmed);
  const problem = taken ? `${trimmed} already exists.` : create.error ? sentence(create.error.message) : "";
  const close = () => {
    setOpen(false);
    create.reset();
    requestAnimationFrame(() => trigger.current?.focus());
  };
  if (!open)
    return (
      <div className="row branch-actions">
        <button ref={trigger} onClick={() => (setOpen(true), setCreated(""))}>
          New branch…
        </button>
        <span className="small ok-text" role="status">
          {created && `Created ${created}.`}
        </span>
      </div>
    );
  return (
    <form
      className="inline-panel branch-actions"
      aria-label="New branch"
      onSubmit={(e) => {
        e.preventDefault();
        if (trimmed && !taken && source) create.mutate();
      }}
      onKeyDown={(e) => e.key === "Escape" && close()}
    >
      <div className="settings-form">
        <label htmlFor={nameId}>Branch name</label>
        <input
          id={nameId}
          autoFocus
          value={name}
          placeholder="e.g. feature/search"
          autoComplete="off"
          spellCheck={false}
          aria-invalid={!!problem || undefined}
          aria-describedby={problem ? errorId : undefined}
          onChange={(e) => (setName(e.target.value), create.reset())}
        />
        <label htmlFor={`${nameId}-from`}>Start from</label>
        <select id={`${nameId}-from`} value={source?.name} onChange={(e) => setFrom(e.target.value)}>
          {branches.map((b) => (
            <option key={b.name} value={b.name}>
              {b.name} ({short(b.revision.id)})
            </option>
          ))}
        </select>
      </div>
      {problem && (
        <p className="field-error" id={errorId} role="alert">
          {problem}
        </p>
      )}
      <div className="row">
        <button className="primary" disabled={!trimmed || taken || !source || create.isPending}>
          {create.isPending ? "Creating…" : "Create branch"}
        </button>
        <button type="button" className="link" onClick={close}>
          Cancel
        </button>
      </div>
    </form>
  );
}

type BranchRowProps = { r: RepoInfo; b: BranchRef; writable: boolean; publishing: boolean; rule?: BranchProtection };

function BranchRow({ r, b, writable, publishing, rule }: BranchRowProps) {
  const [panel, setPanel] = useState<"" | "delete" | "protect" | "publish" | "withdraw">("");
  const [done, setDone] = useState("");
  const pubBtn = useRef<HTMLButtonElement>(null);
  const finish = (msg?: string) => {
    setPanel("");
    if (msg) setDone(msg);
    requestAnimationFrame(() => pubBtn.current?.focus());
  };
  const deleteBtn = useRef<HTMLButtonElement>(null);
  const protectBtn = useRef<HTMLButtonElement>(null);
  const close = (which: "delete" | "protect") => {
    setPanel("");
    requestAnimationFrame(() => (which === "delete" ? deleteBtn : protectBtn).current?.focus());
  };
  const blocked = b.default
    ? "The default branch can't be deleted. Choose another default branch in Settings first."
    : b.protected && !rule?.allowDeletion
      ? "Its protection rule doesn't allow deletion."
      : "";
  const hintId = useId();
  return (
    <li>
      <div className="branch-row">
        <Link activeOptions={exactly} className="branch-name" to="/repos/$name" params={{ name: r.name }} search={{ rev: b.default ? undefined : b.name }}>
          {b.name}
        </Link>
        {b.default && <span className="tag">default</span>}
        {b.protected && (
          <span className="tag" title={rule ? describe(rule) : "Protected"}>
            protected
          </span>
        )}
        <code className="sha muted" title={b.revision.id}>
          {short(b.revision.id)}
        </code>
        {b.updatedAt && <span className="muted small">updated {ago(b.updatedAt)}</span>}
        {publishing && <PublicationStatus b={b} />}
        <span className="spacer" />
        <Link activeOptions={exactly} className="small" to="/repos/$name/history" params={{ name: r.name }} search={{ rev: b.name }} aria-label={`History of ${b.name}`}>
          History
        </Link>
        {publishing && writable && (!b.publication || b.publication.moved) && (
          <button
            ref={pubBtn}
            className="small"
            aria-expanded={panel === "publish"}
            onClick={() => (setDone(""), setPanel(panel === "publish" ? "" : "publish"))}
          >
            {b.publication ? "Publish latest…" : "Publish…"}
          </button>
        )}
        {publishing && writable && b.publication && (
          <button className="small" aria-expanded={panel === "withdraw"} onClick={() => (setDone(""), setPanel(panel === "withdraw" ? "" : "withdraw"))}>
            Withdraw…
          </button>
        )}
        {r.native && r.canAdmin && (
          <button ref={protectBtn} className="small" aria-expanded={panel === "protect"} onClick={() => setPanel(panel === "protect" ? "" : "protect")}>
            {rule ? "Edit protection" : "Protect…"}
          </button>
        )}
        {writable && (
          <button
            ref={deleteBtn}
            className="small"
            aria-expanded={panel === "delete"}
            aria-disabled={!!blocked || undefined}
            aria-describedby={blocked ? hintId : undefined}
            aria-label={`Delete ${b.name}`}
            onClick={() => !blocked && setPanel(panel === "delete" ? "" : "delete")}
          >
            Delete…
          </button>
        )}
      </div>
      {writable && blocked && (
        <span id={hintId} className="sr-only">
          {blocked}
        </span>
      )}
      {done && (
        <p className="small ok-text" role="status">
          {done}
        </p>
      )}
      {panel === "publish" && <PublishPanel r={r} b={b} onClose={finish} />}
      {panel === "withdraw" && b.publication && <WithdrawPanel r={r} name={b.name} publication={b.publication} onClose={finish} />}
      {panel === "delete" && <DeleteBranch r={r} b={b} onClose={() => close("delete")} />}
      {panel === "protect" && (
        <ProtectionForm r={r} rule={rule} pattern={b.name} onClose={() => close("protect")} />
      )}
    </li>
  );
}

// Deleting names the exact commit the person saw. If the branch moved since, nothing is
// deleted and the list refreshes, so nobody deletes work they haven't seen.
function DeleteBranch({ r, b, onClose }: { r: RepoInfo; b: BranchRef; onClose: () => void }) {
  const qc = useQueryClient();
  const [typed, setTyped] = useState("");
  const id = useId();
  // The commit shown when the dialog opened: a refresh behind it must not change what is confirmed.
  const [seen] = useState(b.revision.id);
  const del = useMutation({
    mutationFn: () => api.deleteBranch(r.name, b.name, seen),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["repos", r.name] });
      qc.invalidateQueries({ queryKey: ["branches", r.name] });
    },
    onError: () => qc.invalidateQueries({ queryKey: ["repos", r.name] }),
  });
  const why = reason(del.error);
  const moved = why === "stale_ref";
  return (
    <form
      className="inline-panel"
      aria-label={`Delete ${b.name}`}
      onSubmit={(e) => {
        e.preventDefault();
        if (typed === b.name) del.mutate();
      }}
      onKeyDown={(e) => e.key === "Escape" && onClose()}
    >
      <p>
        Delete <strong className="branch-name">{b.name}</strong> at <code>{short(seen)}</code>? Pull requests from it can't be merged afterwards, and commits
        that no other branch contains are no longer browsable.
      </p>
      <label htmlFor={id} className="small">
        Type <strong>{b.name}</strong> to confirm
      </label>
      <div className="row">
        <input id={id} autoFocus value={typed} onChange={(e) => (setTyped(e.target.value), del.reset())} autoComplete="off" spellCheck={false} />
        <button className="danger-btn" disabled={typed !== b.name || del.isPending || moved}>
          {del.isPending ? "Deleting…" : "Delete branch"}
        </button>
        <button type="button" className="link" onClick={onClose}>
          {moved ? "Close" : "Cancel"}
        </button>
      </div>
      {del.error && (
        <p className="field-error" role="alert">
          {moved
            ? `Nothing was deleted: ${b.name} moved to ${short(String((del.error as ApiError).data.actual ?? ""))} since you opened this. Check the new commits, then delete again if you still mean to.`
            : why === "default_branch"
              ? "Nothing was deleted: it's the default branch. Choose another default branch in Settings first."
              : why === "protected_branch"
                ? "Nothing was deleted: its protection rule doesn't allow deletion."
                : `Couldn't delete: ${sentence(del.error.message)}`}
        </p>
      )}
    </form>
  );
}

function describe(p: BranchProtection) {
  const parts: string[] = [];
  if (p.requirePullRequest) parts.push("changes only through pull requests");
  if (p.requiredApprovals) parts.push(`${p.requiredApprovals} approval${p.requiredApprovals === 1 ? "" : "s"} at the latest commit`);
  if (p.blockOnChangesRequested) parts.push("requested changes block merging");
  if (p.requireResolvedThreads) parts.push("all threads resolved");
  if (p.requiredChecks?.length) parts.push(`checks ${p.requiredChecks.join(", ")} passed`);
  parts.push(p.allowForcePush ? "force pushes allowed" : "no force pushes");
  parts.push(p.allowDeletion ? "can be deleted" : "can't be deleted");
  return parts.join(" · ");
}

const checkNames = (text: string) =>
  text
    .split(/[\s,]+/)
    .map((n) => n.trim())
    .filter(Boolean);

const fresh = (pattern: string): ProtectionInput => ({
  pattern,
  requirePullRequest: true,
  requiredApprovals: 1,
  blockOnChangesRequested: true,
  requireResolvedThreads: false,
  allowForcePush: false,
  allowDeletion: false,
  requiredChecks: [],
});

function Rules({ r, rules, error, retry, busy }: { r: RepoInfo; rules?: BranchProtection[]; error: Error | null; retry: () => void; busy: boolean }) {
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState(0);
  const addBtn = useRef<HTMLButtonElement>(null);
  return (
    <section aria-labelledby="rules-title">
      <div className="section-head">
        <h2 id="rules-title">Branch protection</h2>
        <span className="spacer" />
        {r.canAdmin && !adding && (
          <button ref={addBtn} className="small" onClick={() => setAdding(true)}>
            Add rule…
          </button>
        )}
      </div>
      <p className="muted small">
        Rules apply to Git pushes, branch changes here and pull request merges alike, with no administrator bypass. A pattern is a branch name, or uses{" "}
        <code>*</code> for one path segment (<code>release/*</code>).{!r.canAdmin && " Only administrators change them."}
      </p>
      {adding && (
        <ProtectionForm
          r={r}
          pattern=""
          editablePattern
          onClose={() => {
            setAdding(false);
            requestAnimationFrame(() => addBtn.current?.focus());
          }}
        />
      )}
      {error && <LoadError what="protection rules" error={error} retry={retry} busy={busy} />}
      {rules?.length === 0 && !adding && <p className="muted small">No branch is protected.</p>}
      {!!rules?.length && (
        <ul className="branch-list" aria-label="Protection rules">
          {rules.map((p) => (
            <li key={p.id}>
              <div className="branch-row">
                <code className="branch-name">{p.pattern}</code>
                <span className="muted small rule-summary">{describe(p)}</span>
                <span className="spacer" />
                {r.canAdmin && (
                  <button className="small" aria-expanded={editing === p.id} onClick={() => setEditing(editing === p.id ? 0 : p.id)} aria-label={`Edit rule ${p.pattern}`}>
                    Edit
                  </button>
                )}
              </div>
              {editing === p.id && <ProtectionForm r={r} rule={p} pattern={p.pattern} editablePattern onClose={() => setEditing(0)} />}
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function ProtectionForm({
  r,
  rule,
  pattern,
  editablePattern,
  onClose,
}: {
  r: RepoInfo;
  rule?: BranchProtection;
  pattern: string;
  editablePattern?: boolean;
  onClose: () => void;
}) {
  const qc = useQueryClient();
  const [p, setP] = useState<ProtectionInput>(() => (rule ? { ...rule, requiredChecks: rule.requiredChecks ?? [] } : fresh(pattern)));
  const [checksText, setChecksText] = useState(() => (rule?.requiredChecks ?? []).join(", "));
  const [removing, setRemoving] = useState(false);
  const id = useId();
  const done = () => {
    qc.invalidateQueries({ queryKey: ["repos", r.name] });
    onClose();
  };
  const save = useMutation({
    mutationFn: () => {
      const body: ProtectionInput = {
        pattern: p.pattern.trim(),
        requirePullRequest: p.requirePullRequest,
        requiredApprovals: p.requiredApprovals,
        blockOnChangesRequested: p.blockOnChangesRequested,
        requireResolvedThreads: p.requireResolvedThreads,
        allowForcePush: p.allowForcePush,
        allowDeletion: p.allowDeletion,
        requiredChecks: checkNames(checksText),
      };
      return rule ? api.updateProtection(r.name, rule.id, body) : api.createProtection(r.name, body);
    },
    onSuccess: done,
  });
  const remove = useMutation({ mutationFn: () => api.deleteProtection(r.name, rule!.id), onSuccess: done });
  const set = (patch: Partial<ProtectionInput>) => (setP({ ...p, ...patch }), save.reset());
  const error = save.error ?? remove.error;
  return (
    <form
      className="inline-panel"
      aria-label={rule ? `Protection rule ${rule.pattern}` : "New protection rule"}
      onSubmit={(e) => {
        e.preventDefault();
        if (p.pattern.trim()) save.mutate();
      }}
      onKeyDown={(e) => e.key === "Escape" && onClose()}
    >
      <div className="settings-form">
        <label htmlFor={`${id}-pattern`}>Branch pattern</label>
        <input
          id={`${id}-pattern`}
          value={p.pattern}
          readOnly={!editablePattern}
          autoFocus={editablePattern && !rule}
          placeholder="main or release/*"
          autoComplete="off"
          spellCheck={false}
          onChange={(e) => set({ pattern: e.target.value })}
        />
        <label htmlFor={`${id}-approvals`}>Required approvals</label>
        <input
          id={`${id}-approvals`}
          className="narrow-number"
          type="number"
          min={0}
          max={10}
          inputMode="numeric"
          value={p.requiredApprovals}
          aria-describedby={`${id}-approvals-hint`}
          onChange={(e) => set({ requiredApprovals: Math.max(0, Math.min(10, Math.trunc(Number(e.target.value)) || 0)) })}
        />
        <span />
        <span className="muted small" id={`${id}-approvals-hint`}>
          Approvals by others than the author, on the pull request's latest commit.
        </span>
        <label htmlFor={`${id}-checks`}>Required checks</label>
        <input
          id={`${id}-checks`}
          value={checksText}
          placeholder="tests, lint"
          autoComplete="off"
          spellCheck={false}
          aria-describedby={`${id}-checks-hint`}
          onChange={(e) => (setChecksText(e.target.value), save.reset())}
        />
        <span />
        <span className="muted small" id={`${id}-checks-hint`}>
          Check names, separated by commas, that must have passed on exactly what is merged, landed or pushed. Anyone with write access can report a check.
        </span>
      </div>
      <fieldset className="checks">
        <legend className="sr-only">Rules</legend>
        <label className="check">
          <input type="checkbox" checked={p.requirePullRequest} onChange={(e) => set({ requirePullRequest: e.target.checked })} /> Changes only through
          merged pull requests (no direct pushes)
        </label>
        <label className="check">
          <input type="checkbox" checked={p.blockOnChangesRequested} onChange={(e) => set({ blockOnChangesRequested: e.target.checked })} /> Requested
          changes block merging until that reviewer approves
        </label>
        <label className="check">
          <input type="checkbox" checked={p.requireResolvedThreads} onChange={(e) => set({ requireResolvedThreads: e.target.checked })} /> All comment
          threads resolved before merging
        </label>
        <label className="check">
          <input type="checkbox" checked={p.allowForcePush} onChange={(e) => set({ allowForcePush: e.target.checked })} /> Allow force pushes
        </label>
        <label className="check">
          <input type="checkbox" checked={p.allowDeletion} onChange={(e) => set({ allowDeletion: e.target.checked })} /> Allow deleting the branch
        </label>
      </fieldset>
      <div className="row">
        <button className="primary" disabled={!p.pattern.trim() || save.isPending}>
          {save.isPending ? "Saving…" : rule ? "Save rule" : "Protect"}
        </button>
        <button type="button" className="link" onClick={onClose}>
          Cancel
        </button>
        <span className="spacer" />
        {rule &&
          (removing ? (
            <>
              <span className="small">Remove this rule?</span>
              <button type="button" className="danger-btn small" disabled={remove.isPending} onClick={() => remove.mutate()}>
                {remove.isPending ? "Removing…" : "Remove rule"}
              </button>
              <button type="button" className="link" onClick={() => setRemoving(false)}>
                Keep it
              </button>
            </>
          ) : (
            <button type="button" className="link danger" onClick={() => setRemoving(true)}>
              Remove rule…
            </button>
          ))}
      </div>
      {error && (
        <p className="field-error" role="alert">
          {reason(error) === "exists" ? "A rule with this pattern already exists; edit that one instead." : sentence(error.message)}
        </p>
      )}
    </form>
  );
}

// ---- Settings ----

export function RepoSettingsPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  return (
    <RepoShell name={name} tab="settings">
      {(r) => (r.view === "published" ? <LoadError what="settings" error={notHosted} retry={() => {}} busy={false} /> : <Settings key={r.name} r={r} />)}
    </RepoShell>
  );
}

function Settings({ r }: { r: RepoInfo }) {
  const qc = useQueryClient();
  const refs = useRefs(r.name, r.native && r.canAdmin && !r.empty);
  const [description, setDescription] = useState(r.description);
  const [branch, setBranch] = useState(r.defaultBranch);
  const [saved, setSaved] = useState(false);
  const save = useMutation({
    mutationFn: () =>
      api.updateRepo(r.name, {
        description: description !== r.description ? description : undefined,
        defaultBranch: r.native && branch !== r.defaultBranch ? branch : undefined,
      }),
    onSuccess: (updated) => {
      qc.setQueryData(["repos", r.name, "info"], updated);
      qc.invalidateQueries({ queryKey: ["repos"] });
      setSaved(true);
    },
  });
  const dirty = description !== r.description || (r.native && branch !== r.defaultBranch);
  const branches = refs.data?.branches ?? [];
  const change = () => (setSaved(false), save.reset());
  return (
    <section aria-labelledby="settings-title">
      <h2 id="settings-title">Settings</h2>
      {r.readOnly ? (
        <p className="muted small" role="note">
          This repository mirrors <code>{r.githubOwner}/{r.githubRepo}</code>. Its default branch, branches and their protection are managed on GitHub, so they can't be changed
          here.
          {r.githubUrl && (
            <>
              {" "}
              <a className="out-link" href={`${r.githubUrl}/settings`} target="_blank" rel="noopener noreferrer" aria-label="Open its settings on GitHub ↗">
                Open its settings on GitHub
                <Icon name="arrow-up-right" size={12} />
              </a>
            </>
          )}
        </p>
      ) : null}
      {!r.canAdmin && (
        <p className="muted small" role="note">
          Only the repository's administrators can change these settings.
        </p>
      )}
      <form
        className="settings-form settings-main"
        onSubmit={(e) => {
          e.preventDefault();
          if (dirty) save.mutate();
        }}
      >
        <label htmlFor="repo-description">Description</label>
        <input
          id="repo-description"
          value={description}
          maxLength={1000}
          readOnly={!r.canAdmin}
          placeholder={r.canAdmin ? "What's in this repository?" : "No description"}
          onChange={(e) => (setDescription(e.target.value), change())}
        />
        <label htmlFor="repo-default-branch">Default branch</label>
        {r.native && r.canAdmin && branches.length > 0 ? (
          <select id="repo-default-branch" value={branch} aria-describedby="repo-default-hint" onChange={(e) => (setBranch(e.target.value), change())}>
            {branches.map((b) => (
              <option key={b.name}>{b.name}</option>
            ))}
          </select>
        ) : (
          <input id="repo-default-branch" value={r.defaultBranch || "none yet"} readOnly aria-describedby="repo-default-hint" />
        )}
        <span />
        <span className="muted small" id="repo-default-hint">
          {r.readOnly
            ? "Follows the GitHub repository."
            : r.empty
              ? "The first branch pushed becomes the default."
              : "Opened first when browsing, and the usual base for pull requests."}
        </span>
        {r.canAdmin && (
          <div className="full row">
            <button className="primary" disabled={!dirty || save.isPending}>
              {save.isPending ? "Saving…" : "Save settings"}
            </button>
            <span className="small ok-text" role="status">
              {saved && !dirty ? "Saved." : ""}
            </span>
          </div>
        )}
      </form>
      {save.error && (
        <p className="field-error" role="alert">
          Couldn't save: {sentence(save.error.message)}
        </p>
      )}
      <h2 className="mt">Access</h2>
      <p className="muted small">
        Who can read, write and administer {r.name} is managed on its{" "}
        <Link to="/repos/$name/access" params={{ name: r.name }}>
          Access page
        </Link>
        .
      </p>
    </section>
  );
}
