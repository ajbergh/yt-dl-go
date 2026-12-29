/**
 * New-download options, queued work order, and per-item progress/actions.
 * Draft/queue mutations are supplied by the parent; local state tracks bulk
 * selection and the open settings editor. Playlist rows share job-level commands.
 */
import { useSensor, useSensors, KeyboardSensor, PointerSensor, DndContext, closestCenter, type DragEndEvent } from "@dnd-kit/core";
import { SortableContext, sortableKeyboardCoordinates, verticalListSortingStrategy } from "@dnd-kit/sortable";
import { memo, useCallback, useLayoutEffect, useMemo, useRef, useState, type Dispatch, type FormEvent, type SetStateAction } from "react";
import {
  AlertCircle, ArrowDownToLine, ChevronDown, CircleHelp, DownloadCloud, Film, Layers, ListVideo,
  LoaderCircle, Pause, Play, RefreshCw, Search, Trash2, X,
} from "lucide-react";
import { formatBytes, isActive, type AppSettings, type DownloadJob, type QueueItem, type Quality, type VideoStrategy } from "../lib/downloader";
import {
  SortableQueueOrderRow, approximateMP3Bytes, button, dateLabel, durationLabel, etaLabel, field,
  inspectedVideoID, panel, playlistEntries, primaryButton, qualityLabels, selectablePlaylistEntries,
  selectedPlaylistEntries, statusClass, statusLabels, videoStrategyLabels, type Draft, type QueueFilter, type QueueRow,
} from "../components/downloader/view-model";
import type { JobConfigurationPatch } from "../hooks/use-jobs";
import { userFacingMessage } from "../lib/messages";
import { ContextMenuArea, type ContextMenuItem } from "../components/context-menu";

type QueueJobAction = "pause" | "resume" | "cancel" | "retry" | "remove" | "forget-history";

type QueuePageProps = {
  url: string;
  setUrl: Dispatch<SetStateAction<string>>;
  batchMode: boolean;
  setBatchMode: Dispatch<SetStateAction<boolean>>;
  drafts: Draft[];
  setDrafts: Dispatch<SetStateAction<Draft[]>>;
  serviceReady: boolean;
  inspecting: boolean;
  inspectLinks: () => void | Promise<void>;
  formError: string;
  setFormError: Dispatch<SetStateAction<string>>;
  mp3Supported: boolean;
  settings: AppSettings;
  applyMediaTypeToAll: (mediaType: Draft["mediaType"]) => void;
  applyQualityToAll: (quality: Quality) => void;
  applyVideoStrategyToAll: (strategy: Draft["selectedVideoStrategy"]) => void;
  applyAudioFormatToAll: (format: Draft["audioFormat"]) => void;
  applyAudioBitrateToAll: (bitrate: string) => void;
  applyCategoryToAll: (category: string) => void;
  updatePlaylistSelection: (draftIndex: number, indexes: number[]) => void;
  togglePlaylistEntry: (draftIndex: number, playlistIndex: number, selected: boolean) => void;
  rightsConfirmed: boolean;
  setRightsConfirmed: Dispatch<SetStateAction<boolean>>;
  startPaused: boolean;
  setStartPaused: Dispatch<SetStateAction<boolean>>;
  submitting: boolean;
  addDownloads: (event: FormEvent) => void | Promise<void>;
  visibleQueueRows: QueueRow[];
  activeCount: number;
  totalCurrentSpeed: number;
  completedQueueCount: number;
  queuedCount: number;
  jobs: DownloadJob[];
  batchAction: (action: "pause" | "resume") => void | Promise<void>;
  clearCompleted: () => void;
  queuedJobsOrdered: DownloadJob[];
  reorderQueuedJobs: (event: DragEndEvent) => void | Promise<void>;
  reorderPlaylistItems: (job: DownloadJob, event: DragEndEvent) => void | Promise<void>;
  busyAction: string;
  busyActions?: string[];
  downloadNext: (job: DownloadJob) => void | Promise<void>;
  queueFilter: QueueFilter;
  setQueueFilter: Dispatch<SetStateAction<QueueFilter>>;
  search: string;
  setSearch: Dispatch<SetStateAction<string>>;
  filteredQueue: QueueRow[];
  retryPlaylistItem: (job: DownloadJob, item: QueueItem) => void | Promise<void>;
  retryAllFailedItems: (job: DownloadJob) => void | Promise<void>;
  updateJobConfiguration: (job: DownloadJob, patch: JobConfigurationPatch) => void | Promise<void>;
  bulkJobAction: (action: "pause" | "resume" | "cancel" | "delete", jobIds: string[]) => Promise<string[] | null>;
  saveFile: (job: DownloadJob, fileId?: string | string[]) => void | Promise<void>;
  jobAction: (job: DownloadJob, action: QueueJobAction) => void | Promise<void>;
};

