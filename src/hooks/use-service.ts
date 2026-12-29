/**
 * Service connection, health/settings bootstrap, live job updates, and Vault
 * pagination. Request generations prevent older queries from replacing newer
 * views; loaded media pages and whole-Vault metadata are kept separately.
 */
import { useCallback, useEffect, useRef, useState } from "react";
import { desktopBridge, reportDesktopSmokeStage } from "../lib/desktop";
import { clampLibrarySearch } from "../lib/library-search";
import {
  api, streamServiceEvents,
  type AppSettings, type BuildInfo, type DownloadJob, type JobProgressEvent, type JobProgressItem, type LibraryPageResponse, type LibraryQuery, type QueueItem, type RuntimeSettingSources, type RuntimeSettingValues, type ServiceConnection, type ServiceEvent, type ServiceHealth, type UpdateStatus,
} from "../lib/downloader";
import {
  builtInServiceConnection, errorMessage, notificationAPI, queueItemsFor, terminalNotification,
} from "../components/downloader/view-model";

// The service lists active jobs; keep terminal rows observed in this session
// until an explicit deletion event or the user's Clear completed action.
export function reconcileQueueJobs(previous: DownloadJob[], incoming: DownloadJob[]): DownloadJob[] {
  const ids = new Set(incoming.map(job => job.id));
  return [...incoming, ...previous.filter(job => !ids.has(job.id) && ["completed", "partial", "failed", "cancelled"].includes(job.status))];
}

function mergeQueueItemProgress(item: QueueItem, delta: JobProgressItem): QueueItem {
  const next: QueueItem = {
    ...item,
    index: delta.index,
    status: delta.status ?? item.status,
    progress: delta.progress,
    downloadedBytes: delta.downloadedBytes,
    totalBytes: delta.totalBytes,
    speedBytesPerSec: delta.speedBytesPerSec,
    etaSeconds: delta.etaSeconds,
    waitingToConvert: delta.waitingToConvert ?? false,
  };
  if (delta.error) next.error = delta.error; else delete next.error;
  if (delta.fileId) next.fileId = delta.fileId; else delete next.fileId;
  if (delta.fileIds) next.fileIds = delta.fileIds; else delete next.fileIds;
  return next;
}

// Merge one compact progress delta into the resident job and its updated queue
// item. Files and unrelated items are preserved; unknown jobs are ignored until
// the snapshot or periodic reconciliation restores them.
export function applyJobProgress(jobs: DownloadJob[], progress: JobProgressEvent): DownloadJob[] {
  const jobId = progress.jobId;
  if (!jobId) return jobs;
  const jobIndex = jobs.findIndex(job => job.id === jobId);
  if (jobIndex < 0) return jobs;
  const job = jobs[jobIndex];
  let items = job.items;
  if (items && progress.item) {
    const delta = progress.item;
    const itemIndex = items.findIndex(item => item.index === delta.index);
    if (itemIndex >= 0) {
      const mergedItems = items.slice();
      mergedItems[itemIndex] = mergeQueueItemProgress(items[itemIndex], delta);
      items = mergedItems;
    }
  }
  const updated: DownloadJob = {
    ...job,
    ...(progress.status ? { status: progress.status } : {}),
    progress: progress.progress,
    downloadedBytes: progress.downloadedBytes,
    totalBytes: progress.totalBytes,
    speedBytesPerSec: progress.speedBytesPerSec,
    etaSeconds: progress.etaSeconds,
    ...(progress.activeItemCount !== undefined ? { activeItemCount: progress.activeItemCount } : {}),
    ...(progress.currentItem !== undefined ? { currentItem: progress.currentItem } : {}),
    ...(items ? { items } : {}),
  };
  const next = jobs.slice();
  next[jobIndex] = updated;
  return next;
}

// Preserve locally changed fields while adopting unrelated authoritative updates.
export function mergeSettingsDraft(current: AppSettings, baseline: AppSettings | null, incoming: AppSettings): AppSettings {
  if (!baseline) return incoming;
  const result = { ...incoming };
  for (const key of Object.keys(current) as (keyof AppSettings)[]) {
    if (JSON.stringify(current[key]) !== JSON.stringify(baseline[key])) {
      Object.assign(result, { [key]: current[key] });
    }
  }
  return result;
}

