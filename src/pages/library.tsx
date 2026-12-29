/**
 * File-oriented Vault browsing, visible-page selection, and media organization.
 * The parent supplies paginated rows and global metadata; this view owns local
 * selection/inspector state and delegates filesystem/job mutations to callbacks.
 */
import { memo, useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent as ReactKeyboardEvent } from "react";
import {
  Activity, ArrowDownAZ, Clock3, Copy, FileAudio,
  FileText, Film, FolderOpen, Grid2X2, HardDrive, Heart, List, Music2, Plus, Pencil, Layers,
  Play, RefreshCw, Search, SlidersHorizontal, Trash2, Users, X,
} from "lucide-react";
import type { DownloadFile, DownloadJob, LibraryPageResponse, LibraryQuery, ServiceConnection } from "../lib/downloader";
import { userFacingMessage } from "../lib/messages";
import { confirmAction } from "../lib/desktop";
import { ContextMenuArea, type ContextMenuItem } from "../components/context-menu";
import { addCollection, collectionNameIsAvailable, maxCollections, removeCollection, renameCollection, toggleCollectionItem, type MediaCollection } from "../lib/library-collections";
import { useLibraryOrganization } from "../hooks/use-library-organization";
import { clampLibrarySearch, maxLibrarySearchLength } from "../lib/library-search";
import type { PlaylistSource } from "../lib/library-catalog";
import { chooseMediaKeys, setCollectionBatch } from "../lib/library-selection";
import {
  LibraryThumbnail, button, dateLabel, durationLabel, field, formatBytes,
  statusClass, statusLabels, type LibraryFilter,
} from "../components/downloader/view-model";

type LibraryStats = {
  files: number;
  logicalBytes: number;
  managedBytes: number;
  publishedBytes: number;
};
type LibraryJobAction = "retry" | "delete-all" | "remove-library-item" | "delete-library-file";
type LibraryPageProps = {
  serviceReady: boolean;
  previewOpen?: boolean;
  libraryJobs: DownloadJob[];
  visibleLibraryJobs: DownloadJob[];
  libraryTotalJobs: number;
  libraryTotalFiles: number;
  view: LibraryQuery;
  onViewChange: (view: LibraryQuery) => void;
  librarySearch: string;
  setLibrarySearch: (value: string) => void;
  libraryFilter: LibraryFilter;
  setLibraryFilter: (value: LibraryFilter) => void;
  libraryCategory: string;
  setLibraryCategory: (value: string) => void;
  libraryChannel: string;
  setLibraryChannel: (value: string) => void;
  libraryCategories: [string, number][];
  libraryChannels: [string, number][];
  libraryLayout: "grid" | "list";
  setLibraryLayout: (value: "grid" | "list") => void;
  libraryStats: LibraryStats;
  mediaCounts: LibraryPageResponse["mediaCounts"];
  playlistSources: PlaylistSource[];
  onOrganizationSaved: () => void;
  organizationRefreshKey?: number;
  hasMoreLibrary: boolean;
  loadingLibraryMore: boolean;
  refreshingLibrary?: boolean;
  loadMoreLibrary: () => void;
  connection: ServiceConnection;
  busyAction: string;
  busyActions?: string[];
  previewFile: (job: DownloadJob, file: DownloadFile) => void | Promise<void>;
  filesystemAction: (job: DownloadJob, fileId: string, action: "copy-path" | "reveal" | "open-folder") => void | Promise<void>;
  jobAction: (job: DownloadJob, action: LibraryJobAction, fileId?: string) => void | Promise<void>;
  bulkForgetLibraryItems: (items: { jobId: string; fileId: string }[]) => Promise<string[] | null>;
};

type MediaItem = {
  key: string;
  job: DownloadJob;
  file: DownloadFile;
  title: string;
  channel: string;
  mediaType: "audio" | "video";
  available: boolean;
};
type SortMode = "recent" | "oldest" | "title" | "size" | "duration";
type LibrarySection = "all" | "favorites" | "recent" | "playlists";
const sortStorageKey = "yt-dl-go:library-sort-v2";

function storedSort(): SortMode {
  try {
    const value = window.localStorage.getItem(sortStorageKey);
    return value === "oldest" || value === "title" || value === "size" || value === "duration" ? value : "recent";
  } catch { return "recent"; }
}
/**
 * Flatten loaded rows into stable job:file identities. Prefer file metadata over
 * job defaults; availability follows the published file, not the managed copy.
 */
function mediaItems(jobs: DownloadJob[]): MediaItem[] {
  return jobs.flatMap(job => job.files.map(file => ({
    key: job.id + ":" + file.id,
    job,
    file,
    title: file.title || file.outputName || file.name,
    channel: file.author?.trim() || "Unknown channel",
    mediaType: file.mediaType || job.mediaType || "video",
    available: file.publishedAvailable !== false,
  })));
}
function mediaFormat(file: DownloadFile): string {
  const fileName = file.outputName || file.name;
  const extension = fileName.split(".").pop();
  return extension && extension !== fileName ? extension.toUpperCase() : (file.mimeType || "Media");
}
function actionDisabled(item: MediaItem, busyKey: (key: string) => boolean, action: string): boolean {
  return !item.available || busyKey(item.job.id + ":" + item.file.id + ":" + action);
}

function sameMediaItem(left: MediaItem, right: MediaItem): boolean {
  if (left.key !== right.key || left.title !== right.title || left.channel !== right.channel
    || left.mediaType !== right.mediaType || left.available !== right.available || left.job.id !== right.job.id) return false;
  const a = left.file, b = right.file;
  return a.id === b.id && a.thumbnailUrl === b.thumbnailUrl && a.thumbnailLocalAvailable === b.thumbnailLocalAvailable
    && a.durationSeconds === b.durationSeconds && a.height === b.height && a.size === b.size
    && a.name === b.name && a.outputName === b.outputName && a.mimeType === b.mimeType && a.mediaType === b.mediaType;
}
function stoppedJob(job: DownloadJob): boolean {
  return ["completed", "partial", "failed", "cancelled"].includes(job.status);
}

function MediaArtwork({ item, variant, connection }: { item: MediaItem; variant: "card" | "inspector" | "list"; connection: ServiceConnection }) {
  return (
    <div className={"relative overflow-hidden bg-neutral-950 " + (variant === "list" ? "w-24 shrink-0 rounded-lg" : "w-full rounded-xl")}>
      <LibraryThumbnail connection={connection} jobId={item.job.id} file={item.file}
        audio={item.mediaType === "audio"} className="aspect-video w-full rounded-lg bg-neutral-900 object-cover" />
      {variant !== "list" && <>
        <span className="absolute bottom-2 right-2 rounded-md bg-black/85 px-2 py-0.5 text-xs font-semibold tabular-nums text-white">
          {item.file.durationSeconds ? durationLabel(item.file.durationSeconds) : item.mediaType === "audio" ? "Audio" : "Video"}
        </span>
        {item.mediaType === "audio" && <span className="absolute left-2 top-2 rounded-md bg-black/80 p-1.5 text-rose-300"><Music2 className="size-4" aria-hidden="true" /></span>}
      </>}
    </div>
  );
}

type MediaCardProps = {
  item: MediaItem;
  index: number;
  active: boolean;
  favorite: boolean;
  favoriteDisabled: boolean;
  layout: "grid" | "list";
  connection: ServiceConnection;
  onChoose: (key: string, range: boolean, additive: boolean) => void;
  onOpen: (item: MediaItem) => void;
  onToggleFavorite: (key: string) => void;
  onKeyDown: (event: ReactKeyboardEvent<HTMLElement>, item: MediaItem, index: number) => void;
  onOpenContext: (item: MediaItem) => void;
  getMenu: (item: MediaItem) => ContextMenuItem[];
};

