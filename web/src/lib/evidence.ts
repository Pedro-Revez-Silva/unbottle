import type { Media, MediaList, MediaPlacement } from "./api";

const inOverview = (m: Media) => m.placement?.place === "overview" && m.kind === "compare" && !!m.url && !!m.beforeUrl;

export function withPlacement(list: MediaList | undefined, id: number, placement: MediaPlacement | undefined): MediaList | undefined {
  return list && { ...list, media: list.media.map((m) => (m.id === id ? { ...m, placement } : m)) };
}

export function placedInOverview(media: Media[]) {
  return media.filter(inOverview).sort((a, b) => a.placement!.position - b.placement!.position || a.id - b.id);
}