type StorageWarning = { path: string; freeBytes: number; totalBytes: number; freePercent: number };

const fallbackCategories = ["Tech", "Science", "Coding", "Music", "Education", "Gaming", "Podcasts", "Archival", "General"];

function initialLibraryQuery(): LibraryQuery {
  try {
    const sort = window.localStorage.getItem("yt-dl-go:library-sort-v2");
    return { sort: sort === "oldest" || sort === "title" || sort === "size" || sort === "duration" ? sort : "recent" };
  } catch {
    return { sort: "recent" };
  }
}

/** Serialize the server view and its opaque cursor for a 50-file page. */
function libraryPagePath(query: LibraryQuery, cursor?: string): string {
  const params = new URLSearchParams({ limit: "50", sort: query.sort || "recent" });
  const search = query.q ? clampLibrarySearch(query.q) : "";
  if (search) params.set("q", search);
  if (query.type) params.set("type", query.type);
  if (query.category) params.set("category", query.category);
  if (query.channel) params.set("channel", query.channel);
  if (query.favorites) params.set("favorites", "1");
  if (query.collection) params.set("collection", query.collection);
  if (query.playlists) params.set("playlists", "1");
  if (query.source) params.set("source", query.source);
  if (query.recent) params.set("recent", "1");
  if (cursor) params.set("cursor", cursor);
  return `/api/library/files?${params.toString()}`;
}

type ActiveLibraryRefresh = {
  id: number;
  queryVersion: number;
  queryKey: string;
  controller: AbortController;
  dirty: boolean;
  superseded: boolean;
  promise: Promise<DownloadJob[]>;
};

const emptyLibraryPage: LibraryPageResponse = {
  mediaCounts: { video: 0, audio: 0, favorites: 0, playlists: 0 },
  jobs: [], totalJobs: 0, totalFiles: 0, categories: [], channels: [],
  stats: { files: 0, logicalBytes: 0, managedBytes: 0, publishedBytes: 0 },
};

/**
 * Preserve server aggregates and supply defaults for incomplete responses.
 * Fallback facets/storage stats describe only the supplied jobs; missing global
 * media counts remain zero rather than being inferred from a filtered page.
 */
function normalizeLibraryPage(response: Partial<LibraryPageResponse>): LibraryPageResponse {
  const jobs = response.jobs ?? [];
  const categories = response.categories ?? (() => {
    const counts = new Map<string, number>();
    for (const job of jobs) {
      const category = job.category || job.files.find(file => file.category)?.category || "Uncategorized";
      counts.set(category, (counts.get(category) ?? 0) + job.files.length);
    }
    return [...counts].map(([value, count]) => ({ value, count }));
  })();
  const channels = response.channels ?? (() => {
    const counts = new Map<string, number>();
    for (const job of jobs) for (const file of job.files) {
      const channel = file.author?.trim() || "Unknown channel";
      counts.set(channel, (counts.get(channel) ?? 0) + 1);
    }
    return [...counts].map(([value, count]) => ({ value, count }));
  })();
  const stats = response.stats ?? jobs.reduce((total, job) => {
    for (const file of job.files) {
      total.files += 1;
      total.logicalBytes += file.size + (file.subtitle?.size ?? 0);
      if (file.managedAvailable !== false) total.managedBytes += file.size;
      if (file.subtitle?.managedAvailable) total.managedBytes += file.subtitle.size;
      if (file.publishedAvailable !== false && file.outputRelativePath) total.publishedBytes += file.size;
      if (file.subtitle?.publishedAvailable && file.subtitle.outputRelativePath) total.publishedBytes += file.subtitle.size;
    }
    return total;
  }, { ...emptyLibraryPage.stats });
  return {
    ...emptyLibraryPage,
    ...response,
    jobs,
    totalJobs: response.totalJobs ?? jobs.length,
    totalFiles: response.totalFiles ?? jobs.reduce((total, job) => total + job.files.length, 0),
    categories,
    channels,
    stats,
  };
}