export function QueuePage({
  url, setUrl, batchMode, setBatchMode, drafts, setDrafts, serviceReady, inspecting, inspectLinks,
  formError, setFormError, mp3Supported, settings, applyMediaTypeToAll, applyQualityToAll, applyVideoStrategyToAll, applyAudioFormatToAll,
  applyAudioBitrateToAll, applyCategoryToAll, updatePlaylistSelection, togglePlaylistEntry,
  rightsConfirmed, setRightsConfirmed, startPaused, setStartPaused, submitting, addDownloads, visibleQueueRows, activeCount,
  totalCurrentSpeed, completedQueueCount, queuedCount, jobs, batchAction, clearCompleted,
  queuedJobsOrdered, reorderQueuedJobs, reorderPlaylistItems, busyAction, busyActions, downloadNext: downloadNextInput, queueFilter,
  setQueueFilter, search, setSearch, filteredQueue, retryPlaylistItem: retryPlaylistItemInput, retryAllFailedItems: retryAllFailedItemsInput, updateJobConfiguration: updateJobConfigurationInput,
  bulkJobAction, saveFile: saveFileInput, jobAction: jobActionInput,
}: QueuePageProps) {
  const jobAction = useQueueCommand(jobActionInput);
  const saveFile = useQueueCommand(saveFileInput);
  const retryPlaylistItem = useQueueCommand(retryPlaylistItemInput);
  const retryAllFailedItems = useQueueCommand(retryAllFailedItemsInput);
  const updateJobConfiguration = useQueueCommand(updateJobConfigurationInput);
  const downloadNext = useQueueCommand(downloadNextInput);
  const draftTaskCount = drafts.reduce((count, draft) => count + (draft.kind === "playlist" ? selectedPlaylistEntries(draft).length : 1), 0);
  const [selectedJobIDs, setSelectedJobIDs] = useState<string[]>([]);
  const visibleJobIDs = useMemo(() => new Set(filteredQueue.map(row => row.job.id)), [filteredQueue]);
  const selectedVisibleJobIDs = useMemo(() => selectedJobIDs.filter(id => visibleJobIDs.has(id)), [selectedJobIDs, visibleJobIDs]);
  const [editingJobID, setEditingJobID] = useState("");
  const firstVisibleItems = useMemo(() => {
    const map = new Map<string, number>();
    for (const { job, item } of filteredQueue) if (!map.has(job.id)) map.set(job.id, item.index);
    return map;
  }, [filteredQueue]);
  const queuedFirstId = queuedJobsOrdered[0]?.id ?? "";
  const busyKey = (key: string) => busyAction === key || Boolean(busyActions?.includes(key));

  function orderJobMenu(job: DownloadJob): ContextMenuItem[] {
    const disabled = !serviceReady || Boolean(busyAction);
    const batch = job.kind === "playlist";
    const entries: ContextMenuItem[] = [];
    const command = (label: string, action: QueueJobAction, danger = false) => entries.push({ label, action: () => jobAction(job, action), disabled, danger });
    if (["queued", "downloading", "processing"].includes(job.status)) command(batch ? "Pause playlist" : "Pause", "pause");
    if (job.status === "paused") command(batch ? "Resume playlist" : "Resume", "resume");
    if (isActive(job) || job.status === "paused") command(batch ? "Cancel playlist" : "Cancel", "cancel", true);
    if (job.status === "queued") entries.push({ label: "Download next", action: () => downloadNext(job), disabled: disabled || queuedFirstId === job.id });
    if (job.status === "queued" || job.status === "paused") entries.push({ label: "Edit queued settings", disabled, action: () => {
      setEditingJobID(job.id);
      window.requestAnimationFrame(() => document.getElementById(`queue-job-${job.id}`)?.scrollIntoView({ block: "nearest" }));
    } });
    if (["failed", "cancelled", ...(batch ? ["partial"] : [])].includes(job.status)) command(batch ? "Retry playlist" : "Retry", "retry");
    if (["completed", "partial", "failed", "cancelled"].includes(job.status)) command("Forget history", "forget-history", true);
    if (job.status === "failed" && !batch) command("Remove", "remove", true);
    return entries;
  }
  const queueSensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 5 } }),
    useSensor(KeyboardSensor, { coordinateGetter: sortableKeyboardCoordinates }),
  );


  return (
<>
            <section id="new-download" className={`${panel} scroll-mt-24 overflow-hidden`} aria-labelledby="new-download-heading">
              <div className="grid md:grid-cols-[4.5rem_1fr]">
                <div className="hidden items-start justify-center bg-rose-600 py-8 text-white md:flex"><DownloadCloud className="size-6" aria-hidden="true" /></div>
                <form onSubmit={addDownloads} className="min-w-0 p-5 sm:p-7">
                  <div className="mb-5 flex flex-wrap items-start justify-between gap-3">
                    <div>
                      <h2 id="new-download-heading" className="text-2xl font-bold tracking-tight">New download</h2>
                      <p className="mt-1 text-xs text-neutral-400">Choose a video or playlist, then pick the quality and format.</p>
                    </div>
                    <div className="flex items-center rounded-lg border border-neutral-800 bg-neutral-950 p-1 text-xs">
                      <button type="button" aria-pressed={!batchMode} onClick={() => setBatchMode(false)} className={`rounded-md px-3 py-1.5 font-semibold ${!batchMode ? "bg-neutral-800 text-white" : "text-neutral-400 hover:text-white"}`}>Single link</button>
                      <button type="button" aria-pressed={batchMode} onClick={() => setBatchMode(true)} className={`rounded-md px-3 py-1.5 font-semibold ${batchMode ? "bg-neutral-800 text-white" : "text-neutral-400 hover:text-white"}`}>Multiple links</button>
                    </div>
                  </div>

                   <div className="grid items-center gap-x-3 sm:grid-cols-[1fr_auto]">
                     <div className="min-w-0">
                    <label className="min-w-0 text-xs font-semibold text-neutral-300" htmlFor="video-url">Video or playlist link{batchMode ? "s" : ""}
                       {batchMode ? <textarea id="video-url" aria-invalid={Boolean(formError)} aria-describedby="video-url-feedback" rows={3} value={url} onChange={event => { setUrl(event.target.value); setFormError(""); }} placeholder="One YouTube link per line" autoComplete="off" spellCheck={false} className={`${field} mt-2 resize-y font-mono text-xs ${formError ? "border-red-400 focus:border-red-400" : ""}`} />
                         : <input id="video-url" aria-invalid={Boolean(formError)} aria-describedby="video-url-feedback" type="url" value={url} onChange={event => { setUrl(event.target.value); setFormError(""); }} placeholder="Paste a YouTube video or playlist URL" autoComplete="off" spellCheck={false} className={`${field} mt-2 min-h-12 ${formError ? "border-red-400 focus:border-red-400" : ""}`} />}
                    </label>
                     <p id="video-url-feedback" aria-live="polite" className={`min-h-12 py-1 text-xs leading-5 ${formError ? "text-red-300" : "text-neutral-400"}`}>{formError || (!url.trim() ? "Paste a YouTube link to enable View options." : "Use a complete YouTube link, including https://")}</p>
                     </div>
                     <button type="button" aria-describedby="video-url-feedback" onClick={() => void inspectLinks()} disabled={!serviceReady || inspecting || !url.trim()} className={`${button} min-h-12 px-4 sm:-mt-6`}>
                      {inspecting ? <LoaderCircle className="size-4 animate-spin" aria-hidden="true" /> : <Search className="size-4 text-rose-400" aria-hidden="true" />}
                      {inspecting ? "Loading…" : "View options"}
                    </button>
                   </div>
                  <p className="mt-2 flex items-start gap-1.5 text-xs text-neutral-400"><CircleHelp className="mt-0.5 size-3 shrink-0" aria-hidden="true" />Playlist items download in order. Private or unavailable videos may be skipped.</p>

                  {!serviceReady && <div className="mt-4 rounded-xl border border-amber-800/60 bg-amber-950/30 p-3 text-xs text-amber-200">The app is starting. You can add downloads in a moment.</div>}

                  {drafts.length > 0 && <div className="mt-5 space-y-3 border-t border-neutral-800 pt-4">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div><h3 className="text-xs font-bold uppercase tracking-wider text-neutral-300">Download options</h3><p className="mt-1 text-xs text-neutral-400">Choose the quality, format, and items you want to download.</p></div>
                      <span className="rounded-full bg-neutral-800 px-2 py-1 text-xs text-neutral-300">{draftTaskCount} download{draftTaskCount === 1 ? "" : "s"}</span>
                    </div>
                    {drafts.length > 1 && <div className="rounded-xl border border-neutral-800 bg-neutral-900/70 p-3">
                      <div className="mb-2 flex items-center justify-between gap-2"><div><p className="text-xs font-bold text-neutral-200">Apply to all inspected items</p><p className="mt-0.5 text-xs text-neutral-400">Batch values update eligible items now; each card can still be overridden afterward.</p></div><Layers className="size-4 text-rose-400" aria-hidden="true" /></div>
                      <div className="grid gap-2 sm:grid-cols-2 lg:grid-cols-6">
                        <select aria-label="Apply media type to all" defaultValue="" onChange={event => { if (event.target.value) applyMediaTypeToAll(event.target.value as Draft["mediaType"]); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>Media type…</option><option value="video">All video</option><option value="audio">All eligible audio</option>
                        </select>
                        <select aria-label="Apply quality to all" defaultValue="" onChange={event => { if (event.target.value) applyQualityToAll(event.target.value as Quality); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>Video quality…</option>{(Object.entries(qualityLabels) as [Quality, string][]).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
                        </select>
                        <select aria-label="Apply video format to all" defaultValue="" onChange={event => { if (event.target.value) applyVideoStrategyToAll(event.target.value as Draft["selectedVideoStrategy"]); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>Video format…</option>{(Object.entries(videoStrategyLabels) as [Draft["selectedVideoStrategy"], string][]).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
                        </select>
                        <select aria-label="Apply audio format to all" defaultValue="" onChange={event => { if (event.target.value) applyAudioFormatToAll(event.target.value as Draft["audioFormat"]); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>Audio format…</option><option value="mp3" disabled={!mp3Supported}>MP3</option><option value="m4a">M4A · original AAC</option>
                        </select>
                        <select aria-label="Apply MP3 bitrate to all" defaultValue="" onChange={event => { if (event.target.value) applyAudioBitrateToAll(event.target.value); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>MP3 bitrate…</option>{["128k", "192k", "256k", "320k"].map(value => <option key={value} value={value}>{value}</option>)}
                        </select>
                        <select aria-label="Apply category to all" defaultValue="" onChange={event => { if (event.target.value) applyCategoryToAll(event.target.value); event.currentTarget.value = ""; }} className={`${field} py-2 text-xs`}>
                          <option value="" disabled>Category…</option>{settings.userCategories.map(category => <option key={category} value={category}>{category}</option>)}
                        </select>
                      </div>
                    </div>}
                    {drafts.map((draft, index) => <ContextMenuArea key={`${draft.url}-${index}`} label={`Download options: ${draft.title}`} items={[
                      { label: "Remove from new downloads", disabled: submitting, action: () => setDrafts(previous => previous.filter((_, itemIndex) => itemIndex !== index)) },
                      ...(draft.kind === "playlist" ? [
                        { label: "Select all available items", disabled: submitting, action: () => updatePlaylistSelection(index, selectablePlaylistEntries(draft).map(entry => entry.index!)) },
                        { label: "Deselect all items", disabled: submitting, action: () => updatePlaylistSelection(index, []) },
                      ] : []),
                    ]}><article tabIndex={0} className="grid gap-3 rounded-xl border border-neutral-800 bg-neutral-950/60 p-3 sm:grid-cols-[8rem_1fr_12rem] sm:items-center">
                      {draft.thumbnailUrl ? <img src={draft.thumbnailUrl} alt="" referrerPolicy="no-referrer" className="aspect-video w-full rounded-lg bg-neutral-900 object-cover sm:w-32" />
                        : <div className="grid aspect-video w-full place-items-center rounded-lg bg-neutral-900 text-neutral-400 sm:w-32">{draft.kind === "playlist" ? <ListVideo className="size-7" aria-hidden="true" /> : <Film className="size-7" aria-hidden="true" />}</div>}
                      <div className="min-w-0">
                        <div className="mb-1 flex flex-wrap items-center gap-1.5 text-xs text-neutral-400"><span className="rounded bg-neutral-800 px-1.5 py-0.5 uppercase">{draft.kind}</span>{draft.author && <span>{draft.author}</span>}{draft.publishDate && <span>· {dateLabel(draft.publishDate)}</span>}</div>
                        <h4 className="break-words text-sm font-semibold text-white">{draft.title || "Untitled YouTube media"}</h4>
                        <p className="mt-1 text-xs text-neutral-400">{draft.kind === "playlist" ? `${draft.itemCount ?? 0} items found` : durationLabel(draft.durationSeconds)}</p>
                        {draft.note && <p className="mt-1 text-xs leading-relaxed text-amber-300/80">{userFacingMessage(draft.note)}</p>}
                      </div>
                      <div className="space-y-2">
                        <label className="block text-xs font-medium text-neutral-400">Download as
                          <select aria-label={`Media type for ${draft.title || `item ${index + 1}`}`} value={draft.mediaType} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, mediaType: event.target.value as Draft["mediaType"], ...(event.target.value === "audio" && !mp3Supported ? { audioFormat: "m4a" as const } : {}) } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            <option value="video">Video</option>
                            <option value="audio" disabled={!draft.audioOnlyAvailable}>Audio only{!draft.audioOnlyAvailable ? " (unavailable)" : ""}</option>
                          </select>
                        </label>
                        {draft.mediaType === "audio" ? <><label className="block text-xs font-medium text-neutral-400">Audio format
                          <select aria-label={`Audio format for ${draft.title || `item ${index + 1}`}`} value={draft.audioFormat} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, audioFormat: event.target.value as Draft["audioFormat"], ...(event.target.value === "m4a" ? { splitByChapter: false } : {}) } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            <option value="mp3" disabled={!mp3Supported}>MP3 · tagged</option><option value="m4a">M4A · original AAC</option>
                          </select>
                        </label>{draft.audioFormat === "mp3" && <label className="block text-xs font-medium text-neutral-400">MP3 bitrate
                          <select aria-label={`MP3 bitrate for ${draft.title || `item ${index + 1}`}`} value={draft.audioBitrate} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, audioBitrate: event.target.value } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            {["128k", "192k", "256k", "320k"].map(value => <option key={value} value={value}>{value}</option>)}
                          </select>
                        </label>}{draft.audioFormat === "mp3" && <label className="flex items-center gap-2 text-xs font-medium text-neutral-300"><input type="checkbox" checked={draft.splitByChapter} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, splitByChapter: event.target.checked } : item))} className="accent-sky-500" />Split into chapter files when chapters are available</label>}</> : <><label className="block text-xs font-medium text-neutral-400">Maximum quality
                          <select aria-label={`Quality for ${draft.title || `item ${index + 1}`}`} value={draft.selectedQuality} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, selectedQuality: event.target.value as Quality } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            {(draft.availableQualities ?? (draft.kind === "playlist"
                              ? (Object.entries(qualityLabels) as [Quality, string][]).map(([value, label]) => ({ value, label, height: 0 }))
                              : [{ value: "best" as const, label: "Best available", height: 0 }])).map(option => <option key={option.value} value={option.value}>{option.label}</option>)}
                          </select>
                        </label>
                        <label className="block text-xs font-medium text-neutral-400">Video format
                          <select aria-label={`Video format for ${draft.title || `item ${index + 1}`}`} value={draft.selectedVideoStrategy} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, selectedVideoStrategy: event.target.value as Draft["selectedVideoStrategy"] } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            {(Object.entries(videoStrategyLabels) as [Draft["selectedVideoStrategy"], string][]).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
                          </select>
                          <span className="mt-1 block text-xs leading-relaxed text-neutral-400">{draft.selectedVideoStrategy === "compatibility" ? "Strict MP4 output; may use a lower resolution when H.264/AAC is the highest compatible option." : draft.selectedVideoStrategy === "best" ? "Automatically chooses the highest-quality available MP4 or WebM file." : `Prefers ${draft.selectedVideoStrategy.toUpperCase()} WebM; falls back transparently when unavailable.`}</span>
                        </label></>}
                        <label className="block text-xs font-medium text-neutral-400">Captions
                          <select aria-label={`Captions for ${draft.title || `item ${index + 1}`}`} value={draft.subtitleLanguage} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, subtitleLanguage: event.target.value } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            <option value="">None</option>
                            {(draft.captionTracks ?? []).map(track => <option key={track.languageCode} value={track.languageCode}>{track.label}{track.autoGenerated ? " · auto" : ""}</option>)}
                          </select>
                        </label>
                        {draft.subtitleLanguage && <label className="block text-xs font-medium text-neutral-400">Caption format
                          <select aria-label={`Caption format for ${draft.title || `item ${index + 1}`}`} value={draft.subtitleFormat} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, subtitleFormat: event.target.value as Draft["subtitleFormat"] } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            <option value="vtt">WebVTT (.vtt)</option>
                            <option value="srt">SubRip (.srt)</option>
                          </select>
                        </label>}
                        <label className="block text-xs font-medium text-neutral-400">Category
                          <select aria-label={`Category for ${draft.title || `item ${index + 1}`}`} value={draft.category} onChange={event => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, category: event.target.value } : item))} className={`${field} mt-1.5 py-2 text-xs`}>
                            {settings.userCategories.map(category => <option key={category} value={category}>{category}</option>)}
                          </select>
                        </label>
                      </div>
                      {draft.kind === "playlist" && <div className="space-y-2 border-t border-neutral-800 pt-3 sm:col-span-3">
                        {(() => {
                          const selectable = selectablePlaylistEntries(draft);
                          const selected = selectedPlaylistEntries(draft);
                          const estimate = approximateMP3Bytes(draft);
                          return <>
                            <div className="flex flex-wrap items-center justify-between gap-2">
                              <div>
                                <p className="text-xs font-semibold text-neutral-200">{selected.length} of {selectable.length} selectable playlist items selected</p>
                                <p className="mt-0.5 text-xs text-neutral-400">{draft.itemCount ?? playlistEntries(draft).length} items found in this playlist{estimate > 0 ? ` · Approx. MP3 output ${formatBytes(estimate)}` : ""}</p>
                              </div>
                              <div className="flex flex-wrap gap-1.5">
                                <button type="button" className={button} onClick={() => updatePlaylistSelection(index, selectable.map(item => item.index!))}>Select all</button>
                                <button type="button" className={button} onClick={() => updatePlaylistSelection(index, [])}>Clear all</button>
                                <button type="button" className={button} aria-expanded={draft.playlistExpanded} onClick={() => setDrafts(previous => previous.map((item, itemIndex) => itemIndex === index ? { ...item, playlistExpanded: !item.playlistExpanded } : item))}>{draft.playlistExpanded ? "Hide items" : "Choose items"}</button>
                              </div>
                            </div>
                            {draft.playlistExpanded && <div className="max-h-72 space-y-1 overflow-y-auto rounded-lg border border-neutral-800 bg-neutral-950 p-2">
                              {playlistEntries(draft).map((entry, entryOffset) => {
                                const originalIndex = entry.index ?? entryOffset + 1;
                                const selectableEntry = Number.isInteger(entry.index) && originalIndex > 0 && inspectedVideoID.test(entry.id);
                                const checked = selectableEntry && draft.selectedPlaylistIndexes.includes(originalIndex);
                                return <label key={`${entry.id || "unavailable"}-${originalIndex}`} className={`flex items-center gap-3 rounded-md px-2 py-2 ${selectableEntry ? "cursor-pointer hover:bg-neutral-900" : "cursor-not-allowed opacity-50"}`}>
                                  <input type="checkbox" aria-label={`Select playlist item ${originalIndex}`} checked={checked} disabled={!selectableEntry} onChange={event => togglePlaylistEntry(index, originalIndex, event.target.checked)} className="size-4 shrink-0 accent-rose-600" />
                                  {entry.thumbnailUrl ? <img src={entry.thumbnailUrl} alt="" referrerPolicy="no-referrer" className="aspect-video w-16 shrink-0 rounded bg-neutral-900 object-cover" /> : <div className="grid aspect-video w-16 shrink-0 place-items-center rounded bg-neutral-900 text-neutral-400"><Film className="size-3.5" aria-hidden="true" /></div>}
                                  <span className="min-w-0 flex-1"><span className="block truncate text-xs font-medium text-neutral-200">#{originalIndex} · {entry.title || "Unavailable playlist item"}</span><span className="mt-0.5 block truncate text-xs text-neutral-400">{entry.author || (selectableEntry ? "YouTube" : "Unavailable")} {entry.durationSeconds ? `· ${durationLabel(entry.durationSeconds)}` : ""}</span></span>
                                </label>;
                              })}
                            </div>}
                          </>;
                        })()}
                      </div>}
                    </article></ContextMenuArea>)}
                    <label className="flex cursor-pointer items-start gap-2.5 border-t border-neutral-800 pt-3 text-xs text-neutral-300">
                      <input type="checkbox" aria-label="Confirm download rights" checked={rightsConfirmed} onChange={event => setRightsConfirmed(event.target.checked)} className="mt-0.5 size-4 shrink-0 accent-rose-600" />
                      <span>I own this content or have permission to download it.</span>
                    </label>
                    <label className="flex cursor-pointer items-start gap-2.5 pt-2 text-xs text-neutral-300">
                      <input type="checkbox" aria-label="Add as paused" checked={startPaused} onChange={event => setStartPaused(event.target.checked)} className="mt-0.5 size-4 shrink-0 accent-rose-600" />
                      <span>Add as paused. Downloads stay in the queue until you resume them.</span>
                    </label>
                    <div className="flex flex-wrap items-center justify-between gap-3">
                      <button type="button" onClick={() => { setDrafts([]); setRightsConfirmed(false); }} className="px-2 py-2 text-xs text-neutral-400 hover:text-white">Clear options</button>
                      <button type="submit" disabled={submitting || !serviceReady || !rightsConfirmed || drafts.some(draft => draft.kind === "playlist" && draft.selectedPlaylistIndexes.length === 0)} className={primaryButton}>
                        {submitting && <LoaderCircle className="size-4 animate-spin" aria-hidden="true" />}
                        {submitting ? "Adding…" : `Add ${draftTaskCount} to queue`}<ChevronDown className="size-3.5 -rotate-90" aria-hidden="true" />
                      </button>
                    </div>
                  </div>}
                </form>
              </div>
            </section>

            <ContextMenuArea label="Queue" items={[
              { label: "Pause all downloads", disabled: !serviceReady || Boolean(busyAction) || !jobs.some(job => isActive(job)), action: () => batchAction("pause") },
              { label: "Resume all paused downloads", disabled: !serviceReady || Boolean(busyAction) || !jobs.some(job => job.status === "paused"), action: () => batchAction("resume") },
              { label: "Clear completed", disabled: !serviceReady || Boolean(busyAction) || !completedQueueCount, action: clearCompleted },
              { label: "Clear queue filters", disabled: !search && queueFilter === "all", action: () => { setSearch(""); setQueueFilter("all"); } },
            ]}><section aria-labelledby="queue-heading" className="space-y-3" tabIndex={0}>
              <div className="flex flex-wrap items-end justify-between gap-3">
                 <div><h2 id="queue-heading" className="text-xl font-bold">Downloads <span className="ml-1 text-sm font-medium text-neutral-400">({visibleQueueRows.length})</span></h2><p className="mt-1 text-xs text-neutral-400">{activeCount} / {settings.maxConcurrentDownloads} active · {formatBytes(totalCurrentSpeed)}/s combined</p></div>
                <div className="flex flex-wrap gap-2">
                  <button type="button" className={button} onClick={() => void batchAction("pause")} disabled={!serviceReady || Boolean(busyAction) || !jobs.some(job => job.status === "queued" || job.status === "downloading" || job.status === "processing")}><Pause className="size-3.5" aria-hidden="true" />Pause all</button>
                  <button type="button" className={button} onClick={() => void batchAction("resume")} disabled={!serviceReady || Boolean(busyAction) || !jobs.some(job => job.status === "paused")}><Play className="size-3.5" aria-hidden="true" />Resume all</button>
                  <button type="button" className={button} onClick={clearCompleted} disabled={!serviceReady || Boolean(busyAction) || completedQueueCount === 0}><Trash2 className="size-3.5" aria-hidden="true" />Clear completed{completedQueueCount > 0 ? ` (${completedQueueCount})` : ""}</button>
                </div>
              </div>

              {selectedVisibleJobIDs.length > 0 && <div className={`${panel} flex flex-wrap items-center gap-2 p-3`}>
                <span className="mr-auto text-xs text-neutral-300">{selectedVisibleJobIDs.length} job{selectedVisibleJobIDs.length === 1 ? "" : "s"} selected</span>
                <button type="button" className={button} aria-label="Pause selected jobs" disabled={!serviceReady || Boolean(busyAction)} onClick={() => void bulkJobAction("pause", selectedVisibleJobIDs)}><Pause className="size-3.5" aria-hidden="true" />Pause</button>
                <button type="button" className={button} aria-label="Resume selected jobs" disabled={!serviceReady || Boolean(busyAction)} onClick={() => void bulkJobAction("resume", selectedVisibleJobIDs)}><Play className="size-3.5" aria-hidden="true" />Resume</button>
                <button type="button" className={button} aria-label="Cancel selected jobs" disabled={!serviceReady || Boolean(busyAction)} onClick={() => void bulkJobAction("cancel", selectedVisibleJobIDs)}><X className="size-3.5" aria-hidden="true" />Cancel</button>
                <button type="button" className={button} aria-label="Delete selected jobs" disabled={!serviceReady || Boolean(busyAction)} onClick={async () => { const deleted = await bulkJobAction("delete", selectedVisibleJobIDs); if (deleted) setSelectedJobIDs(previous => previous.filter(id => !deleted.includes(id))); }}><Trash2 className="size-3.5" aria-hidden="true" />Delete</button>
                <button type="button" className="px-2 py-1 text-xs text-neutral-400 hover:text-white" onClick={() => setSelectedJobIDs([])}>Clear selection</button>
              </div>}

              <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-rose-900/50 bg-rose-950/20 px-4 py-3 text-xs">
                <div className="flex items-center gap-2 text-neutral-300"><span className={`size-2 rounded-full ${activeCount > 0 ? "animate-pulse bg-rose-500" : "bg-neutral-600"}`} /><span className="font-semibold">{activeCount > 0 ? "Batch in progress" : queuedCount > 0 ? "Queue ready" : "Queue idle"}</span><span className="text-neutral-400">{activeCount} active · {queuedCount} queued</span></div>
                <div className="flex items-center gap-4 font-mono text-xs"><span className="text-emerald-300">{formatBytes(totalCurrentSpeed)}/s</span><span className="text-neutral-400">Up to {settings.maxConcurrentDownloads} at once</span></div>
              </div>

              {queuedJobsOrdered.length > 0 && <div className={`${panel} space-y-3 p-3`}>
                <div className="flex flex-wrap items-start justify-between gap-2"><div><p className="text-xs font-bold uppercase tracking-wider text-neutral-300">Queued work order</p><p className="mt-1 text-xs text-neutral-400">Drag queued jobs or playlist items. Active downloads stay in place.</p></div><span className="rounded-full bg-neutral-800 px-2 py-1 text-xs text-neutral-300">{queuedCount} queued download{queuedCount === 1 ? "" : "s"}</span></div>
                <DndContext sensors={queueSensors} collisionDetection={closestCenter} onDragEnd={event => void reorderQueuedJobs(event)}>
                  <SortableContext items={queuedJobsOrdered.map(job => `job:${job.id}`)} strategy={verticalListSortingStrategy}>
                    <div className="space-y-2">
                      {queuedJobsOrdered.map((job, jobIndex) => {
                        const playlistItems = (job.items ?? []).filter(item => (item.playlistIndex ?? 0) > 0);
                        const nested = job.kind === "playlist" && playlistItems.length > 1
                          ? <DndContext sensors={queueSensors} collisionDetection={closestCenter} onDragEnd={event => void reorderPlaylistItems(job, event)}>
                              <SortableContext items={playlistItems.map(item => `item:${job.id}:${item.playlistIndex}`)} strategy={verticalListSortingStrategy}>
                                <div className="space-y-1.5">
                                  {playlistItems.map(item => <SortableQueueOrderRow key={item.playlistIndex} id={`item:${job.id}:${item.playlistIndex}`} label={item.title} detail={`Original playlist #${item.playlistIndex} · queue item ${item.index}`} />)}
                                </div>
                              </SortableContext>
                            </DndContext>
                          : undefined;
                        return <ContextMenuArea key={job.id} label={`Queue order: ${job.title}`} items={orderJobMenu(job)}><SortableQueueOrderRow id={`job:${job.id}`} label={job.title} detail={`Queue #${jobIndex + 1} · ${job.kind === "playlist" ? `${job.items?.length ?? 0} selected items` : "single video"}`} below={nested}>
                          <button type="button" className={button} disabled={jobIndex === 0 || busyKey(`${job.id}:next`)} onClick={() => void downloadNext(job)}>Download next</button>
                        </SortableQueueOrderRow></ContextMenuArea>;
                      })}
                    </div>
                  </SortableContext>
                </DndContext>
              </div>}

              <div className={`${panel} flex flex-wrap items-center justify-between gap-3 p-3`}>
                <div className="grid w-full grid-cols-2 gap-1 rounded-lg border border-neutral-800 bg-neutral-950 p-1 min-[480px]:flex min-[480px]:w-auto">
                  {(["all", "active", "queued", "completed"] as const).map(value => {
                    const count = value === "all" ? visibleQueueRows.length : value === "active" ? activeCount : value === "queued" ? queuedCount : completedQueueCount;
                    return <button key={value} type="button" aria-pressed={queueFilter === value} onClick={() => setQueueFilter(value)} className={`rounded-md px-2.5 py-1.5 text-xs font-semibold capitalize ${queueFilter === value ? "bg-neutral-800 text-white" : "text-neutral-400 hover:text-neutral-200"}`}>{value} ({count})</button>;
                  })}
                </div>
                <label className="relative min-w-48 flex-1 sm:max-w-xs"><Search className="absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-neutral-400" aria-hidden="true" /><input aria-label="Search queue" className={`${field} py-2 pl-9 text-xs`} value={search} onChange={event => setSearch(event.target.value)} placeholder="Search queue…" /></label>
              </div>

              {filteredQueue.length === 0 ? <div className={`${panel} px-5 py-12 text-center`}>
                <div className="mx-auto mb-3 grid size-12 place-items-center rounded-2xl bg-neutral-800 text-neutral-400"><Layers className="size-5" aria-hidden="true" /></div>
                <h3 className="text-sm font-semibold text-neutral-200">{jobs.length === 0 ? "No downloads yet" : visibleQueueRows.length === 0 ? "Queue is clear" : "No videos match this filter"}</h3>
                <p className="mx-auto mt-1 max-w-md text-xs leading-relaxed text-neutral-400">{visibleQueueRows.length === 0 && jobs.length > 0 ? "Cleared downloads remain in your vault. Add another link to start a download." : serviceReady ? "Add a link to start downloading. Progress will appear here." : "Your saved history is loading. Downloads will be available shortly."}</p>
              </div> : <div className="space-y-2.5">
                {filteredQueue.map(({ job, item }) => {
                  const firstVisible = firstVisibleItems.get(job.id) === item.index;
                  return <QueueDownloadRow key={`${job.id}:${item.index}`} job={job} item={item} firstVisible={firstVisible} serviceReady={serviceReady} queuedFirstId={queuedFirstId} busyAction={busyAction} busyActions={busyActions} editing={firstVisible && editingJobID === job.id} selected={selectedJobIDs.includes(job.id)} busyEditing={busyKey(`${job.id}:configuration`)} setEditingJobID={setEditingJobID} setSelectedJobIDs={setSelectedJobIDs} settings={settings} jobAction={jobAction} saveFile={saveFile} retryPlaylistItem={retryPlaylistItem} retryAllFailedItems={retryAllFailedItems} downloadNext={downloadNext} updateJobConfiguration={updateJobConfiguration} />;
                })}
              </div>}
            </section></ContextMenuArea>
          </>
  );
}

