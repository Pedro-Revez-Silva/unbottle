import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { api } from "../lib/api";

// Repositories the signed-in person can reach on GitHub, read with their own linked GitHub
// account (the OAuth authorization they already gave). Listing registers nothing: each
// repository is added to this workspace only when its row's Add is pressed (POST /api/repos).
// Adding grants nothing: everyone keeps exactly their own GitHub permission on it.
export function GitHubRepoPicker({ installUrl, onClose }: { installUrl?: string; onClose: () => void }) {
  const qc = useQueryClient();
  const [filter, setFilter] = useState("");
  const list = useInfiniteQuery({
    queryKey: ["github", "repos"],
    queryFn: ({ pageParam }) => api.githubRepos(pageParam),
    initialPageParam: 1,
    getNextPageParam: (last) => last.nextPage || undefined,
    staleTime: 60_000,
    retry: false,
  });
  const add = useMutation({
    mutationFn: (fullName: string) => api.addRepo(fullName),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["repos"] });
      qc.invalidateQueries({ queryKey: ["github", "repos"] });
    },
  });
  const repos = list.data?.pages.flatMap((p) => p.repositories) ?? [];
  const f = filter.trim().toLowerCase();
  const shown = f ? repos.filter((r) => r.fullName.toLowerCase().includes(f)) : repos;
  return (
    <div className="gh-picker">
      <div className="row">
        <strong className="small">Your GitHub repositories</strong>
        <span className="spacer" />
        <button type="button" className="link small" onClick={onClose}>
          Close
        </button>
      </div>
      {list.isPending && (
        <p className="muted small" aria-busy="true">
          <span className="spinner" aria-hidden /> Reading your repositories from GitHub…
        </p>
      )}
      {list.error && (
        <div className="field-error" role="alert">
          <span>Couldn't read your repositories from GitHub: {list.error.message}</span>
          <button type="button" className="small" onClick={() => list.refetch()} disabled={list.isFetching}>
            {list.isFetching ? "Retrying…" : "Try again"}
          </button>
        </div>
      )}
      {list.data && repos.length === 0 && (
        <div className="muted small gh-picker-empty">
          <p>GitHub didn't return any repositories for your account.</p>
          <p>
            Check your GitHub organization access: an organization can require an owner to approve Unbottle before its repositories are listed.
            {installUrl && (
              <>
                {" "}
                <a href={installUrl} target="_blank" rel="noreferrer">
                  Request access for Unbottle's GitHub App ↗
                </a>
              </>
            )}{" "}
            You can still add a repository by name below.
          </p>
        </div>
      )}
      {repos.length > 6 && <input type="search" value={filter} aria-label="Filter your GitHub repositories" placeholder="Filter…" onChange={(e) => setFilter(e.target.value)} />}
      {repos.length > 0 && (
        <ul className="gh-picker-list" aria-label="Your GitHub repositories">
          {shown.map((r) => {
            const busy = add.isPending && add.variables === r.fullName;
            return (
              <li key={r.id}>
                <span className="gh-picker-name" title={r.fullName}>
                  {r.fullName}
                </span>
                {r.private && <span className="tag">private</span>}
                <span className="spacer" />
                <span className="muted small">{r.permission}</span>
                {r.registered ? (
                  <span className="muted small">Added</span>
                ) : (
                  <button type="button" className="small" disabled={add.isPending} aria-label={`Add ${r.fullName}`} onClick={() => add.mutate(r.fullName)}>
                    {busy ? "Adding…" : "Add"}
                  </button>
                )}
              </li>
            );
          })}
          {shown.length === 0 && <li className="muted small">No loaded repository matches “{filter}”.</li>}
        </ul>
      )}
      {list.hasNextPage && (
        <button type="button" className="small" onClick={() => list.fetchNextPage()} disabled={list.isFetchingNextPage}>
          {list.isFetchingNextPage ? "Loading…" : "Load more"}
        </button>
      )}
      {add.error && (
        <p className="field-error" role="alert">
          Couldn't add {add.variables}: {add.error.message}
        </p>
      )}
      {list.data && repos.length > 0 && (
        <p className="muted small">
          Only the repositories you add become part of this workspace. Adding one changes no permissions: each person can read, review or change it
          exactly as their own GitHub account allows. Missing an organization's repositories? Check its GitHub organization access.
        </p>
      )}
    </div>
  );
}
