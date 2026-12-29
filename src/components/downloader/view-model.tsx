/**
 * Shared downloader display types, labels, formatters, and small UI primitives.
 * Compatibility helpers adapt older job records; persistent mutations belong
 * to the hooks/API rather than these presentation helpers.
 */
import { useEffect, useRef, useState, type HTMLAttributes, type ReactNode } from "react";
import { useSortable } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { Activity, Film, GripVertical } from "lucide-react";
import { desktopConnection } from "../../lib/desktop";
import { userFacingMessage } from "../../lib/messages";
import {
  apiBlob, formatBytes,
  type DownloadFile, type DownloadJob, type Inspection, type QueueItem, type Quality,
  type ServiceConnection, type VideoStrategy,
} from "../../lib/downloader";

export type Tab = "queue" | "library" | "settings";
export type Draft = Inspection & {
  selectedQuality: Quality;
  selectedVideoStrategy: VideoStrategy;
  mediaType: "video" | "audio";
  audioFormat: "mp3" | "m4a";
  splitByChapter: boolean;
  audioBitrate: string;
  subtitleLanguage: string;
  subtitleFormat: "vtt" | "srt";
  category: string;
  selectedPlaylistIndexes: number[];
  playlistExpanded: boolean;
};
export type QueueFilter = "all" | "active" | "queued" | "completed";
export type LibraryFilter = "all" | "video" | "audio";
export type QueueRow = { job: DownloadJob; item: QueueItem };

export const clearedQueueItemsKey = "yt-dl-go:cleared-completed-queue-items";
export const libraryLayoutKey = "yt-dl-go:library-layout";

export function queueItemKey({ job, item }: QueueRow): string {
  return `${job.id}:${item.index}`;
}

export const qualityLabels: Record<Quality, string> = {
  best: "Best available",
  "4320": "Up to 4320p (8K)",
  "2160": "Up to 2160p (4K)",
  "1440": "Up to 1440p",
  "1080": "Up to 1080p",
  "720": "Up to 720p",
  "480": "Up to 480p",
};

export const videoStrategyLabels: Record<VideoStrategy, string> = {
  best: "Best quality · automatic",
  compatibility: "Compatibility MP4 · H.264/AAC",
  vp9: "Prefer VP9 · WebM",
  av1: "Prefer AV1 · WebM",
};

export const statusLabels: Record<DownloadJob["status"], string> = {
  queued: "Queued",
  downloading: "Downloading",
  processing: "Converting to MP3",
  paused: "Paused",
  completed: "Completed",
  partial: "Partial",
  failed: "Failed",
  cancelled: "Cancelled",
};

export const panel = "rounded-2xl border border-neutral-800 bg-neutral-900/70";
export const button = "inline-flex min-h-9 items-center justify-center gap-2 rounded-lg border border-neutral-700 bg-neutral-800 px-3 py-2 text-xs font-semibold text-neutral-200 transition-colors hover:border-neutral-600 hover:bg-neutral-700 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-rose-500 disabled:cursor-not-allowed disabled:opacity-50";
export const primaryButton = "inline-flex min-h-10 items-center justify-center gap-2 rounded-lg bg-rose-600 px-4 py-2 text-xs font-bold text-white transition-colors hover:bg-rose-500 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-rose-400 disabled:cursor-not-allowed disabled:opacity-50";
export const field = "w-full min-w-0 rounded-xl border border-neutral-700 bg-neutral-950 px-3.5 py-2.5 text-sm text-neutral-100 outline-none placeholder:text-neutral-400 focus:border-rose-500 focus:ring-1 focus:ring-rose-500";

export function errorMessage(error: unknown): string {
  return error instanceof TypeError
    ? "The app is temporarily unavailable. Retrying automatically."
    : error instanceof Error ? userFacingMessage(error.message) : "Something went wrong. Please try again.";
}

export function notificationAPI(): typeof Notification | null {
  return typeof window !== "undefined" && "Notification" in window ? window.Notification : null;
}

