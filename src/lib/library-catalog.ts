/**
 * Playlist source catalog for Vault filtering. The catalog must survive
 * source-scoped queries, other filters, and Library tab remounts, so it is
 * only replaced from an unscoped/unfiltered server result batch.
 */
import type { DownloadJob, LibraryQuery } from "./downloader";

export type PlaylistSource = {
  id: string;
  title: string;
  loaded: number;
};

/** True when the query does not exclude playlist sources or scope to one. */
export function isPlaylistCatalogQuery(query: LibraryQuery): boolean {
  return !query.source
    && !query.q?.trim()
    && !query.type
    && !query.category
    && !query.channel
    && !query.favorites
    && !query.collection
    && !query.recent;
}

export function playlistSourcesFromJobs(jobs: DownloadJob[]): PlaylistSource[] {
  const sources = new Map<string, PlaylistSource>();
  for (const job of jobs) {
    if (job.kind !== "playlist" || job.files.length === 0) continue;
    const existing = sources.get(job.id);
    if (existing) existing.loaded += job.files.length;
    else sources.set(job.id, { id: job.id, title: job.title, loaded: job.files.length });
  }
  return [...sources.values()];
}
