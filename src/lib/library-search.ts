/**
 * Client-side Vault search helpers aligned with the server's NFKC/case-folded
 * search text. The loaded-page prefilter must not hide rows the server matched,
 * including chapter titles and compatibility chapterTitle fields.
 */
import type { DownloadJob } from "./downloader";

/** Server limit is 200 UTF-8 bytes for the query string. */
export const maxLibrarySearchLength = 200;
const utf8Encoder = new TextEncoder();

/** Category/channel/source filter values share the server's 200-byte limit. */
export function libraryFilterValueAllowed(value: string): boolean {
  return utf8Encoder.encode(value).length <= maxLibrarySearchLength;
}

export function foldLibraryText(value: string): string {
  return value.normalize("NFKC").toLowerCase().replace(/ß/g, "ss").replace(/ς/g, "σ");
}

export function clampLibrarySearch(value: string): string {
  let bytes = 0;
  let clamped = "";
  for (const codePoint of value) {
    const size = utf8Encoder.encode(codePoint).length;
    if (bytes + size > maxLibrarySearchLength) break;
    clamped += codePoint;
    bytes += size;
  }
  return clamped;
}

export function libraryJobSearchText(job: DownloadJob): string {
  const fileText = job.files.map(file => [
    file.title ?? "",
    file.author ?? "",
    file.category ?? "",
    file.name,
    file.outputName ?? "",
    file.outputRelativePath ?? "",
    file.chapterTitle ?? "",
    ...(file.chapters ?? []).map(chapter => chapter.title),
    file.subtitle?.label ?? "",
    file.subtitle?.languageCode ?? "",
  ].join(" ")).join(" ");
  return foldLibraryText([
    job.title,
    job.url,
    job.category ?? "",
    job.audioFormat ?? "",
    job.subtitleLanguage ?? "",
    fileText,
  ].join(" "));
}

export function libraryJobMatchesQuery(job: DownloadJob, query: string): boolean {
  const folded = foldLibraryText(clampLibrarySearch(query.trim()));
  return !folded || libraryJobSearchText(job).includes(folded);
}
