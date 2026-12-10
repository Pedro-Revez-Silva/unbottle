import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { api } from "../lib/api";
import { Icon } from "./Icons";

// Shows where this PR sits in a stack, bottom (closest to trunk) first.
export function StackBar({ prId, headSha }: { prId: number; headSha: string }) {
  const stack = useQuery({ queryKey: ["stack", prId, headSha], queryFn: () => api.stack(prId) });
  const st = stack.data;
  if (!st || st.layers.length < 2) return null;
  const cur = st.layers.findIndex((l) => l.current);
  const stale = st.layers[cur]?.needsRebase;
  return (
    <div className="stack-bar">
      <span className="muted small">
        Stack · layer {cur + 1} of {st.layers.length} on <code>{st.trunk}</code>
      </span>
      <ol className="stack-layers" aria-label="Stack layers, bottom first">
        {st.layers.map((l, i) => (
          <li key={l.id} className={`${l.current ? "current" : ""} ${l.state !== "open" ? "closed" : ""}`}>
            <Link to="/prs/$id" params={{ id: String(l.id) }} title={`${l.title}: ${l.headRef} → ${l.baseRef}`} aria-current={l.current ? "page" : undefined}>
              <span className="stack-num">{i + 1}</span>
              <span className="stack-title">{l.title}</span>
              {l.approvals > 0 && (
                <span className="good-text small" role="img" aria-label="approved">
                  <Icon name="check" size={13} />
                </span>
              )}
              {l.changesRequested > 0 && (
                <span className="del small" role="img" aria-label="changes requested">
                  <Icon name="x" size={13} />
                </span>
              )}
              {l.needsRebase && (
                <span className="warn small" role="img" title="The layer below changed; rebase this branch onto it" aria-label="needs rebase">
                  <Icon name="refresh-cw" size={12} />
                </span>
              )}
              {l.state === "merged" && <span className="muted small">merged</span>}
            </Link>
          </li>
        ))}
      </ol>
      {stale && <span className="warn small">The layer below changed since this branch was updated. Rebase it so the diff stays accurate.</span>}
    </div>
  );
}