export function terminalNotification(job: DownloadJob): { title: string; body: string } | null {
  const originalError = (job.error || "").trim();
  const error = userFacingMessage(originalError);
  if ((job.status === "failed" || job.status === "partial") && /storage|output|disk|filesystem/i.test(originalError)) {
    return { title: "Download storage error", body: `${job.title}: ${error || "A storage/output error stopped the download."}`.slice(0, 240) };
  }
  if (job.status === "completed") {
    return {
      title: job.kind === "playlist" ? "Batch completed" : "Download completed",
      body: `${job.title} finished successfully.`.slice(0, 240),
    };
  }
  if (job.status === "partial") {
    const count = job.totalCount == null ? `${job.completedCount} files completed` : `${job.completedCount} of ${job.totalCount} files completed`;
    return { title: "Playlist partially completed", body: `${job.title}: ${count}. ${error}`.trim().slice(0, 240) };
  }
  if (job.status === "failed") {
    return { title: "Download failed", body: `${job.title}: ${error || "The download could not be completed."}`.slice(0, 240) };
  }
  return null;
}

export function durationLabel(seconds?: number): string {
  if (!seconds || seconds < 0) return "Duration unavailable";
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const remainder = Math.floor(seconds % 60);
  return hours > 0
    ? `${hours}:${String(minutes).padStart(2, "0")}:${String(remainder).padStart(2, "0")}`
    : `${minutes}:${String(remainder).padStart(2, "0")}`;
}

export function dateLabel(value?: string): string {
  if (!value) return "";
  const parsed = new Date(value);
  return Number.isNaN(parsed.getTime()) ? value : parsed.toLocaleDateString();
}

export const inspectedVideoID = /^[A-Za-z0-9_-]{11}$/;

export function playlistEntries(draft: Draft) {
  return draft.entries ?? draft.items ?? [];
}

export function selectablePlaylistEntries(draft: Draft) {
  return playlistEntries(draft).filter(item =>
    Number.isInteger(item.index) && (item.index ?? 0) > 0 && inspectedVideoID.test(item.id),
  );
}

export function selectedPlaylistEntries(draft: Draft) {
  const selected = new Set(draft.selectedPlaylistIndexes);
  return selectablePlaylistEntries(draft).filter(item => selected.has(item.index!));
}

export function approximateMP3Bytes(draft: Draft): number {
  if (draft.kind !== "playlist" || draft.mediaType !== "audio" || draft.audioFormat !== "mp3") return 0;
  const bitrate = Number.parseInt(draft.audioBitrate, 10);
  if (!Number.isFinite(bitrate) || bitrate <= 0) return 0;
  const seconds = selectedPlaylistEntries(draft).reduce((sum, item) => sum + Math.max(0, item.durationSeconds ?? 0), 0);
  return Math.round(seconds * bitrate * 1000 / 8);
}

export function statusClass(status: DownloadJob["status"]): string {
  if (status === "completed") return "border-emerald-700/60 bg-emerald-950/50 text-emerald-300";
  if (status === "downloading" || status === "processing") return "border-rose-700/60 bg-rose-950/50 text-rose-300";
  if (status === "paused") return "border-amber-700/60 bg-amber-950/50 text-amber-300";
  if (status === "failed" || status === "partial") return "border-red-800/60 bg-red-950/40 text-red-300";
  return "border-neutral-700 bg-neutral-800 text-neutral-300";
}

export function SortableQueueOrderRow({ id, label, detail, children, below, onContextMenu, onKeyDown }: { id: string; label: string; detail?: string; children?: ReactNode; below?: ReactNode } & Pick<HTMLAttributes<HTMLDivElement>, "onContextMenu" | "onKeyDown">) {
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } = useSortable({ id });
  return <div ref={setNodeRef} onContextMenu={onContextMenu} onKeyDown={onKeyDown} style={{ transform: CSS.Transform.toString(transform), transition }} className={`rounded-lg border border-neutral-800 bg-neutral-950/80 p-2 ${isDragging ? "z-20 opacity-70 shadow-xl" : ""}`}>
    <div className="flex items-center gap-2">
      <button type="button" aria-label={`Drag ${label}`} title="Drag to reorder" className="grid size-8 shrink-0 cursor-grab place-items-center rounded-md border border-neutral-800 bg-neutral-900 text-neutral-500 hover:text-neutral-200 active:cursor-grabbing" {...attributes} {...listeners}><GripVertical className="size-4" aria-hidden="true" /></button>
      <div className="min-w-0 flex-1"><p className="truncate text-[11px] font-semibold text-neutral-200">{label}</p>{detail && <p className="mt-0.5 truncate text-[10px] text-neutral-500">{detail}</p>}</div>
      {children}
    </div>
    {below && <div className="mt-2 border-t border-neutral-800 pt-2">{below}</div>}
  </div>;
}