type QueueDownloadRowProps = Pick<QueuePageProps, "settings" | "busyAction" | "busyActions" | "jobAction" | "saveFile" | "retryPlaylistItem" | "retryAllFailedItems" | "downloadNext" | "updateJobConfiguration"> & {
 job: DownloadJob; item: QueueItem; firstVisible: boolean; serviceReady: boolean; queuedFirstId: string;
 editing: boolean; selected: boolean; busyEditing: boolean;
 setEditingJobID: Dispatch<SetStateAction<string>>;
 setSelectedJobIDs: Dispatch<SetStateAction<string[]>>;
};
const QueueDownloadRow = memo(function QueueDownloadRow({ job, item, firstVisible, serviceReady, queuedFirstId, busyAction, busyActions, editing, selected, busyEditing, setEditingJobID, setSelectedJobIDs, settings, jobAction, saveFile, retryPlaylistItem, retryAllFailedItems, downloadNext, updateJobConfiguration }: QueueDownloadRowProps) {
                  const busyKey = (key: string) => busyAction === key || Boolean(busyActions?.includes(key));
                  // Include lifecycle commands for the job and save/retry commands for an
                  // optional item. Work-order rows omit item commands; callbacks own mutations.
                  const menuDisabled = !serviceReady || Boolean(busyAction);
                  const batch = job.kind === "playlist";
                  const menu: ContextMenuItem[] = [];
                  const command = (label: string, action: QueueJobAction, danger = false) => menu.push({ label, action: () => jobAction(job, action), disabled: menuDisabled, danger });
                  if (["queued", "downloading", "processing"].includes(job.status)) command(batch ? "Pause playlist" : "Pause", "pause");
                  if (job.status === "paused") command(batch ? "Resume playlist" : "Resume", "resume");
                  if (isActive(job) || job.status === "paused") command(batch ? "Cancel playlist" : "Cancel", "cancel", true);
                  if (job.status === "queued") menu.push({ label: "Download next", action: () => downloadNext(job), disabled: menuDisabled || queuedFirstId === job.id });
                  if (job.status === "queued" || job.status === "paused") menu.push({ label: "Edit queued settings", disabled: menuDisabled, action: () => {
                    setEditingJobID(job.id);
                    window.requestAnimationFrame(() => document.getElementById(`queue-job-${job.id}`)?.scrollIntoView({ block: "nearest" }));
                  } });
                  if (item.status === "completed" && (item.fileIds?.length || item.fileId)) menu.push({
                    label: (item.fileIds?.length ?? 0) > 1 ? "Save chapters" : "Save file", disabled: menuDisabled,
                    action: () => saveFile(job, (item.fileIds?.length ?? 0) > 1 ? item.fileIds : item.fileId),
                  });
                  if (["failed", "cancelled", ...(batch ? ["partial"] : [])].includes(job.status)) command(batch ? "Retry playlist" : "Retry", "retry");
                  if (batch && ["partial", "failed", "cancelled"].includes(job.status)) {
                    if (["failed", "cancelled"].includes(item.status)) menu.push({ label: item.retryRequested ? "Retry queued" : "Retry item", disabled: menuDisabled || item.retryRequested, action: () => retryPlaylistItem(job, item) });
                    if (job.items?.some(value => value.status === "failed" || value.status === "cancelled")) menu.push({ label: "Retry failed items", disabled: menuDisabled, action: () => retryAllFailedItems(job) });
                  }
                  if (["completed", "partial", "failed", "cancelled"].includes(job.status)) command("Forget history", "forget-history", true);
                  if (job.status === "failed" && !batch) command("Remove", "remove", true);
                  const itemActive = item.status === "downloading" || item.status === "processing";
                  // Older saved jobs may still contain the retired format explainer.
                  const jobNote = job.note?.replace(/^Download videos as MP4 or WebM[\s\S]*?Live streams and streaming-only sources are not supported\.\s*/, "").trim();
                  const batchControls = job.kind === "playlist" && firstVisible;
                  const itemError = item.error || ((job.kind === "video" || !job.items?.length) ? job.error : "");
                  const label = job.mediaType === "audio" ? (job.audioFormat === "m4a" ? "M4A · original AAC" : `MP3 ${job.audioBitrate ?? "192k"}`) : `${qualityLabels[job.quality]} · ${videoStrategyLabels[job.videoStrategy ?? "best"]}`;
                  return <ContextMenuArea label={`Download: ${item.title}`} items={menu}><article id={firstVisible ? `queue-job-${job.id}` : undefined} tabIndex={0} aria-label={item.title} className={`rounded-2xl border bg-neutral-900/80 p-4 sm:p-5 focus-visible:outline-2 focus-visible:outline-rose-400 ${itemActive ? "border-rose-800/70" : "border-neutral-800"}`}>
                    <div className="flex flex-wrap items-center gap-4">
                      {item.thumbnailUrl ? <img src={item.thumbnailUrl} alt="" referrerPolicy="no-referrer" className="hidden aspect-video w-40 shrink-0 rounded-lg bg-neutral-950 object-cover sm:block" />
                        : <div className="hidden aspect-video w-40 shrink-0 place-items-center rounded-lg bg-neutral-950 text-neutral-400 sm:grid"><Film className="size-6" aria-hidden="true" /></div>}
                      <div className="min-w-0 basis-full sm:flex-1 sm:basis-0">
                        <div className="mb-1.5 flex flex-wrap items-center gap-2">
                          <span className={`rounded-full border px-2 py-0.5 text-xs font-semibold ${item.waitingToConvert ? "border-amber-700/60 bg-amber-950/50 text-amber-300" : statusClass(item.status)}`}>{item.waitingToConvert ? "Waiting to convert" : statusLabels[item.status]}</span>
                          <span className="text-xs text-rose-300">{item.author || "YouTube"}</span>
                          <span className="rounded bg-neutral-800 px-2 py-0.5 text-xs text-neutral-400">{label}</span>{job.category && <span className="rounded bg-neutral-800 px-2 py-0.5 text-xs text-neutral-400">{job.category}</span>}
                        </div>
                        <h3 className="truncate text-sm font-semibold text-white" title={item.title}>{item.title}</h3>
                        <p className="mt-1 truncate text-xs text-neutral-400" title={job.url}>{job.kind === "playlist" ? `${job.title} · Playlist item ${item.playlistIndex ?? item.index}${job.totalCount ? ` · selection ${item.index} of ${job.totalCount}` : ""}` : job.url}</p>
                        <div className="mt-3 flex flex-wrap items-center justify-between gap-2 text-xs">
                          <span className={item.status === "failed" ? "text-red-300" : item.status === "completed" ? "text-emerald-300" : "text-rose-300"}>{item.waitingToConvert ? "Downloaded · waiting for a conversion slot" : item.status === "processing" ? "Converting audio to MP3" : item.status === "downloading" ? `Downloading${item.progress === null ? "" : ` ${item.progress.toFixed(0)}%`}` : statusLabels[item.status]}</span>
                          <span className="font-mono text-neutral-400">{item.waitingToConvert ? "Download finished" : item.speedBytesPerSec > 0 ? `${formatBytes(item.speedBytesPerSec)}/s · ETA ${etaLabel(item.etaSeconds)}` : item.downloadedBytes > 0 ? `${formatBytes(item.downloadedBytes)}${item.totalBytes ? ` / ${formatBytes(item.totalBytes)}` : ""}` : item.status === "queued" ? "Waiting for an available slot" : item.status === "completed" ? "Ready to save" : ""}</span>
                        </div>
                        {(itemActive || item.status === "paused" || item.status === "completed") && <div className="mt-2 h-2 overflow-hidden rounded-full bg-neutral-800"><div className={`h-full rounded-full transition-[width] ${item.status === "completed" ? "bg-emerald-500" : "bg-rose-500"} ${item.waitingToConvert ? "opacity-60" : ""} ${itemActive && item.progress === null ? "w-1/3 animate-pulse" : ""}`} style={itemActive && item.progress === null ? undefined : { width: `${Math.max(0, Math.min(100, item.progress ?? 0))}%` }} /></div>}
                      </div>
                      <div className="flex w-full shrink-0 flex-wrap items-center gap-2 border-t border-neutral-800 pt-3 sm:w-auto sm:border-0 sm:pt-0">
                        {firstVisible && <input type="checkbox" aria-label={`Select ${job.title}`} checked={selected} onChange={event => setSelectedJobIDs(previous => event.target.checked ? [...new Set([...previous, job.id])] : previous.filter(id => id !== job.id))} className="size-4 accent-rose-600" />}
                        {job.kind === "video" && (job.status === "downloading" || job.status === "processing" || job.status === "queued") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "pause")} aria-label={`Pause ${item.title}`}><Pause className="size-3.5" aria-hidden="true" /><span>Pause</span></button>}
                        {job.kind === "video" && job.status === "paused" && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "resume")} aria-label={`Resume ${item.title}`}><Play className="size-3.5" aria-hidden="true" /><span>Resume</span></button>}
                        {job.kind === "video" && (isActive(job) || job.status === "paused") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "cancel")} aria-label={`Cancel ${item.title}`}><X className="size-3.5" aria-hidden="true" /><span>Cancel</span></button>}
                        {batchControls && (isActive(job) || job.status === "queued") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "pause")} aria-label={`Pause playlist ${job.title}`}><Pause className="size-3.5" aria-hidden="true" /><span>Pause batch</span></button>}
                        {batchControls && job.status === "paused" && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "resume")} aria-label={`Resume playlist ${job.title}`}><Play className="size-3.5" aria-hidden="true" /><span>Resume batch</span></button>}
                        {batchControls && (isActive(job) || job.status === "paused" || job.status === "queued") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "cancel")} aria-label={`Cancel playlist ${job.title}`}><X className="size-3.5" aria-hidden="true" /></button>}
                        {item.status === "completed" && (item.fileIds?.length ?? 0) > 1 ? <button type="button" className={button} disabled={busyKey(`${job.id}:${item.fileIds?.join(",")}`)} onClick={() => void saveFile(job, item.fileIds)} aria-label={`Save chapter files for ${item.title}`}><ArrowDownToLine className="size-3.5" aria-hidden="true" /><span>Save chapters</span></button> : item.status === "completed" && item.fileId && <button type="button" className={button} disabled={busyKey(`${job.id}:${item.fileId}`)} onClick={() => void saveFile(job, item.fileId)} aria-label={`Save ${item.title}`}><ArrowDownToLine className="size-3.5" aria-hidden="true" /><span>Save</span></button>}
                        {job.kind === "video" && (job.status === "failed" || job.status === "cancelled") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "retry")} aria-label={`Retry ${item.title}`}><RefreshCw className="size-3.5" aria-hidden="true" /></button>}
                        {batchControls && (job.status === "failed" || job.status === "partial" || job.status === "cancelled") && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "retry")} aria-label={`Retry playlist ${job.title}`}><RefreshCw className="size-3.5" aria-hidden="true" /><span>Retry batch</span></button>}
                        {job.kind === "playlist" && (job.status === "partial" || job.status === "failed" || job.status === "cancelled") && (item.status === "failed" || item.status === "cancelled") && <button type="button" className={button} disabled={busyKey(`${job.id}:retry-item:${item.index}`) || item.retryRequested === true} onClick={() => void retryPlaylistItem(job, item)} aria-label={`Retry item ${item.title}`}><RefreshCw className="size-3.5" aria-hidden="true" /><span>{item.retryRequested ? "Retry queued" : "Retry item"}</span></button>}
                        {batchControls && job.kind === "playlist" && ["partial", "failed", "cancelled"].includes(job.status) && (job.items ?? []).some(value => value.status === "failed" || value.status === "cancelled") && <button type="button" className={button} disabled={busyKey(`${job.id}:retry-failed`)} onClick={() => void retryAllFailedItems(job)} aria-label={`Retry all failed items in ${job.title}`}><RefreshCw className="size-3.5" aria-hidden="true" /><span>Retry failed</span></button>}
                        {firstVisible && (job.status === "queued" || job.status === "paused") && <button type="button" className={button} onClick={() => setEditingJobID(current => current === job.id ? "" : job.id)} aria-expanded={editing} aria-label={`Edit queued settings for ${job.title}`}>Edit</button>}
                        {firstVisible && ["completed", "partial", "failed", "cancelled"].includes(job.status) && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "forget-history")} aria-label={`Forget history for ${job.title}`}><Trash2 className="size-3.5" aria-hidden="true" /><span>Forget history</span></button>}
                        {item.status === "failed" && job.kind === "video" && <button type="button" className={button} disabled={busyKey(job.id)} onClick={() => void jobAction(job, "remove")} aria-label={`Remove ${item.title}`}><Trash2 className="size-3.5" aria-hidden="true" /></button>}
                      </div>
                    </div>
                    {editing && <JobConfigurationEditor key={job.id} job={job} categories={settings.userCategories} busy={busyEditing} onSave={patch => void updateJobConfiguration(job, patch)} />}
                    {itemError && item.status === "failed" && <p className="mt-3 flex items-start gap-1.5 text-xs text-red-300"><AlertCircle className="mt-0.5 size-3 shrink-0" aria-hidden="true" />{userFacingMessage(itemError)}</p>}
                    {jobNote && firstVisible && <p className="mt-3 text-xs leading-relaxed text-amber-300/80">{userFacingMessage(jobNote)}</p>}
                  </article></ContextMenuArea>;
}, (previous, next) => {
  if (previous.item !== next.item || previous.firstVisible !== next.firstVisible || previous.serviceReady !== next.serviceReady || previous.queuedFirstId !== next.queuedFirstId || previous.editing !== next.editing || previous.selected !== next.selected || previous.busyEditing !== next.busyEditing || previous.settings !== next.settings) return false;
  if (previous.busyAction !== next.busyAction && previous.busyActions === next.busyActions) return false;
  if (previous.busyActions !== next.busyActions && (previous.busyActions?.join("\u0000") ?? "") !== (next.busyActions?.join("\u0000") ?? "")) return false;
  if (previous.busyAction !== next.busyAction && (previous.busyActions === undefined || next.busyActions === undefined)) return false;
  const left = previous.job, right = next.job;
  if (left === right) return true;
  return left.id === right.id && left.status === right.status && left.kind === right.kind && left.quality === right.quality
    && left.mediaType === right.mediaType && left.audioFormat === right.audioFormat && left.audioBitrate === right.audioBitrate
    && left.videoStrategy === right.videoStrategy && left.title === right.title && left.url === right.url && left.category === right.category
    && left.note === right.note && left.error === right.error && left.totalCount === right.totalCount
    && (left.items?.length ?? 0) === (right.items?.length ?? 0)
    && Boolean(left.items?.some(value => value.status === "failed" || value.status === "cancelled")) === Boolean(right.items?.some(value => value.status === "failed" || value.status === "cancelled"));
});