const MediaCard = memo(function MediaCard({
  item, index, active, favorite, favoriteDisabled, layout, connection, onChoose, onOpen, onToggleFavorite, onKeyDown, onOpenContext, getMenu,
}: MediaCardProps) {
  return <ContextMenuArea label={`Media: ${item.title}`} items={() => getMenu(item)} onOpen={() => onOpenContext(item)}>
    <div className={layout === "list" ? "group relative flex min-w-0 items-center gap-2" : "group relative h-full min-w-0"}>
      <article data-media-card role="button" tabIndex={0} aria-pressed={active}
        aria-label={"Select " + item.title}
        onClick={event => onChoose(item.key, event.shiftKey, event.ctrlKey || event.metaKey)}
        onDoubleClick={() => onOpen(item)}
        onKeyDown={event => {
          if (event.target !== event.currentTarget) return;
          onKeyDown(event, item, index);
        }}
        className={"group relative min-w-0 cursor-pointer rounded-2xl border bg-[#191a20] p-2.5 transition-colors focus-visible:outline-2 focus-visible:outline-rose-400 " +
          (active ? "border-rose-500 shadow-[0_0_0_1px_rgba(244,63,94,.25)]" : "border-neutral-800 hover:border-neutral-600") +
          (layout === "list" ? " flex flex-1 items-center gap-3" : " h-full")}>
        <MediaArtwork item={item} variant={layout === "list" ? "list" : "card"} connection={connection} />
        <div className={"min-w-0 " + (layout === "list" ? "flex-1" : "px-1 pb-1 pt-3")}>
          <h3 className={"font-semibold leading-snug text-white " + (layout === "list" ? "truncate text-sm" : "line-clamp-2 min-h-10 text-[13px]")}
            title={item.title}>{item.title}</h3>
          <p className="mt-1 truncate text-xs text-neutral-400" title={item.channel}>{item.channel}</p>
          <div className="mt-2 flex flex-wrap items-center gap-2 text-xs text-neutral-400">
            {item.mediaType === "audio" ? <FileAudio className="size-3.5 text-rose-400" aria-label="Audio" /> : <Film className="size-3.5 text-rose-400" aria-label="Video" />}
            {item.file.height ? <span>{item.file.height}p</span> : null}
            <span>{formatBytes(item.file.size)}</span>
            <span>{mediaFormat(item.file)}</span>
          </div>
          {!item.available && <p className="mt-1 text-xs text-amber-300">File unavailable</p>}
        </div>
      </article>
      <button type="button" title={favorite ? "Remove favorite" : "Add favorite"}
        aria-label={(favorite ? "Remove favorite: " : "Add favorite: ") + item.title}
        aria-pressed={favorite}
        disabled={favoriteDisabled}
        onClick={event => { event.stopPropagation(); onToggleFavorite(item.key); }}
        className={(layout === "grid" ? "absolute " : "shrink-0 ") + "rounded-full bg-black/75 p-2 text-neutral-300 hover:bg-neutral-700 hover:text-rose-300 disabled:cursor-not-allowed disabled:opacity-40 " +
          (layout === "grid" ? "right-4 top-4 " : "") + (favorite ? "text-rose-400" : "")}>
        <Heart className="size-4" fill={favorite ? "currentColor" : "none"} />
      </button>
    </div>
  </ContextMenuArea>;
}, (previous, next) =>
  previous.active === next.active && previous.index === next.index && previous.favorite === next.favorite
  && previous.favoriteDisabled === next.favoriteDisabled && previous.layout === next.layout
  && previous.connection === next.connection && previous.onChoose === next.onChoose && previous.onOpen === next.onOpen
  && previous.onToggleFavorite === next.onToggleFavorite && previous.onKeyDown === next.onKeyDown
  && previous.onOpenContext === next.onOpenContext && previous.getMenu === next.getMenu
  && sameMediaItem(previous.item, next.item));