type NearViewportCallback = () => void;
let sharedObserverCtor: typeof IntersectionObserver | null = null;
let sharedObserver: IntersectionObserver | null = null;
const nearViewportCallbacks = new Map<Element, NearViewportCallback>();

// One shared observer for every thumbnail card instead of one observer per card.
function observeNearViewport(element: Element, onVisible: NearViewportCallback): () => void {
  const ObserverCtor = typeof IntersectionObserver === "undefined" ? null : IntersectionObserver;
  if (!ObserverCtor) {
    onVisible();
    return () => {};
  }
  if (sharedObserverCtor !== ObserverCtor || !sharedObserver) {
    sharedObserver?.disconnect();
    nearViewportCallbacks.clear();
    sharedObserverCtor = ObserverCtor;
    sharedObserver = new ObserverCtor(entries => {
      for (const entry of entries) {
        if (!entry.isIntersecting) continue;
        const target = entry.target;
        if (target && nearViewportCallbacks.has(target)) {
          const callback = nearViewportCallbacks.get(target)!;
          nearViewportCallbacks.delete(target);
          sharedObserver?.unobserve?.(target);
          callback();
          continue;
        }
        // Test doubles may deliver entries without a target; resolve the oldest
        // pending card (one observer notification corresponds to one entry).
        const nextPending = nearViewportCallbacks.entries().next();
        if (!nextPending.done) {
          const [pendingTarget, callback] = nextPending.value;
          nearViewportCallbacks.delete(pendingTarget);
          sharedObserver?.unobserve?.(pendingTarget);
          callback();
        }
      }
    }, { rootMargin: "400px 0px" });
  }
  nearViewportCallbacks.set(element, onVisible);
  sharedObserver.observe(element);
  return () => {
    if (nearViewportCallbacks.get(element) === onVisible) nearViewportCallbacks.delete(element);
    sharedObserver?.unobserve?.(element);
  };
}

