import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { api } from "../lib/api";
import { Icon } from "./Icons";

// Repositories the signed-in person can reach on GitHub, read with their own linked GitHub
// account (the OAuth authorization they already gave). Listing registers nothing: each
// repository is added to this workspace only when its row's Add is pressed (POST /api/repos).
// Adding grants nothing: everyone keeps exactly their own GitHub permission on it.
export function GitHubRepoPicker({ installUrl, onClose }: { installUrl?: string; onClose: () => void }) {
  const qc = useQueryClient();
  const [filter, setFilter] = useState("");
  const rawQuery = filter.trim();
  const [debouncedQuery, setDebouncedQuery] = useState("");
  useEffect(() => {
    if (!rawQuery) {
      setDebouncedQuery("");
      return;
    }
    const timer = window.setTimeout(() => setDebouncedQuery(rawQuery), 200);
    return () => window.clearTimeout(timer);
  }, [rawQuery]);
  const list = useInfiniteQuery({
    queryKey: ["github", "repos", ""],
    queryFn: ({ pageParam, signal }) => api.githubRepos(pageParam, undefined, signal),
    initialPageParam: 1,
    getNextPageParam: (last) => last.nextPage || undefined,
    staleTime: 60_000,
    retry: false,
  });
  const search = useInfiniteQuery({
    queryKey: ["github", "repos", debouncedQuery],
    queryFn: ({ pageParam, signal }) => api.githubRepos(pageParam, debouncedQuery, signal),
    initialPageParam: 1,
    getNextPageParam: (last) => last.nextPage || undefined,
    enabled: debouncedQuery.length > 0,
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
  const searching = rawQuery.length > 0;
  const searchPending = searching && (rawQuery !== debouncedQuery || search.isPending);
  const active = searching ? search : list;
  const shown = searching ? (search.data?.pages.flatMap((p) => p.repositories) ?? []) : repos;
  const partial = searching && !!search.data?.pages.some((p) => p.partial);
  const showInput = repos.length > 6 || list.hasNextPage || filter.length > 0;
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
      {!searching && list.error && (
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
                <a className="out-link" href={installUrl} target="_blank" rel="noreferrer" aria-label="Request access for Unbottle's GitHub App ↗">
                  Request access for Unbottle's GitHub App
                  <Icon name="arrow-up-right" size={12} />
                </a>
              </>
            )}{" "}
            You can still add a repository by name below.
          </p>
        </div>
      )}
      {showInput && (
        <input
          type="search"
          value={filter}
          aria-label="Filter your GitHub repositories"
          placeholder="Search your GitHub repositories…"
          onChange={(e) => setFilter(e.target.value)}
        />
      )}
      {searchPending && (
        <p className="muted small" aria-busy="true">
          <span className="spinner" aria-hidden /> Searching your GitHub repositories…
        </p>
      )}
      {searching && !searchPending && search.error && (
        <div className="field-error" role="alert">
          <span>Couldn't search your repositories on GitHub: {search.error.message}</span>
          <button type="button" className="small" onClick={() => search.refetch()} disabled={search.isFetching}>
            {search.isFetching ? "Retrying…" : "Try again"}
          </button>
        </div>
      )}
      {repos.length > 0 && !searchPending && !(searching && search.error) && (
        <ul className="gh-picker-list" aria-label="Your GitHub repositories">
          {shown.map((r) => {
            const busy = add.isPending && add.variables === r.fullName;
            return (
              <li key={r.id}>
                <span className="gh-picker-name" title={r.fullName}>
                  <bdi dir="ltr">{r.fullName}</bdi>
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
          {shown.length === 0 && (
            <li className="muted small">
              {partial
                ? `No match for “${debouncedQuery}” in your first 2,000 GitHub repositories. You can still add it by owner/repo below.`
                : `No GitHub repository matches “${debouncedQuery}”.`}
            </li>
          )}
        </ul>
      )}
      {!searchPending && !(searching && search.error) && active.hasNextPage && (
        <button type="button" className="small" onClick={() => active.fetchNextPage()} disabled={active.isFetchingNextPage}>
          {active.isFetchingNextPage ? "Loading…" : "Load more"}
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