const defaultSettings: AppSettings = {
  defaultQuality: "best",
  defaultVideoStrategy: "best",
  allow360pFallback: false,
  maxConcurrentDownloads: 3,
  bandwidthLimitBytesPerSec: 0,
  notificationsEnabled: false,
  downloadLocation: "",
  namingPattern: "{channel} - {title} [{resolution}]",
  subfolderSorting: "channel",
  outputFileMode: "0600",
  outputFolderMode: "0700",
  defaultCategory: "General",
  userCategories: fallbackCategories,
  retention: "never",
  jobTimeout: "none",
  chromePath: "",
  downloadSlots: 4,
};

function hydratedSettings(settings: AppSettings, previous: AppSettings = defaultSettings): AppSettings {
  return {
    ...previous,
    ...settings,
    defaultVideoStrategy: settings.defaultVideoStrategy || "best",
    allow360pFallback: settings.allow360pFallback ?? false,
    maxConcurrentDownloads: settings.maxConcurrentDownloads || 3,
    bandwidthLimitBytesPerSec: settings.bandwidthLimitBytesPerSec ?? 0,
    notificationsEnabled: settings.notificationsEnabled ?? false,
    namingPattern: settings.namingPattern || "{channel} - {title} [{resolution}]",
    subfolderSorting: settings.subfolderSorting || "channel",
    outputFileMode: settings.outputFileMode || "0600",
    outputFolderMode: settings.outputFolderMode || "0700",
    defaultCategory: settings.defaultCategory || "General",
    userCategories: settings.userCategories?.length ? settings.userCategories : previous.userCategories,
    retention: settings.retention || "never",
    jobTimeout: settings.jobTimeout || "none",
    chromePath: settings.chromePath ?? "",
    downloadSlots: settings.downloadSlots || 4,
  };
}