export const LibraryPage = memo(function LibraryPage({
  serviceReady, previewOpen = false, libraryJobs, visibleLibraryJobs, libraryTotalJobs, libraryTotalFiles, view, onViewChange, librarySearch, setLibrarySearch,
  libraryFilter, setLibraryFilter, libraryCategory, setLibraryCategory,
  libraryChannel, setLibraryChannel, libraryCategories, libraryChannels,
  libraryLayout, setLibraryLayout, libraryStats, mediaCounts: counts, playlistSources, onOrganizationSaved, organizationRefreshKey = 0, hasMoreLibrary, loadingLibraryMore, refreshingLibrary = false,
  loadMoreLibrary, connection, busyAction, busyActions, previewFile, filesystemAction, jobAction, bulkForgetLibraryItems,
}: LibraryPageProps) {
  const [section, setSection] = useState<LibrarySection>(() => view.favorites ? "favorites" : view.recent ? "recent" : view.playlists ? "playlists" : "all");
  const { favorites, collections, ready: organizationReady, writable: organizationWritable, error: organizationError, validationError: organizationValidationError, toggleFavorite, setFavoritesForKeys, setCollections, reload: reloadOrganization } = useLibraryOrganization(connection, onOrganizationSaved, serviceReady);
  const busyKey = useCallback((key: string) => busyAction === key || Boolean(busyActions?.includes(key)), [busyAction, busyActions]);
  const canOrganize = organizationReady && organizationWritable;
  const [sort, setSort] = useState<SortMode>(storedSort);
  const [selectedKey, setSelectedKey] = useState("");
  const [selectedKeys, setSelectedKeys] = useState<string[]>([]);
  const [selectionAnchor, setSelectionAnchor] = useState("");
  const [bulkCollectionID, setBulkCollectionID] = useState("");
  const [inspectorOpen, setInspectorOpen] = useState(true);
  const [showFilters, setShowFilters] = useState(false);
  const [activeCollectionID, setActiveCollectionID] = useState(view.collection || "");
  const [showCollectionForm, setShowCollectionForm] = useState(false);
  const [newCollectionName, setNewCollectionName] = useState("");
  const [renameCollectionID, setRenameCollectionID] = useState("");
  const [renamedCollectionName, setRenamedCollectionName] = useState("");
  const [collectionError, setCollectionError] = useState("");
  const [showChannelList, setShowChannelList] = useState(false);
  const [selectedPlaylistID, setSelectedPlaylistID] = useState(view.source || "");
  const searchRef = useRef<HTMLInputElement>(null);
  const mediaGridRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    try { window.localStorage.setItem(sortStorageKey, sort); }
    catch { /* Sorting remains available within this session. */ }
  }, [sort]);
  const organizationRefreshRef = useRef(organizationRefreshKey);
  useEffect(() => {
    if (organizationRefreshKey === organizationRefreshRef.current) return;
    organizationRefreshRef.current = organizationRefreshKey;
    reloadOrganization();
  }, [organizationRefreshKey, reloadOrganization]);
  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if (previewOpen) return;
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "f") {
        event.preventDefault();
        searchRef.current?.focus();
      }
      if (event.key === "Escape" && document.activeElement === searchRef.current) {
        searchRef.current?.blur();
      }
    }
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [previewOpen]);

  const loaded = useMemo(() => mediaItems(visibleLibraryJobs), [visibleLibraryJobs]);
  const activeCollection = collections.find(collection => collection.id === activeCollectionID);
  const favoriteKeys = useMemo(() => new Set(favorites), [favorites]);
  const collectionKeySets = useMemo(() => new Map(collections.map(collection => [collection.id, new Set(collection.itemKeys)])), [collections]);
  const filtered = useMemo(() => {
    const collectionKeys = activeCollectionID ? collectionKeySets.get(activeCollectionID) : undefined;
    const visible = loaded.filter(item => {
      if (activeCollectionID && !collectionKeys?.has(item.key)) return false;
      if (section === "playlists" && (item.job.kind !== "playlist" || (selectedPlaylistID && item.job.id !== selectedPlaylistID))) return false;
      if (section === "favorites" && !favoriteKeys.has(item.key)) return false;
      return true;
    });
    return visible;
  }, [loaded, section, favoriteKeys, collectionKeySets, activeCollectionID, selectedPlaylistID]);
  const visibleKeys = useMemo(() => filtered.map(item => item.key), [filtered]);
  const selectedKeysInView = useMemo(() => new Set(selectedKeys), [selectedKeys]);
  const bulkSelected = useMemo(() => filtered.filter(item => selectedKeysInView.has(item.key)), [filtered, selectedKeysInView]);
  const bulkKeys = useMemo(() => bulkSelected.map(item => item.key), [bulkSelected]);
  const canForgetBulk = bulkSelected.length > 0 && bulkSelected.length <= 100 && bulkSelected.every(item => stoppedJob(item.job));
  const selectedCollection = collections.find(collection => collection.id === bulkCollectionID);
  const selectedCollectionKeys = selectedCollection ? collectionKeySets.get(selectedCollection.id) : undefined;
  const canFavoriteBulk = canOrganize && favorites.length + bulkKeys.filter(key => !favoriteKeys.has(key)).length <= 10000;
  const canAddToCollection = canOrganize && Boolean(selectedCollection) &&
    (selectedCollection?.itemKeys.length || 0) + bulkKeys.filter(key => !selectedCollectionKeys?.has(key)).length <= 10000;
  const selected = filtered.find(item => item.key === selectedKey) || filtered[0];
  useEffect(() => {
    function onLibraryKeys(event: KeyboardEvent) {
      if (previewOpen) return;
      const focused = document.activeElement;
      if (focused instanceof HTMLElement && focused.closest("input, textarea, select, [contenteditable='true']")) return;
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "a") {
        if (!filtered.length) return;
        event.preventDefault();
        setSelectedKeys(visibleKeys);
        setSelectionAnchor(visibleKeys[0] || "");
        setSelectedKey(visibleKeys[0] || "");
      } else if (event.key === "Escape" && selectedKeys.length) {
        event.preventDefault();
        setSelectedKeys([]);
        setSelectionAnchor("");
      }
    }
    window.addEventListener("keydown", onLibraryKeys);
    return () => window.removeEventListener("keydown", onLibraryKeys);
  }, [filtered, previewOpen, selectedKeys.length, visibleKeys]);
  function chooseItem(key: string, range: boolean, additive: boolean) {
    setSelectedKeys(previous => chooseMediaKeys(visibleKeys, previous, key, selectionAnchor || selectedKey, { range, additive }));
    if (!range) setSelectionAnchor(key);
    setSelectedKey(key);
    setInspectorOpen(true);
  }
  function clearSelection() {
    setSelectedKeys([]);
    setSelectionAnchor("");
  }
  function updateSelectedCollection(add: boolean) {
    if (!canOrganize || !selectedCollection || !bulkKeys.length) return;
    if (add && !canAddToCollection) return;
    setCollections(previous => {
      let changed = false;
      const next = previous.map(collection => {
        if (collection.id !== selectedCollection.id) return collection;
        const itemKeys = setCollectionBatch(collection.itemKeys, bulkKeys, add);
        if (itemKeys === collection.itemKeys) return collection;
        changed = true;
        return { ...collection, itemKeys };
      });
      return changed ? next : previous;
    });
  }
  // Remove only successful file keys from selection so partial failures can be retried.
  async function forgetSelectedMedia() {
    if (busyAction || !canForgetBulk) return;
    const removed = await bulkForgetLibraryItems(bulkSelected.map(item => ({ jobId: item.job.id, fileId: item.file.id })));
    if (!removed?.length) return;
    const gone = new Set(removed);
    setSelectedKeys(previous => previous.filter(key => !gone.has(key)));
    if (gone.has(selectedKey)) setSelectedKey("");
  }
  const filtersActive = Boolean(librarySearch || libraryFilter !== "all" || libraryCategory !== "all" || libraryChannel !== "all" || section !== "all" || activeCollectionID);

  // Send section/sort constraints to the parent; it combines the remaining
  // search/type/category/channel filters before requesting a fresh first page.
  function updateServerView(nextSection: LibrarySection, nextCollection: string, nextPlaylist: string, nextSort: SortMode = sort) {
    onViewChange({
      sort: nextSort,
      favorites: nextSection === "favorites",
      recent: nextSection === "recent",
      playlists: nextSection === "playlists",
      source: nextSection === "playlists" && nextPlaylist ? nextPlaylist : undefined,
      collection: nextCollection || undefined,
    });
  }

  function resetFilters() {
    setLibrarySearch("");
    setLibraryFilter("all");
    setLibraryCategory("all");
    setLibraryChannel("all");
    setSection("all");
    setActiveCollectionID("");
    setSelectedPlaylistID("");
    clearSelection();
    updateServerView("all", "", "");
  }
  function navigate(type: LibraryFilter, nextSection: LibrarySection = "all") {
    setLibraryFilter(type);
    setLibraryChannel("all");
    setSection(nextSection);
    setActiveCollectionID("");
    setSelectedPlaylistID("");
    setSelectedKey("");
    clearSelection();
    updateServerView(nextSection, "", "");
  }
  function browseCollection(id: string) {
    setActiveCollectionID(id);
    setSelectedPlaylistID("");
    setLibraryFilter("all");
    setLibraryCategory("all");
    setLibraryChannel("all");
    setSection("all");
    setSelectedKey("");
    clearSelection();
    updateServerView("all", id, "");
  }
  function browseChannel(channel: string) {
    setActiveCollectionID("");
    setSelectedPlaylistID("");
    setLibraryFilter("all");
    setLibraryCategory("all");
    setSection("all");
    setLibraryChannel(channel);
    setSelectedKey("");
    clearSelection();
    updateServerView("all", "", "");
  }
  function browsePlaylist(id: string) {
    setActiveCollectionID("");
    setSelectedPlaylistID(id);
    setLibraryFilter("all");
    setLibraryCategory("all");
    setLibraryChannel("all");
    setSection("playlists");
    setSelectedKey("");
    clearSelection();
    updateServerView("playlists", "", id);
  }
  function createCollection(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canOrganize) {
      setCollectionError("Vault organization is not ready for changes. Reload and try again.");
      return;
    }
    if (collections.length >= maxCollections) {
      setCollectionError(`You can save up to ${maxCollections} collections.`);
      return;
    }
    if (!collectionNameIsAvailable(collections, newCollectionName)) {
      setCollectionError("Choose a unique collection name (up to 80 characters).");
      return;
    }
    const id = "c_" + Date.now().toString(36) + "_" + Math.random().toString(36).slice(2, 10);
    const next = addCollection(collections, id, newCollectionName);
    if (next === collections) {
      setCollectionError(`You can save up to ${maxCollections} collections.`);
      return;
    }
    setCollections(next);
    browseCollection(id);
    setNewCollectionName("");
    setCollectionError("");
    setShowCollectionForm(false);
  }
  function saveCollectionRename(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!canOrganize) {
      setCollectionError("Vault organization is not ready for changes. Reload and try again.");
      return;
    }
    if (!collectionNameIsAvailable(collections, renamedCollectionName, renameCollectionID)) {
      setCollectionError("Choose a unique collection name (up to 80 characters).");
      return;
    }
    setCollections(previous => renameCollection(previous, renameCollectionID, renamedCollectionName));
    setRenameCollectionID("");
    setRenamedCollectionName("");
    setCollectionError("");
  }
  async function deleteCollection(collection: MediaCollection) {
    if (!canOrganize) {
      setCollectionError("Vault organization is not ready for changes. Reload and try again.");
      return;
    }
    let confirmed: boolean;
    try {
      confirmed = await confirmAction('Delete collection "' + collection.name + '"? The downloaded files are not affected.');
    } catch (error) {
      setCollectionError(error instanceof Error ? userFacingMessage(error.message) : "Could not confirm collection deletion.");
      return;
    }
    if (!confirmed) return;
    setCollections(previous => removeCollection(previous, collection.id));
    if (activeCollectionID === collection.id) browseCollection("");
    setRenameCollectionID("");
    setCollectionError("");
  }
  function openItem(item: MediaItem) {
    if (item.available) void previewFile(item.job, item.file);
  }
  function fileAction(item: MediaItem, action: "copy-path" | "reveal" | "open-folder") {
    void filesystemAction(item.job, item.file.id, action);
  }

  // File actions retain the inspector's availability/stopped-job guards and
  // reuse callbacks that own confirmations and API feedback.
  function mediaMenu(item: MediaItem): ContextMenuItem[] {
    const busy = !serviceReady || Boolean(busyAction);
    return [
      { label: "Preview", disabled: busy || !item.available, action: () => openItem(item) },
      ...([ ["Reveal", "reveal"], ["Copy path", "copy-path"], ["Open folder", "open-folder"] ] as const).map(([label, action]) => ({
        label, disabled: busy || !item.available || !item.file.outputRelativePath, action: () => fileAction(item, action),
      })),
      { label: "Show details", action: () => { setSelectedKey(item.key); setInspectorOpen(true); } },
      { label: favoriteKeys.has(item.key) ? "Remove favorite" : "Add favorite", disabled: !canOrganize,
        action: () => toggleFavorite(item.key) },
      ...collections.map(collection => {
        const member = collectionKeySets.get(collection.id)?.has(item.key) ?? false;
        return {
          label: `${member ? "Remove from" : "Add to"} collection: ${collection.name}`,
          disabled: !canOrganize || (!member && collection.itemKeys.length >= 10000),
          action: () => setCollections(previous => toggleCollectionItem(previous, collection.id, item.key, !member)),
        };
      }),
      ...(["partial", "failed", "cancelled"].includes(item.job.status)
        ? [{ label: "Retry job", disabled: busy, action: () => jobAction(item.job, "retry") }] : []),
      { label: "Forget item", disabled: busy || !stoppedJob(item.job), danger: true, action: () => jobAction(item.job, "remove-library-item", item.file.id) },
      { label: "Delete selected file", disabled: busy || !stoppedJob(item.job) || !item.available || !item.file.outputRelativePath, danger: true, action: () => jobAction(item.job, "delete-library-file", item.file.id) },
      { label: "Delete entire download", disabled: busy || !stoppedJob(item.job), danger: true, action: () => jobAction(item.job, "delete-all") },
    ];
  }
  // An existing multi-selection gets bulk commands; other cards get file commands.
  function itemMenu(item: MediaItem): ContextMenuItem[] {
    if (!selectedKeysInView.has(item.key) || bulkSelected.length < 2) return mediaMenu(item);
    return [
      { label: `Favorite ${bulkSelected.length} selected items`, disabled: !canFavoriteBulk, action: () => setFavoritesForKeys(bulkKeys, true) },
      { label: "Remove selected favorites", disabled: !canOrganize, action: () => setFavoritesForKeys(bulkKeys, false) },
      ...collections.flatMap(collection => ([true, false] as const).map(add => {
        const memberKeys = collectionKeySets.get(collection.id);
        return {
          label: `${add ? "Add selection to" : "Remove selection from"}: ${collection.name}`,
          disabled: !canOrganize || (add && collection.itemKeys.length + bulkKeys.filter(key => !memberKeys?.has(key)).length > 10000),
          action: () => setCollections(previous => {
            let changed = false;
            const next = previous.map(value => {
              if (value.id !== collection.id) return value;
              const itemKeys = setCollectionBatch(value.itemKeys, bulkKeys, add);
              if (itemKeys === value.itemKeys) return value;
              changed = true;
              return { ...value, itemKeys };
            });
            return changed ? next : previous;
          }),
        };
      })),
      { label: `Forget ${bulkSelected.length} selected items`, disabled: Boolean(busyAction) || !canForgetBulk, danger: true, action: forgetSelectedMedia },
      { label: "Clear selection", action: clearSelection },
    ];
  }

  const cardStateRef = useRef({ filtered, visibleKeys, chooseItem, openItem, selectedKeysInView });
  useEffect(() => {
    cardStateRef.current = { filtered, visibleKeys, chooseItem, openItem, selectedKeysInView };
  });
  const stableChooseItem = useCallback((key: string, range: boolean, additive: boolean) => {
    cardStateRef.current.chooseItem(key, range, additive);
  }, []);
  const stableOpenItem = useCallback((item: MediaItem) => {
    cardStateRef.current.openItem(item);
  }, []);
  const stableToggleFavorite = useCallback((key: string) => toggleFavorite(key), [toggleFavorite]);
  const handleCardKeyDown = useCallback((event: ReactKeyboardEvent<HTMLElement>, item: MediaItem, index: number) => {
    const state = cardStateRef.current;
    if (event.key === "ArrowRight" || event.key === "ArrowDown" || event.key === "ArrowLeft" || event.key === "ArrowUp") {
      event.preventDefault();
      const nextIndex = Math.max(0, Math.min(state.filtered.length - 1,
        index + (event.key === "ArrowLeft" || event.key === "ArrowUp" ? -1 : 1)));
      const next = state.filtered[nextIndex];
      if (!next) return;
      state.chooseItem(next.key, event.shiftKey, event.ctrlKey || event.metaKey);
      mediaGridRef.current?.querySelectorAll<HTMLElement>("[data-media-card]")[nextIndex]?.focus();
    } else if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      state.chooseItem(item.key, event.shiftKey, event.ctrlKey || event.metaKey);
      if (event.key === "Enter" && !event.shiftKey && !event.ctrlKey && !event.metaKey) state.openItem(item);
    }
  }, []);
  const stableOpenContext = useCallback((item: MediaItem) => {
    const state = cardStateRef.current;
    if (!state.selectedKeysInView.has(item.key)) state.chooseItem(item.key, false, false);
  }, []);
  const itemMenuRef = useRef(itemMenu);
  useEffect(() => { itemMenuRef.current = itemMenu; });
  const stableGetMenu = useCallback((item: MediaItem) => itemMenuRef.current(item), []);

  const sidebarButton = (label: string, Icon: typeof Film, count: number | null, active: boolean, onClick: () => void) => (
    <button type="button" onClick={onClick} aria-current={active ? "page" : undefined}
      className={"flex w-full items-center gap-3 rounded-xl px-3 py-2.5 text-left text-sm transition-colors " +
        (active ? "bg-rose-600/20 font-semibold text-rose-100 ring-1 ring-rose-500/30" : "text-neutral-400 hover:bg-neutral-800 hover:text-white")}>
      <Icon className={"size-4 shrink-0 " + (active ? "text-rose-400" : "")} aria-hidden="true" />
      <span className="min-w-0 flex-1 truncate">{label}</span>
      {count !== null && <span className="rounded-full bg-neutral-800 px-1.5 py-0.5 text-xs text-neutral-300">{count}</span>}
    </button>
  );

  return (
    <ContextMenuArea label="Vault" items={[
      { label: libraryLayout === "grid" ? "Switch to list view" : "Switch to grid view", action: () => setLibraryLayout(libraryLayout === "grid" ? "list" : "grid") },
      { label: "Clear filters", disabled: !filtersActive, action: resetFilters },
      { label: "Select all visible media", disabled: !filtered.length, action: () => { setSelectedKeys(visibleKeys); setSelectionAnchor(visibleKeys[0] || ""); setSelectedKey(visibleKeys[0] || ""); } },
      { label: "New collection", disabled: !canOrganize, action: () => { setShowCollectionForm(true); setCollectionError(""); } },
    ]}><section aria-labelledby="library-heading" className="min-w-0" tabIndex={0}>
      <div className={"grid items-start gap-4 lg:grid-cols-[188px_minmax(0,1fr)] " +
        (inspectorOpen && selected ? "xl:grid-cols-[188px_minmax(0,1fr)_310px]" : "")}>
        <aside aria-label="Vault navigation" className="hidden rounded-2xl border border-neutral-800/80 bg-[#111216] p-3 lg:block">
          <p className="px-3 pb-3 pt-2 text-xs font-bold uppercase tracking-[.2em] text-neutral-500">Browse</p>
          <nav className="space-y-1" aria-label="Media sections">
            {sidebarButton("All media", Grid2X2, libraryStats.files, libraryFilter === "all" && section === "all", () => navigate("all"))}
            {sidebarButton("Videos", Film, counts.video, libraryFilter === "video" && section === "all", () => navigate("video"))}
            {sidebarButton("Audio", Music2, counts.audio, libraryFilter === "audio" && section === "all", () => navigate("audio"))}
            {sidebarButton("Favorites", Heart, counts.favorites, section === "favorites", () => navigate("all", "favorites"))}
            {sidebarButton("Recently added", Clock3, null, section === "recent", () => navigate("all", "recent"))}
            {sidebarButton("Playlists", Layers, counts.playlists, section === "playlists", () => browsePlaylist(""))}
            {sidebarButton("Channels", Users, libraryChannels.length, libraryChannel !== "all", () => setShowChannelList(previous => !previous))}
            {showChannelList && <div aria-label="Channel shortcuts" className="max-h-48 space-y-1 overflow-y-auto pl-3">
              {libraryChannels.slice(0, 12).map(([channel, count]) =>
                <button type="button" key={channel} aria-pressed={libraryChannel === channel} onClick={() => browseChannel(channel)}
                  className={"flex w-full items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-left text-xs hover:bg-neutral-800 " + (libraryChannel === channel ? "text-rose-300" : "text-neutral-400")}>
                  <span className="truncate">{channel}</span><span>{count}</span>
                </button>)}
              <button type="button" className="px-2 py-1 text-xs text-neutral-400 hover:text-white" onClick={() => browseChannel("all")}>All channels</button>
            </div>}
          </nav>
          <div className="mt-5 border-t border-neutral-800 pt-4">
            <div className="mb-2 flex items-center justify-between px-3">
              <p className="text-xs font-bold uppercase tracking-[.16em] text-neutral-500">Collections</p>
              <button type="button" title="New collection" aria-label="New collection" disabled={!canOrganize} onClick={() => { setShowCollectionForm(previous => !previous); setCollectionError(""); }}
                className="rounded-md p-1.5 text-rose-400 hover:bg-neutral-800 disabled:cursor-not-allowed disabled:opacity-40"><Plus className="size-4" /></button>
            </div>
            {collections.map(collection => <ContextMenuArea key={collection.id} label={`Collection: ${collection.name}`} items={[
              { label: "Open collection", action: () => browseCollection(collection.id) },
              { label: "Rename collection", disabled: !canOrganize, action: () => { setRenameCollectionID(collection.id); setRenamedCollectionName(collection.name); setCollectionError(""); } },
              { label: "Delete collection", disabled: !canOrganize, danger: true, action: () => deleteCollection(collection) },
            ]}><div className="group flex items-center gap-0.5">
              <button type="button" aria-pressed={activeCollectionID === collection.id} onClick={() => browseCollection(collection.id)}
                title={collection.name} className={"min-w-0 flex-1 truncate rounded-lg px-3 py-2 text-left text-xs " + (activeCollectionID === collection.id ? "bg-rose-600/20 text-rose-200" : "text-neutral-400 hover:bg-neutral-800")}>
                {collection.name}
              </button>
              <button type="button" aria-label={"Rename collection " + collection.name} title="Rename collection" disabled={!canOrganize}
                onClick={() => { setRenameCollectionID(collection.id); setRenamedCollectionName(collection.name); setCollectionError(""); }}
                className="rounded-md p-1 text-neutral-500 hover:bg-neutral-800 hover:text-white disabled:cursor-not-allowed disabled:opacity-40"><Pencil className="size-3.5" /></button>
              <button type="button" aria-label={"Delete collection " + collection.name} title="Delete collection" disabled={!canOrganize}
                onClick={() => void deleteCollection(collection)}
                className="rounded-md p-1 text-neutral-500 hover:bg-red-900/40 hover:text-rose-300 disabled:cursor-not-allowed disabled:opacity-40"><Trash2 className="size-3.5" /></button>
            </div></ContextMenuArea>)}
            {collections.length === 0 && <p className="px-3 text-xs text-neutral-500">Create a personal collection.</p>}
            {showCollectionForm && <form onSubmit={createCollection} className="mt-2 space-y-2 px-2">
              <input aria-label="Collection name" autoFocus maxLength={80} disabled={!canOrganize} value={newCollectionName} onChange={event => setNewCollectionName(event.target.value)}
                placeholder="Collection name" className={field + " px-2 py-2 text-xs"} />
              <button type="submit" disabled={!canOrganize} className={button + " w-full"}><Plus className="size-3.5" />Create collection</button>
            </form>}
            {renameCollectionID && <form onSubmit={saveCollectionRename} className="mt-2 space-y-2 px-2">
              <input aria-label="Rename collection" maxLength={80} disabled={!canOrganize} value={renamedCollectionName} onChange={event => setRenamedCollectionName(event.target.value)}
                className={field + " px-2 py-2 text-xs"} />
              <button type="submit" disabled={!canOrganize} className={button + " w-full"}>Save collection name</button>
            </form>}
            {collectionError && <p role="alert" className="mt-2 px-2 text-xs text-rose-300">{collectionError}</p>}
            <p className="mt-3 px-3 text-xs leading-5 text-neutral-300">Personal collections are stored on this device. Files are never moved.</p>
          </div>
          <div className="mt-6 border-t border-neutral-800 px-3 pt-5">
            <p className="flex items-center gap-2 text-xs font-semibold text-neutral-200"><HardDrive className="size-4 text-rose-400" />Vault storage</p>
            <p className="mt-2 text-lg font-bold tabular-nums">{formatBytes(libraryStats.publishedBytes)}</p>
            <p className="mt-1 text-xs text-neutral-500">Published local media · no quota assumed</p>
          </div>
        </aside>

        <div className="min-w-0 space-y-4">
          {organizationError && <div role="alert" className="flex items-center justify-between gap-3 rounded-xl border border-amber-700/60 bg-amber-950/40 px-4 py-3 text-xs text-amber-200">
            <span>Could not load or save your media organization: {organizationError}. Changes are paused to prevent overwriting another window.</span>
            <button type="button" className={button} onClick={reloadOrganization}>Reload organization</button>
          </div>}
          {organizationValidationError && <div role="alert" className="rounded-xl border border-amber-700/60 bg-amber-950/40 px-4 py-3 text-xs text-amber-200">
            {organizationValidationError}
          </div>}
          {!organizationReady && !organizationError && <p role="status" className="text-xs text-neutral-400">Loading saved collections and favorites…</p>}
          <div className="flex flex-wrap gap-2 rounded-xl border border-neutral-800 bg-neutral-900 p-2 lg:hidden">
            <label className="min-w-0 flex-1">
              <span className="sr-only">Browse media section</span>
              <select aria-label="Browse media section" className={field + " py-2 text-xs"}
                value={activeCollectionID ? "collection:" + activeCollectionID : section === "playlists" ? "playlists" : section === "favorites" ? "favorites" : section === "recent" ? "recent" : libraryFilter}
                onChange={event => {
                  const value = event.target.value;
                  if (value.startsWith("collection:")) browseCollection(value.slice("collection:".length));
                  else if (value === "playlists") browsePlaylist("");
                  else if (value === "favorites" || value === "recent") navigate("all", value);
                  else navigate(value as LibraryFilter);
                }}>
                <option value="all">All media</option><option value="video">Videos</option><option value="audio">Audio</option>
                <option value="favorites">Favorites</option><option value="recent">Recently added</option>
                <option value="playlists">Playlists</option>
                {collections.map(collection => <option key={collection.id} value={"collection:" + collection.id}>{collection.name}</option>)}
              </select>
            </label>
            <button type="button" className={button} disabled={!canOrganize} onClick={() => { setShowCollectionForm(previous => !previous); setCollectionError(""); }}>
              <Plus className="size-4" />Collection
            </button>
            {showCollectionForm && <form onSubmit={createCollection} className="flex w-full items-center gap-2">
              <input aria-label="Collection name on mobile" autoFocus maxLength={80} disabled={!canOrganize} value={newCollectionName}
                onChange={event => setNewCollectionName(event.target.value)} placeholder="New collection name" className={field + " min-w-0 py-2"} />
              <button type="submit" disabled={!canOrganize} className={button}>Create</button>
            </form>}
            {collectionError && <p role="alert" className="w-full text-xs text-rose-300">{collectionError}</p>}
          </div>
          <div className="overflow-hidden rounded-2xl border border-neutral-800/80 bg-[radial-gradient(ellipse_at_top_right,rgba(224,28,79,.22),transparent_65%),linear-gradient(120deg,#1c1922,#101114_70%)] p-5 sm:p-6">
            <p className="text-xs font-bold uppercase tracking-[.22em] text-rose-300">Your vault</p>
            <h2 id="library-heading" className="mt-1 text-2xl font-bold tracking-tight sm:text-3xl">Media Vault</h2>
            <p className="mt-2 text-sm text-neutral-400">Browse, preview, and manage your downloaded videos and audio.</p>
            {activeCollection && <p className="mt-2 text-xs text-rose-300">Collection: {activeCollection.name}</p>}
            {libraryChannel !== "all" && <p className="mt-2 text-xs text-rose-300">Channel: {libraryChannel}</p>}
            {section === "playlists" && <p className="mt-2 text-xs text-rose-300">Source playlist downloads · loaded pages</p>}
            <div className="mt-5 grid grid-cols-2 gap-3">
              <div className="rounded-xl border border-white/10 bg-black/20 p-3">
                <p className="flex items-center gap-2 text-xs text-neutral-400"><Film className="size-4 text-rose-400" /> Files</p>
                <p className="mt-1 text-xl font-bold tabular-nums">{libraryStats.files}</p>
              </div>
              <div className="rounded-xl border border-white/10 bg-black/20 p-3">
                <p className="flex items-center gap-2 text-xs text-neutral-400"><HardDrive className="size-4 text-rose-400" /> Vault size</p>
                <p className="mt-1 text-xl font-bold tabular-nums">{formatBytes(libraryStats.publishedBytes)}</p>
              </div>
            </div>
          </div>

          <div className="space-y-3 rounded-2xl border border-neutral-800/80 bg-[#141519] p-3">
            <div className="flex flex-wrap items-center gap-2">
              <label className="relative min-w-[180px] flex-1">
                <Search className="absolute left-3 top-1/2 size-4 -translate-y-1/2 text-neutral-500" aria-hidden="true" />
                <input ref={searchRef} aria-label="Search vault" maxLength={maxLibrarySearchLength} className={field + " py-2.5 pl-10"}
                  value={librarySearch} onChange={event => setLibrarySearch(clampLibrarySearch(event.target.value))}
                  placeholder="Search titles, channels, or filenames" />
              </label>
              <button type="button" onClick={() => setShowFilters(value => !value)} aria-expanded={showFilters}
                className={button + (showFilters ? " border-rose-500/60" : "")}>
                <SlidersHorizontal className="size-4" aria-hidden="true" /> Filters
              </button>
              <div role="group" aria-label="Vault view" className="flex rounded-lg border border-neutral-700 bg-neutral-950 p-1">
                <button type="button" aria-label="Grid" aria-pressed={libraryLayout === "grid"} onClick={() => setLibraryLayout("grid")}
                  className={"flex min-h-11 min-w-11 items-center justify-center gap-1 rounded-md px-2.5 py-1.5 text-xs " + (libraryLayout === "grid" ? "bg-rose-700 text-white" : "text-neutral-400")}>
                  <Grid2X2 className="size-4" /> <span className="hidden sm:inline">Grid</span>
                </button>
                <button type="button" aria-label="List" aria-pressed={libraryLayout === "list"} onClick={() => setLibraryLayout("list")}
                  className={"flex min-h-11 min-w-11 items-center justify-center gap-1 rounded-md px-2.5 py-1.5 text-xs " + (libraryLayout === "list" ? "bg-rose-700 text-white" : "text-neutral-400")}>
                  <List className="size-4" /> <span className="hidden sm:inline">List</span>
                </button>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-1.5">
              {(["all", "video", "audio"] as const).map(value => (
                <button type="button" key={value} onClick={() => navigate(value)} aria-pressed={libraryFilter === value && section === "all"}
                  className={"min-h-11 rounded-full border px-3 py-1.5 text-xs font-semibold capitalize transition-colors " +
                    (libraryFilter === value && section === "all" ? "border-rose-600 bg-rose-600/20 text-rose-100" : "border-neutral-700 text-neutral-400 hover:text-white")}>
                  {value === "all" ? "All media" : value}
                </button>
              ))}
              <button type="button" aria-pressed={section === "playlists"} onClick={() => browsePlaylist("")}
                className={"flex items-center gap-1.5 min-h-11 rounded-full border px-3 py-1.5 text-xs font-semibold " +
                  (section === "playlists" ? "border-rose-600 bg-rose-600/20 text-rose-100" : "border-neutral-700 text-neutral-400")}>
                <Layers className="size-3" /> Playlists
              </button>
              <button type="button" aria-pressed={section === "favorites"} onClick={() => navigate("all", "favorites")}
                className={"flex items-center gap-1.5 min-h-11 rounded-full border px-3 py-1.5 text-xs font-semibold " +
                  (section === "favorites" ? "border-rose-600 bg-rose-600/20 text-rose-100" : "border-neutral-700 text-neutral-400")}>
                <Heart className="size-3" /> Favorites
              </button>
              <label className="ml-auto flex items-center gap-2 text-xs text-neutral-400">
                <ArrowDownAZ className="size-4" aria-hidden="true" />
                <span className="sr-only">Sort media</span>
                <select aria-label="Sort vault" value={sort} onChange={event => { const nextSort = event.target.value as SortMode; setSort(nextSort); updateServerView(section, activeCollectionID, selectedPlaylistID, nextSort); }}
                  className="min-h-11 rounded-lg border border-neutral-700 bg-neutral-950 px-2 text-xs text-neutral-200">
                  <option value="recent">Recently added</option><option value="oldest">Oldest first</option>
                  <option value="title">Title A–Z</option><option value="size">Largest first</option>
                  <option value="duration">Longest first</option>
                </select>
              </label>
            </div>
            <div className={"grid gap-2 border-t border-neutral-800 pt-3 sm:grid-cols-2 " + (showFilters ? "" : "hidden")}>
              <select aria-label="Filter vault by category" value={libraryCategory} onChange={event => setLibraryCategory(event.target.value)} className={field + " py-2 text-xs"}>
                <option value="all">All categories ({libraryStats.files})</option>
                {libraryCategories.map(([category, count]) => <option key={category} value={category}>{category} ({count})</option>)}
              </select>
              <select aria-label="Filter vault by channel" value={libraryChannel} onChange={event => setLibraryChannel(event.target.value)} className={field + " py-2 text-xs"}>
                <option value="all">All channels</option>
                {libraryChannels.map(([channel, count]) => <option key={channel} value={channel}>{channel} ({count})</option>)}
              </select>
            </div>
            {section === "playlists" && (playlistSources.length > 0 || Boolean(selectedPlaylistID || view.source)) && <div aria-label="Source playlists" className="flex flex-wrap gap-2 border-t border-neutral-800 pt-3">
              <button type="button" aria-pressed={!selectedPlaylistID} onClick={() => browsePlaylist("")}
                className={button}>All playlists</button>
              {playlistSources.map(source => <button type="button" key={source.id} aria-pressed={selectedPlaylistID === source.id}
                className={button + (selectedPlaylistID === source.id ? " border-rose-500 text-rose-200" : "")}
                onClick={() => browsePlaylist(source.id)}>{source.title} ({source.loaded} loaded)</button>)}
            </div>}
            <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-neutral-500">
              <p>{filtered.length} visible · {libraryJobs.length} of {libraryTotalFiles} matching media loaded across {libraryTotalJobs} sources</p>
              <button type="button" onClick={() => { setSelectedKeys(visibleKeys); setSelectionAnchor(visibleKeys[0] || ""); setSelectedKey(visibleKeys[0] || ""); }}
                disabled={!filtered.length} aria-label="Select all visible media"
                className="min-h-11 rounded-lg px-3 text-rose-300 hover:bg-neutral-800 hover:text-rose-200 disabled:text-neutral-600">Select all loaded</button>
              {filtersActive && <button type="button" onClick={resetFilters} className="flex min-h-11 items-center gap-1 rounded-lg px-3 text-rose-300 hover:text-rose-200"><X className="size-3" />Reset filters</button>}
            </div>
          </div>

          {bulkSelected.length > 0 && <div role="group" aria-label="Bulk media actions" className="space-y-3 rounded-2xl border border-rose-700/40 bg-rose-950/15 p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p role="status" className="text-xs font-semibold text-rose-200">{bulkSelected.length} loaded media item{bulkSelected.length === 1 ? "" : "s"} selected</p>
              <button type="button" onClick={clearSelection} className="flex items-center gap-1 text-xs text-neutral-400 hover:text-white"><X className="size-3" />Clear selection</button>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <button type="button" className={button} aria-label="Favorite selected media"
                disabled={!canFavoriteBulk || Boolean(busyAction)}
                onClick={() => setFavoritesForKeys(bulkKeys, true)}><Heart className="size-3.5" />Favorite selected</button>
              <button type="button" className={button} aria-label="Unfavorite selected media"
                disabled={!canOrganize || Boolean(busyAction)}
                onClick={() => setFavoritesForKeys(bulkKeys, false)}>Remove favorites</button>
              <select aria-label="Bulk collection" disabled={!canOrganize || Boolean(busyAction)} className={field + " w-auto min-w-40 py-2 text-xs"}
                value={bulkCollectionID} onChange={event => setBulkCollectionID(event.target.value)}>
                <option value="">Choose a collection</option>
                {collections.map(collection => <option key={collection.id} value={collection.id}>{collection.name}</option>)}
              </select>
              <button type="button" className={button} disabled={!canAddToCollection || Boolean(busyAction)}
                onClick={() => updateSelectedCollection(true)}>Add to collection</button>
              <button type="button" className={button} disabled={!selectedCollection || !canOrganize || Boolean(busyAction)}
                onClick={() => updateSelectedCollection(false)}>Remove from collection</button>
              <button type="button" className={button + " border-red-900/70 text-red-300 hover:bg-red-950/40"}
                disabled={Boolean(busyAction) || !canForgetBulk}
                title="Only removes Vault index entries. Downloaded files and download history remain intact."
                onClick={() => void forgetSelectedMedia()}><X className="size-3.5" />Forget selected (keep files)</button>
            </div>
            <p className="text-xs text-neutral-400">Operations affect only the {bulkSelected.length} loaded, visible selected items. Bulk forgetting is limited to 100 items per operation and never deletes files from disk.</p>
          </div>}
          {!serviceReady ? (
            <div role="status" className="rounded-2xl border border-neutral-800 bg-gradient-to-br from-rose-950/30 to-neutral-950 px-6 py-16 text-center">
              <RefreshCw className="mx-auto size-8 motion-safe:animate-spin text-rose-300" aria-hidden="true" />
              <h3 className="mt-3 font-semibold">Loading your Vault</h3>
              <p className="mt-1 text-sm text-neutral-300">Your saved media will appear when the app is ready.</p>
            </div>
          ) : libraryStats.files === 0 && !filtersActive ? (
            <div className="rounded-2xl border border-neutral-800 bg-gradient-to-br from-rose-950/30 via-neutral-900 to-neutral-950 px-6 py-16 text-center">
              <Film className="mx-auto size-9 text-rose-400" aria-hidden="true" />
              <h3 className="mt-3 font-semibold">Your media vault is empty</h3>
              <p className="mt-1 text-sm text-neutral-400">Finished downloads appear here automatically.</p>
            </div>
          ) : filtered.length === 0 ? (
            <div className="rounded-2xl border border-neutral-800 bg-neutral-900/60 px-6 py-14 text-center">
              <Search className="mx-auto size-7 text-neutral-500" aria-hidden="true" />
              <p className="mt-3 text-sm text-neutral-300">No media match these filters.</p>
              <button type="button" onClick={resetFilters} className={button + " mt-4"}>Clear filters</button>
            </div>
          ) : (
            <div ref={mediaGridRef} aria-label="Saved media" className={libraryLayout === "grid"
              ? "grid grid-cols-[repeat(auto-fill,minmax(min(100%,205px),1fr))] items-stretch gap-4"
              : "flex flex-col gap-2"}>
              {filtered.map((item, index) => {
                const active = selectedKeys.length ? selectedKeysInView.has(item.key) : selected?.key === item.key;
                return <MediaCard key={item.key} item={item} index={index} active={active}
                  favorite={favoriteKeys.has(item.key)} favoriteDisabled={!canOrganize}
                  layout={libraryLayout} connection={connection}
                  onChoose={stableChooseItem} onOpen={stableOpenItem}
                  onToggleFavorite={stableToggleFavorite} onKeyDown={handleCardKeyDown}
                  onOpenContext={stableOpenContext} getMenu={stableGetMenu} />;
              })}
            </div>
          )}
          {hasMoreLibrary && <div className="flex items-center justify-center gap-2 py-3">
            <button type="button" className={button} onClick={loadMoreLibrary} disabled={loadingLibraryMore || refreshingLibrary} aria-busy={loadingLibraryMore || refreshingLibrary}>
              {loadingLibraryMore ? "Loading…" : "Load more (" + Math.max(0, libraryTotalFiles - libraryJobs.length) + " media remaining)"}
            </button>
            {refreshingLibrary && !loadingLibraryMore && <span role="status" className="text-xs text-neutral-400">Refreshing…</span>}
          </div>}
        </div>

        {inspectorOpen && selected && <ContextMenuArea label={`Media details: ${selected.title}`} items={mediaMenu(selected)}><aside tabIndex={0} aria-label="Selected media details" className="min-w-0 rounded-2xl border border-neutral-800 bg-[#141519] p-4 lg:col-start-2 xl:col-start-3 xl:row-start-1">
          <div className="mb-3 flex items-center justify-between">
            <p className="text-xs font-bold uppercase tracking-widest text-neutral-400">Media details</p>
            <button type="button" onClick={() => setInspectorOpen(false)} aria-label="Close media details" className="rounded-lg p-2 text-neutral-400 hover:bg-neutral-800 hover:text-white"><X className="size-4" /></button>
          </div>
          <MediaArtwork item={selected} variant="inspector" connection={connection} />
          <h3 className="mt-4 break-words text-lg font-bold leading-snug text-white">{selected.title}</h3>
          <p className="mt-1 flex items-center gap-2 text-sm text-neutral-400"><Users className="size-4 text-rose-400" />{selected.channel}</p>
          <p className="mt-1 truncate text-xs text-neutral-500" title={selected.job.title}>From {selected.job.title}</p>
          <div className="mt-4 flex flex-wrap gap-2 text-xs">
            <span className={"rounded-full border px-2.5 py-1 " + statusClass(selected.job.status)}>{statusLabels[selected.job.status]}</span>
            <span className="rounded-full border border-neutral-700 px-2.5 py-1 text-neutral-300">{selected.mediaType}</span>
            {selected.file.height ? <span className="rounded-full border border-neutral-700 px-2.5 py-1 text-neutral-300">{selected.file.height}p</span> : null}
          </div>
          <div className="mt-5 grid grid-cols-2 gap-3 border-y border-neutral-800 py-4 text-xs">
            <div><span className="text-neutral-500">File size</span><p className="mt-1 font-medium">{formatBytes(selected.file.size)}</p></div>
            <div><span className="text-neutral-500">Duration</span><p className="mt-1 font-medium">{selected.file.durationSeconds ? durationLabel(selected.file.durationSeconds) : "Unknown"}</p></div>
            <div><span className="text-neutral-500">Format</span><p className="mt-1 font-medium">{mediaFormat(selected.file)}</p></div>
            <div><span className="text-neutral-500">Added</span><p className="mt-1 font-medium">{dateLabel(selected.job.createdAt)}</p></div>
          </div>
          <div className="mt-4 text-xs">
            <p className="flex items-center gap-2 font-semibold"><FileText className="size-4 text-neutral-400" />File details</p>
            <p className="mt-3 text-neutral-500">Filename</p>
            <p className="mt-1 break-all text-neutral-200">{selected.file.outputName || selected.file.name}</p>
            <p className="mt-3 text-neutral-500">Relative location</p>
            <p className="mt-1 break-all text-neutral-200">{selected.file.outputRelativePath || "Not available"}</p>
            {selected.file.subtitleError && <p className="mt-3 text-amber-300">Caption warning: {userFacingMessage(selected.file.subtitleError)}</p>}
            {!selected.available && <p className="mt-3 text-amber-300">The published file is unavailable. Preview and filesystem actions are disabled.</p>}
          </div>
          <div className="mt-4 border-t border-neutral-800 pt-4">
            <p className="flex items-center gap-2 text-xs font-semibold"><Layers className="size-4 text-rose-400" />Collections</p>
            {collections.length === 0
              ? <p className="mt-2 text-xs text-neutral-500">Create a collection from the Vault sidebar to organize downloaded media.</p>
              : <div className="mt-2 max-h-36 space-y-1 overflow-y-auto">
                {collections.map(collection => <label key={collection.id} className={"flex items-center gap-2 rounded-lg px-2 py-2 text-xs text-neutral-300 " + (canOrganize ? "cursor-pointer hover:bg-neutral-800" : "opacity-60")}>
                  <input type="checkbox" aria-label={"Add " + selected.title + " to " + collection.name} disabled={!canOrganize} checked={collectionKeySets.get(collection.id)?.has(selected.key) ?? false}
                    onChange={event => setCollections(previous => toggleCollectionItem(previous, collection.id, selected.key, event.target.checked))}
                    className="accent-rose-500" />
                  <span className="min-w-0 flex-1 truncate">{collection.name}</span>
                </label>)}
              </div>}
          </div>
          <div className="mt-5 space-y-2 border-t border-neutral-800 pt-4">
            <button type="button" className="flex min-h-10 w-full items-center justify-center gap-2 rounded-xl bg-rose-600 px-4 text-sm font-bold text-white hover:bg-rose-500 disabled:opacity-40"
              disabled={actionDisabled(selected, busyKey, "preview")} onClick={() => openItem(selected)}>
              <Play className="size-4" />Preview
            </button>
            <div className="grid grid-cols-2 gap-2">
              <button type="button" className={button} disabled={actionDisabled(selected, busyKey, "reveal") || !selected.file.outputRelativePath}
                onClick={() => fileAction(selected, "reveal")}><FolderOpen className="size-3.5" />Reveal</button>
              <button type="button" className={button} disabled={actionDisabled(selected, busyKey, "copy-path") || !selected.file.outputRelativePath}
                onClick={() => fileAction(selected, "copy-path")}><Copy className="size-3.5" />Copy path</button>
              <button type="button" className={button} disabled={actionDisabled(selected, busyKey, "open-folder") || !selected.file.outputRelativePath}
                onClick={() => fileAction(selected, "open-folder")}><FolderOpen className="size-3.5" />Open folder</button>
              <button type="button" className={button} disabled={busyKey(selected.job.id) || !stoppedJob(selected.job)}
                title="Remove only this file from the vault index; keep the downloaded file"
                onClick={() => void jobAction(selected.job, "remove-library-item", selected.file.id)}><X className="size-3.5" />Forget item</button>
            </div>
            <div role="group" aria-label="Permanent deletion" className="!mt-6 space-y-3 border-t border-red-900/50 pt-5">
            <p className="text-xs font-semibold text-red-300">Permanent deletion</p>
            <button type="button" className={button + " min-h-11 w-full border-red-900/70 text-red-300 hover:border-red-700 hover:bg-red-950/40"}
              title="Permanently delete only the selected file"
              disabled={busyKey(selected.job.id) || !stoppedJob(selected.job) || !selected.available || !selected.file.outputRelativePath}
              onClick={() => void jobAction(selected.job, "delete-library-file", selected.file.id)}>
              <Trash2 className="size-4" />Delete selected file
            </button>
            <button type="button" className={button + " min-h-11 w-full border-red-900/70 text-red-300 hover:border-red-700 hover:bg-red-950/40"}
              title="Permanently delete every file belonging to this download job"
              disabled={busyKey(selected.job.id) || !stoppedJob(selected.job)} onClick={() => void jobAction(selected.job, "delete-all")}>
              <Trash2 className="size-4" />Delete entire download
            </button>
            <p className="text-xs text-amber-300">Deleting the selected file affects only that file. Deleting the entire download removes every file from that source, including media on unloaded Vault pages. Both actions require confirmation and cannot be undone.</p>
            </div>
            {!stoppedJob(selected.job) && <p className="text-xs text-neutral-400">Finished files are ready to preview. Stop the download before deleting or forgetting files.</p>}
            {(selected.job.status === "partial" || selected.job.status === "failed" || selected.job.status === "cancelled") &&
              <button type="button" className={button + " w-full"} disabled={busyKey(selected.job.id)} onClick={() => void jobAction(selected.job, "retry")}>
                <RefreshCw className="size-4" />Retry job
              </button>}
          </div>
        </aside></ContextMenuArea>}
      </div>
      {!inspectorOpen && selected && <button type="button" className={button + " fixed bottom-5 right-5 z-20 shadow-xl"} onClick={() => setInspectorOpen(true)}>
        <Activity className="size-4" />Show details
      </button>}
      <p className="sr-only">Vault shortcuts: Control or Command F to search. Control or Command A selects all visible media. Shift selects ranges, Control or Command toggles individual items, arrows navigate, Enter previews, and Escape clears selection.</p>
    </section></ContextMenuArea>
  );
});