export function LibraryThumbnail({ connection, jobId, file, audio, className }: { connection: ServiceConnection; jobId: string; file: DownloadFile; audio: boolean; className?: string }) {
  const requestKey = JSON.stringify([connection.base, connection.token, jobId, file.id, file.thumbnailLocalAvailable, file.thumbnailUrl]);
  const [localSource, setLocalSource] = useState<{ requestKey: string; url: string } | null>(null);
  const containerRef = useRef<HTMLDivElement>(null);
  const [nearViewport, setNearViewport] = useState(() => typeof IntersectionObserver === "undefined");
  const source = localSource?.requestKey === requestKey ? localSource.url : file.thumbnailUrl ?? "";
  const [imageState, setImageState] = useState<{ source: string; status: "loaded" | "failed" } | null>(null);
  const imageLoaded = imageState?.source === source && imageState.status === "loaded";
  const imageFailed = imageState?.source === source && imageState.status === "failed";

  useEffect(() => {
    // Remote artwork uses native image lazy loading. Defer authenticated local
    // blob requests as well so thousands of off-screen cards do not fetch at once.
    if (nearViewport || typeof IntersectionObserver === "undefined") return;
    const element = containerRef.current;
    if (!element) return;
    return observeNearViewport(element, () => setNearViewport(true));
  }, [nearViewport, requestKey]);

  useEffect(() => {
    const controller = new AbortController();
    let objectURL = "";
    if (file.thumbnailLocalAvailable && nearViewport) {
      void apiBlob({ base: connection.base, token: connection.token }, `/api/jobs/${encodeURIComponent(jobId)}/thumbnail?fileId=${encodeURIComponent(file.id)}`, {
        signal: controller.signal,
      }).then(blob => {
        if (controller.signal.aborted) return;
        objectURL = URL.createObjectURL(blob);
        setLocalSource({ requestKey, url: objectURL });
      }).catch(() => { /* Remote artwork remains the fallback. */ });
    }
    return () => {
      controller.abort();
      if (objectURL) URL.revokeObjectURL(objectURL);
    };
  }, [connection.base, connection.token, file.id, file.thumbnailLocalAvailable, jobId, requestKey, nearViewport]);

  const mediaClassName = className ?? "aspect-video w-24 shrink-0 rounded-md bg-neutral-900 object-cover";
  return <div ref={containerRef} className="w-full">
    <div className={"relative isolate overflow-hidden " + mediaClassName}>
      <div aria-hidden="true" data-thumbnail-placeholder={imageLoaded ? undefined : "true"} className={`absolute inset-0 grid place-items-center bg-gradient-to-br from-rose-950 via-neutral-800 to-neutral-950 text-rose-200/80 ${source && !imageLoaded && !imageFailed ? "motion-safe:animate-pulse" : ""}`}>
        {audio ? <Activity className="size-8" /> : <Film className="size-8" />}
      </div>
      {source && !imageFailed && <img loading="lazy" src={source} alt="" referrerPolicy="no-referrer" data-local-thumbnail={localSource?.requestKey === requestKey ? "preferred" : undefined}
        onLoad={() => setImageState({ source, status: "loaded" })}
        onError={() => {
          if (localSource?.requestKey === requestKey) {
            // The authenticated local blob could not decode; fall back to the
            // remote artwork URL instead of permanently showing the placeholder.
            URL.revokeObjectURL(localSource.url);
            setLocalSource(null);
            setImageState(null);
            return;
          }
          setImageState({ source, status: "failed" });
        }}
        className={`absolute inset-0 h-full w-full object-cover transition-opacity ${imageLoaded ? "opacity-100" : "opacity-0"}`} />}
    </div>
  </div>;
}

export function durationMetric(job: DownloadJob): string {
  if (job.totalCount === null) return `${job.completedCount} finished`;
  return `${job.completedCount} / ${job.totalCount} files`;
}

/** Prefer recorded queue items; synthesize display rows for older jobs lacking them. */
export function queueItemsFor(job: DownloadJob): QueueItem[] {
  if (job.items?.length) return job.items;
  if (job.kind === "playlist" && job.files.length) {
    return job.files.map((file, index) => {
      const playlistIndex = Number(/^([0-9]+)-/.exec(file.name)?.[1]) || index + 1;
      return {
        index: index + 1,
        playlistIndex,
        videoId: "",
        title: file.title || file.name,
        author: file.author,
        durationSeconds: file.durationSeconds,
        thumbnailUrl: file.thumbnailUrl,
        status: "completed",
        progress: 100,
        downloadedBytes: file.size,
        totalBytes: file.size,
        speedBytesPerSec: 0,
        etaSeconds: 0,
        fileId: file.id,
      };
    });
  }
  return [{
    index: 1,
    title: job.currentItem || job.title,
    status: job.status,
    progress: job.progress,
    downloadedBytes: job.downloadedBytes,
    totalBytes: job.totalBytes,
    speedBytesPerSec: job.speedBytesPerSec,
    etaSeconds: job.etaSeconds,
    error: job.error,
    fileId: job.files.length === 1 ? job.files[0].id : undefined,
  }];
}

export function etaLabel(seconds: number): string {
  if (seconds <= 0) return "Estimating…";
  const minutes = Math.floor(seconds / 60);
  return minutes > 0 ? `${minutes}m ${seconds % 60}s left` : `${seconds}s left`;
}

/** Prefer native bootstrap, then the fixed Vite development API, then the page origin. */
export function builtInServiceConnection(): ServiceConnection {
  const desktop = desktopConnection();
  if (desktop) return desktop;
  // `npm run dev` fixes Vite at port 5173 and runs Go separately at 8080.
  // The packaged executable serves both UI and API from the current origin.
  // Vite preview/custom ports are not a supported connection mode.
  const base = window.location.port === "5173"
    ? "http://127.0.0.1:8080"
    : window.location.origin;
  return { base, token: "" };
}

export { formatBytes };
