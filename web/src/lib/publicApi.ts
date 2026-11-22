import { ApiError, type History, type Refs, type RepoBlob, type RepoInfo, type Tree } from "./api";

type PublicPath = "" | "/refs" | "/tree" | "/blob" | "/history";

export function publicBase(id: string) {
  return `/api/public/repos/${encodeURIComponent(id)}`;
}

async function read<T>(id: string, path: PublicPath, query: Record<string, string | undefined> = {}): Promise<T> {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(query)) if (value !== undefined && value !== "") params.set(key, value);
  const search = params.toString();
  const res = await fetch(`${publicBase(id)}${path}${search ? `?${search}` : ""}`, { credentials: "omit", cache: "no-store" });
  const text = await res.text();
  let data: Record<string, unknown> = {};
  try {
    data = text ? JSON.parse(text) : {};
  } catch {
    data = {};
  }
  if (!res.ok) throw new ApiError(res.status, typeof data.error === "string" ? data.error : res.statusText, data);
  return data as T;
}

export const publicApi = {
  repo: (id: string) => read<RepoInfo>(id, ""),
  refs: (id: string) => read<Refs>(id, "/refs"),
  tree: (id: string, revision: string, path: string) => read<Tree>(id, "/tree", { revision, path }),
  blob: (id: string, revision: string, path: string) => read<RepoBlob>(id, "/blob", { revision, path }),
  history: (id: string, revision: string, path: string, cursor?: string) => read<History>(id, "/history", { revision, path, cursor }),
};