export function useService() {
  const [connection] = useState<ServiceConnection>(builtInServiceConnection);
  const [serviceReady, setServiceReady] = useState(false);
  useEffect(() => {
    if (serviceReady) void desktopBridge()?.UIReady?.();
  }, [serviceReady]);
  const [jobs, setJobs] = useState<DownloadJob[]>([]);
  const [libraryJobs, setLibraryJobs] = useState<DownloadJob[]>([]);
  const [libraryPage, setLibraryPage] = useState<LibraryPageResponse>(emptyLibraryPage);
  const [libraryQuery, setLibraryQueryState] = useState<LibraryQuery>(initialLibraryQuery);
  const [libraryAppliedQuery, setLibraryAppliedQuery] = useState<LibraryQuery>(libraryQuery);
  const [loadingLibraryMore, setLoadingLibraryMore] = useState(false);
  const [settings, setSettings] = useState<AppSettings>(defaultSettings);
  const [committedDownloadLocation, setCommittedDownloadLocation] = useState("");
  const authoritativeSettings = useRef<AppSettings | null>(null);
  const applyServerSettings = useCallback((incoming: AppSettings) => {
    const baseline = authoritativeSettings.current;
    const next = hydratedSettings(incoming);
    authoritativeSettings.current = next;
    setCommittedDownloadLocation(next.downloadLocation);
    setSettings(current => mergeSettingsDraft(current, baseline, next));
  }, []);
  // A successful Save is authoritative even if it normalizes draft fields; it
  // also updates the committed values used by background storage checks.
  const applySavedSettings = useCallback((incoming: AppSettings) => {
    const next = hydratedSettings(incoming);
    authoritativeSettings.current = next;
    setCommittedDownloadLocation(next.downloadLocation);
  }, []);
  const [runtimeSettingSources, setRuntimeSettingSources] = useState<RuntimeSettingSources>({});
  const [runtimeSettingValues, setRuntimeSettingValues] = useState<RuntimeSettingValues>({});
  const [mp3Supported, setMp3Supported] = useState(false);
  const [buildInfo, setBuildInfo] = useState<BuildInfo>({ version: "dev", commit: "unknown", buildDate: "unknown" });
  const [updateStatus, setUpdateStatus] = useState<UpdateStatus | null>(null);
  const [updateError, setUpdateError] = useState("");
  const [checkingUpdates, setCheckingUpdates] = useState(false);
  const [serviceError, setServiceError] = useState("");
  const [storageWarnings, setStorageWarnings] = useState<StorageWarning[]>([]);
  const [pollError, setPollError] = useState("");
  const knownTaskStatuses = useRef<Map<string, Map<number, DownloadJob["status"]>>>(new Map());
  const notificationsEnabledRef = useRef(false);
  const libraryQueryRef = useRef<LibraryQuery>(libraryQuery);
  // Query changes, refreshes, and append-page requests use distinct tokens so a
  // stale load-more response can never discard a newer full refresh.
  const libraryQueryVersion = useRef(0);
  const libraryRefreshSequence = useRef(0);
  const libraryLoadMoreSequence = useRef(0);
  const libraryRefresh = useRef<ActiveLibraryRefresh | null>(null);
  const libraryLoadedPages = useRef(1);
  const skipReadyLibraryRefresh = useRef<number | null>(null);
  const skipInitialSnapshotRefresh = useRef(false);
  const [libraryRefreshing, setLibraryRefreshing] = useState(false);

  const setLibraryQuery = useCallback((query: LibraryQuery) => {
    // Applying the identical default/sort/filter query must not reset an
    // already paginated Library view after the debounce timer expires.
    if (JSON.stringify(libraryQueryRef.current) === JSON.stringify(query)) return;
    libraryLoadedPages.current = 1;
    libraryQueryRef.current = query;
    libraryQueryVersion.current += 1;
    libraryRefreshSequence.current += 1;
    libraryLoadMoreSequence.current += 1;
    const active = libraryRefresh.current;
    if (active) {
      active.superseded = true;
      active.controller.abort();
    }
    setLoadingLibraryMore(false);
    setLibraryQueryState(query);
  }, []);

  // Reload the previously loaded depth, deduplicating job:file identities.
  // Concurrent requests for the same query coalesce into one in-flight refresh
  // plus at most one trailing pass; a query change aborts the stale request.
  const refreshLibrary = useCallback((): Promise<DownloadJob[]> => {
    const query = libraryQueryRef.current;
    const queryVersion = libraryQueryVersion.current;
    const queryKey = JSON.stringify(query);
    const active = libraryRefresh.current;
    if (active && !active.superseded && active.queryVersion === queryVersion && active.queryKey === queryKey) {
      active.dirty = true;
      return active.promise;
    }
    if (active) {
      active.superseded = true;
      active.controller.abort();
    }
    const requestID = ++libraryRefreshSequence.current;
    libraryLoadMoreSequence.current += 1;
    const controller = new AbortController();
    const entry: ActiveLibraryRefresh = {
      id: requestID, queryVersion, queryKey, controller, dirty: false, superseded: false,
      promise: Promise.resolve([]),
    };
    libraryRefresh.current = entry;
    setLibraryRefreshing(true);

    const fetchSnapshot = async (): Promise<DownloadJob[] | null> => {
      const pages = libraryLoadedPages.current;
      const jobs: DownloadJob[] = [];
      const known = new Set<string>();
      let result: LibraryPageResponse | undefined;
      let cursor: string | undefined;
      let loadedPages = 0;
      do {
        const response = await api<LibraryPageResponse>(connection, libraryPagePath(query, cursor), {
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
        });
        if (entry.superseded || requestID !== libraryRefreshSequence.current || queryVersion !== libraryQueryVersion.current || query !== libraryQueryRef.current) return null;
        result = normalizeLibraryPage(response);
        for (const job of result.jobs) {
          const files = job.files.filter(file => {
            const key = job.id + ":" + file.id;
            if (known.has(key)) return false;
            known.add(key);
            return true;
          });
          if (files.length) jobs.push({ ...job, files });
        }
        loadedPages++;
        cursor = result.nextCursor || undefined;
      } while (cursor && loadedPages < pages);
      if (result && !entry.superseded && requestID === libraryRefreshSequence.current && queryVersion === libraryQueryVersion.current && query === libraryQueryRef.current) {
        libraryLoadedPages.current = loadedPages;
        setLoadingLibraryMore(false);
        setLibraryJobs(jobs);
        setLibraryPage(result);
        setLibraryAppliedQuery(query);
        return jobs;
      }
      return null;
    };

    const run = async (): Promise<DownloadJob[]> => {
      let jobs: DownloadJob[] = [];
      try {
        for (;;) {
          entry.dirty = false;
          const result = await fetchSnapshot();
          if (result) jobs = result;
          if (entry.superseded || controller.signal.aborted || queryVersion !== libraryQueryVersion.current || query !== libraryQueryRef.current) break;
          if (!result || !entry.dirty) break;
        }
      } catch (error) {
        if (entry.superseded || controller.signal.aborted) return jobs;
        if (error instanceof DOMException && error.name === "AbortError") return jobs;
        throw error;
      }
      return jobs;
    };

    entry.promise = run().finally(() => {
      if (libraryRefresh.current === entry) {
        libraryRefresh.current = null;
        setLibraryRefreshing(false);
        setLoadingLibraryMore(false);
      }
    });
    return entry.promise;
  }, [connection]);

  // Append one file page only if no refresh superseded it and the query remains
  // current. A refresh in flight cancels append work rather than racing it.
  const loadMoreLibrary = useCallback(async () => {
    const cursor = libraryPage.nextCursor;
    if (!cursor || loadingLibraryMore || libraryRefresh.current !== null) return;
    const query = libraryQueryRef.current;
    const refreshToken = libraryRefreshSequence.current;
    const requestID = ++libraryLoadMoreSequence.current;
    setLoadingLibraryMore(true);
    try {
      const response = await api<LibraryPageResponse>(connection, libraryPagePath(query, cursor), {
        signal: AbortSignal.timeout(10000),
      });
      const result = normalizeLibraryPage(response);
      if (requestID !== libraryLoadMoreSequence.current || refreshToken !== libraryRefreshSequence.current || query !== libraryQueryRef.current) return;
      libraryLoadedPages.current++;
      setLibraryJobs(previous => {
        const known = new Set(previous.flatMap(job => job.files.map(file => job.id + ":" + file.id)));
        const additions = result.jobs.filter(job => {
          const file = job.files[0];
          if (!file) return false;
          const key = job.id + ":" + file.id;
          if (known.has(key)) return false;
          known.add(key);
          return true;
        });
        return [...previous, ...additions];
      });
      setLibraryPage(result);
      setLibraryAppliedQuery(query);
    } finally {
      if (requestID === libraryLoadMoreSequence.current && refreshToken === libraryRefreshSequence.current) {
        setLoadingLibraryMore(false);
      }
    }
  }, [connection, libraryPage.nextCursor, loadingLibraryMore]);

  useEffect(() => {
    if (!serviceReady) return;
    // initialize() already loaded this exact query/page before flipping ready.
    if (skipReadyLibraryRefresh.current !== null && skipReadyLibraryRefresh.current === libraryQueryVersion.current) {
      skipReadyLibraryRefresh.current = null;
      return;
    }
    void refreshLibrary().catch(error => setPollError(errorMessage(error)));
  }, [libraryQuery, refreshLibrary, serviceReady]);

  useEffect(() => {
    notificationsEnabledRef.current = settings.notificationsEnabled;
  }, [settings.notificationsEnabled]);

  async function checkForUpdates() {
    setCheckingUpdates(true);
    setUpdateError("");
    try {
      const status = await api<UpdateStatus>(connection, "/api/update", {
        signal: AbortSignal.timeout(10000),
      });
      setUpdateStatus(status);
    } catch (error) {
      setUpdateError(errorMessage(error));
    } finally {
      setCheckingUpdates(false);
    }
  }

  useEffect(() => {
    const controller = new AbortController();
    let retryTimer: ReturnType<typeof setTimeout>;

    async function initialize() {
      try {
        reportDesktopSmokeStage("health-request");
        const health = await api<ServiceHealth>(connection, "/api/health", {
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
        });
        reportDesktopSmokeStage("health-response");
        if (health.engine !== "native-go" || health.capabilities?.externalBinariesRequired !== false) {
          throw new Error("This app version is incompatible. Please reinstall the latest version.");
        }
        if (!health.ready) {
          reportDesktopSmokeStage("health-not-ready");
          throw new Error(health.missing.length
            ? `The app needs attention: ${health.missing.join(", ")}.`
            : "The app is starting up.");
        }
        setMp3Supported(health.capabilities?.mp3AudioSupported === true);
        setBuildInfo({
          version: health.version || "dev",
          commit: health.commit || "unknown",
          buildDate: health.buildDate || "unknown",
        });
        const initialAppliedQuery = libraryQueryRef.current;
        const [jobResult, libraryResult, settingResult] = await Promise.all([
          api<{ jobs: DownloadJob[] }>(connection, "/api/jobs", {
            signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
          }),
          api<LibraryPageResponse>(connection, libraryPagePath(initialAppliedQuery), {
            signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
          }),
          api<{ settings: AppSettings; sources?: RuntimeSettingSources; effective?: RuntimeSettingValues }>(connection, "/api/settings", {
            signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
          }),
        ]);
        if (controller.signal.aborted) return;
        setJobs(jobResult.jobs);
        setLibraryJobs(libraryResult.jobs);
        setLibraryPage(normalizeLibraryPage(libraryResult));
        setLibraryAppliedQuery(initialAppliedQuery);
        knownTaskStatuses.current = new Map(jobResult.jobs.map(job => [
          job.id, new Map(queueItemsFor(job).map(item => [item.index, item.status])),
        ]));
        applyServerSettings(settingResult.settings);
        setRuntimeSettingSources(settingResult.sources ?? {});
        setRuntimeSettingValues(settingResult.effective ?? {});
        setServiceError("");
        skipReadyLibraryRefresh.current = libraryQueryVersion.current;
        skipInitialSnapshotRefresh.current = true;
        setServiceReady(true);
        void api<UpdateStatus>(connection, "/api/update", {
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
        }).then(status => {
          if (!controller.signal.aborted) setUpdateStatus(status);
        }).catch(() => {
          // Update discovery is advisory and must never affect service readiness.
        });
      } catch (error) {
        if (controller.signal.aborted) return;
        setServiceReady(false);
        setServiceError(errorMessage(error));
        reportDesktopSmokeStage("service-error");
        retryTimer = setTimeout(() => { void initialize(); }, 2500);
      }
    }

    void initialize();
    return () => {
      controller.abort();
      clearTimeout(retryTimer);
    };
  }, [connection, applyServerSettings]);

  useEffect(() => {
    if (!serviceReady) return;
    const controller = new AbortController();
    let reconnectTimer: ReturnType<typeof setTimeout>;

    const mergeLiveJob = (job: DownloadJob) => {
      setJobs(previous => previous.some(item => item.id === job.id)
        ? previous.map(item => item.id === job.id ? job : item)
        : [job, ...previous]);
    };

    const maybeNotifyTerminal = (job: DownloadJob) => {
      const statuses = knownTaskStatuses.current.get(job.id) ?? new Map();
      knownTaskStatuses.current.set(job.id, statuses);
      for (const item of queueItemsFor(job)) {
        const previousStatus = statuses.get(item.index);
        statuses.set(item.index, item.status);
        // Seed initial snapshots silently and avoid repeats on reconnect/polling.
        if (previousStatus === undefined || previousStatus === item.status || !notificationsEnabledRef.current) continue;
        const notification = terminalNotification({
          ...job, kind: "video", title: item.title, status: item.status,
          error: item.error || (job.kind === "video" ? job.error : ""),
        });
        const NotificationAPI = notificationAPI();
        if (!notification || !NotificationAPI || NotificationAPI.permission !== "granted") continue;
        try {
          new NotificationAPI(notification.title, {
            body: notification.body,
            tag: `yt-dl-go:${job.id}:${item.index}:${item.status}`,
          });
        } catch {
          // Notification support is optional; task state remains authoritative.
        }
      }
    };

    const applyLiveEvent = (event: ServiceEvent) => {
      if (controller.signal.aborted) return;
      if (event.type === "snapshot") {
        if (event.jobs) {
          for (const job of event.jobs) maybeNotifyTerminal(job);
          setJobs(previous => reconcileQueueJobs(previous, event.jobs!));
          if (skipInitialSnapshotRefresh.current) {
            skipInitialSnapshotRefresh.current = false;
          } else {
            void refreshLibrary().catch(error => setPollError(errorMessage(error)));
          }
        }
        if (event.settings) {
          applyServerSettings(event.settings);
        }
        if (event.settingsSources) setRuntimeSettingSources(event.settingsSources);
        if (event.settingsEffective) setRuntimeSettingValues(event.settingsEffective);
      } else if (event.type === "job-deleted" && event.jobId) {
        knownTaskStatuses.current.delete(event.jobId);
        setJobs(previous => previous.filter(job => job.id !== event.jobId));
        void refreshLibrary().catch(error => setPollError(errorMessage(error)));
      } else if (event.type === "settings-changed" && event.settings) {
        applyServerSettings(event.settings);
        if (event.settingsSources) setRuntimeSettingSources(event.settingsSources);
        if (event.settingsEffective) setRuntimeSettingValues(event.settingsEffective);
      } else if (event.type === "job-progress" && event.jobProgress) {
        setJobs(previous => applyJobProgress(previous, event.jobProgress!));
      } else if (event.job) {
        maybeNotifyTerminal(event.job);
        mergeLiveJob(event.job);
        if (event.type === "job-file-finalized" || ["completed", "partial", "failed", "cancelled"].includes(event.job.status)) {
          void refreshLibrary().catch(error => setPollError(errorMessage(error)));
        }
      }
      setPollError("");
    };

    async function reconcile() {
      try {
        const [result] = await Promise.all([
          api<{ jobs: DownloadJob[] }>(connection, "/api/jobs", {
            signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]),
          }),
          refreshLibrary(),
        ]);
        if (!controller.signal.aborted) {
          for (const job of result.jobs) maybeNotifyTerminal(job);
          setJobs(previous => reconcileQueueJobs(previous, result.jobs));
        }
      } catch (error) {
        if (!controller.signal.aborted) setPollError(errorMessage(error));
      }
    }

    async function connect() {
      try {
        await streamServiceEvents(connection, applyLiveEvent, controller.signal);
        if (!controller.signal.aborted) throw new Error("Live job updates disconnected.");
      } catch (error) {
        if (controller.signal.aborted) return;
        setPollError(`${errorMessage(error)} Reconnecting…`);
        reconnectTimer = setTimeout(() => { void connect(); }, 1500);
      }
    }

    void connect();
    const reconcileTimer = setInterval(() => { void reconcile(); }, 30000);
    return () => {
      controller.abort();
      clearTimeout(reconnectTimer);
      clearInterval(reconcileTimer);
    };
  }, [connection, refreshLibrary, serviceReady, applyServerSettings]);

  useEffect(() => {
    if (!serviceReady) return;
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    async function checkStorage() {
      try {
        const response = await api<{ warnings: StorageWarning[] }>(connection, "/api/storage", { signal: AbortSignal.any([controller.signal, AbortSignal.timeout(10000)]) });
        if (!controller.signal.aborted) setStorageWarnings(response.warnings ?? []);
      } catch { /* Disk inspection is advisory; keep download controls available. */ }
      if (!controller.signal.aborted) timer = setTimeout(() => void checkStorage(), 10000);
    }
    void checkStorage();
    return () => { controller.abort(); clearTimeout(timer); };
  }, [connection, serviceReady, committedDownloadLocation]);

  return {
    connection,
    serviceReady,
    jobs,
    setJobs,
    libraryJobs,
    setLibraryJobs,
    libraryPage,
    libraryQuery,
    libraryAppliedQuery,
    setLibraryQuery,
    refreshLibrary,
    loadMoreLibrary,
    loadingLibraryMore,
    libraryRefreshing,
    settings,
    setSettings,
    applySavedSettings,
    runtimeSettingSources,
    setRuntimeSettingSources,
    runtimeSettingValues,
    setRuntimeSettingValues,
    mp3Supported,
    buildInfo,
    updateStatus,
    updateError,
    checkingUpdates,
    checkForUpdates,
    serviceError,
    setServiceError,
    pollError,
    storageWarnings,
  };
}