function useQueueCommand<Args extends unknown[], Result>(command: (...args: Args) => Result): (...args: Args) => Result {
 const latest = useRef(command);
 useLayoutEffect(() => { latest.current = command; }, [command]);
 return useCallback((...args: Args) => latest.current(...args), []);
}

function JobConfigurationEditor({
  job, categories, busy, onSave,
}: {
  job: DownloadJob;
  categories: string[];
  busy: boolean;
  onSave: (patch: JobConfigurationPatch) => void;
}) {
  const [quality, setQuality] = useState<Quality>(job.quality);
  const [videoStrategy, setVideoStrategy] = useState<VideoStrategy>(job.videoStrategy ?? "best");
  const [audioFormat, setAudioFormat] = useState<"mp3" | "m4a">(job.audioFormat ?? "mp3");
  const [audioBitrate, setAudioBitrate] = useState(job.audioBitrate ?? "192k");
  const [category, setCategory] = useState(job.category ?? categories[0] ?? "General");
  const options = [...new Set([...categories, category])];

  return <form className="mt-4 grid gap-3 rounded-xl border border-neutral-800 bg-neutral-950/70 p-3 sm:grid-cols-2 lg:grid-cols-4" onSubmit={event => {
    event.preventDefault();
    onSave(job.mediaType === "video"
      ? { quality, videoStrategy, category }
      : { audioFormat, ...(audioFormat === "mp3" ? { audioBitrate } : {}), category });
  }}>
    {job.mediaType === "video" ? <>
      <label className="text-xs text-neutral-400">Maximum quality
        <select aria-label={`Quality for ${job.title}`} className={`${field} mt-1`} value={quality} onChange={event => setQuality(event.target.value as Quality)}>
          {(Object.entries(qualityLabels) as [Quality, string][]).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
      </label>
      <label className="text-xs text-neutral-400">Video format
        <select aria-label={`Video format for ${job.title}`} className={`${field} mt-1`} value={videoStrategy} onChange={event => setVideoStrategy(event.target.value as VideoStrategy)}>
          {(Object.entries(videoStrategyLabels) as [VideoStrategy, string][]).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
      </label>
    </> : <>
      <label className="text-xs text-neutral-400">Audio format
        <select aria-label={`Audio format for ${job.title}`} className={`${field} mt-1`} value={audioFormat} onChange={event => setAudioFormat(event.target.value as "mp3" | "m4a")}>
          <option value="mp3">MP3</option><option value="m4a">M4A · original AAC</option>
        </select>
      </label>
      {audioFormat === "mp3" && <label className="text-xs text-neutral-400">MP3 bitrate
        <select aria-label={`Audio bitrate for ${job.title}`} className={`${field} mt-1`} value={audioBitrate} onChange={event => setAudioBitrate(event.target.value)}>
          {(["128k", "192k", "256k", "320k"]).map(value => <option key={value} value={value}>{value}</option>)}
        </select>
      </label>}
    </>}
    <label className="text-xs text-neutral-400">Category
      <select aria-label={`Category for ${job.title}`} className={`${field} mt-1`} value={category} onChange={event => setCategory(event.target.value)}>
        {options.map(value => <option key={value} value={value}>{value}</option>)}
      </select>
    </label>
    <div className="flex items-end"><button type="submit" className={button} disabled={busy}>{busy ? "Saving…" : "Save queue settings"}</button></div>
  </form>;
}
