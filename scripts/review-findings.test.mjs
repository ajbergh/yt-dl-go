import assert from "node:assert/strict";
import { readFileSync, existsSync } from "node:fs";
import { registerHooks } from "node:module";
import { fileURLToPath, pathToFileURL } from "node:url";
import test from "node:test";
import ts from "typescript";
import { Window } from "happy-dom";

// Load the real TSX components without a browser server or generated files.
registerHooks({
  resolve(specifier, context, next) {
    if (specifier.startsWith(".") && context.parentURL?.startsWith("file:")) {
      const target = new URL(specifier, context.parentURL);
      for (const extension of [".ts", ".tsx"]) {
        const candidate = fileURLToPath(target) + extension;
        if (existsSync(candidate)) return next(pathToFileURL(candidate).href, context);
      }
    }
    return next(specifier, context);
  },
  load(url, context, next) {
    if (url.startsWith("file:") && /\.tsx?$/.test(url) && !url.includes("node_modules")) {
      let source = readFileSync(fileURLToPath(url), "utf8");
      function instrument(target, replacement) {
        if (!source.includes(target)) throw new Error(`review instrumentation target missing in ${url}: ${target}`);
        return source.replace(target, replacement);
      }
      if (url.endsWith("/pages/queue.tsx")) source = instrument("  const itemActive =", "  globalThis.__reviewRows.push(job.id + ':' + item.index); const itemActive =");
      if (url.endsWith("/pages/library.tsx")) source = instrument("}: LibraryPageProps) {", "}: LibraryPageProps) {\n  globalThis.__reviewLibraryRenders = (globalThis.__reviewLibraryRenders || 0) + 1;");
      return { format: "module", shortCircuit: true, source: ts.transpileModule(source, { compilerOptions: { jsx: ts.JsxEmit.ReactJSX, module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 } }).outputText };
    }
    return next(url, context);
  },
});
const window = new Window({ url: "http://localhost:5173" });
for (const name of ["window", "document", "HTMLElement", "Element", "Node", "Event", "MouseEvent", "KeyboardEvent", "MutationObserver", "getComputedStyle"]) {
  Object.defineProperty(globalThis, name, { value: window[name], configurable: true });
}
Object.defineProperty(globalThis, "navigator", { value: window.navigator, configurable: true });
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
globalThis.__reviewRows = [];
const { createElement, act, useState } = await import("react");
const { createRoot } = await import("react-dom/client");
const { QueuePage } = await import("../src/pages/queue.tsx");
const { LibraryPage } = await import("../src/pages/library.tsx");
const { applyJobProgress, mergeSettingsDraft, reconcileQueueJobs } = await import("../src/hooks/use-service.ts");
const { useLibraryOrganization } = await import("../src/hooks/use-library-organization.ts");
const { useSettings } = await import("../src/hooks/use-settings.ts");
const { useJobs } = await import("../src/hooks/use-jobs.ts");
const { libraryJobMatchesQuery, clampLibrarySearch, foldLibraryText, libraryFilterValueAllowed } = await import("../src/lib/library-search.ts");
const { isPlaylistCatalogQuery, playlistSourcesFromJobs } = await import("../src/lib/library-catalog.ts");
const { parseYouTubeURL } = await import("../src/lib/downloader.ts");
const {
  addCollection, isValidLibraryItemKey, libraryCollectionsKey, normalizeCollections, organizationPayloadError,
} = await import("../src/lib/library-collections.ts");

test("reconnection preserves dirty fields and adopts unrelated server settings", () => {
  const baseline = { defaultQuality: "720", downloadSlots: 4, userCategories: ["General"] };
  const draft = { ...baseline, defaultQuality: "1080", userCategories: ["General", "Mine"] };
  const incoming = { ...baseline, downloadSlots: 8 };
  assert.deepEqual(mergeSettingsDraft(draft, baseline, incoming), { ...draft, downloadSlots: 8 });
  assert.deepEqual(mergeSettingsDraft(incoming, incoming, { ...incoming, defaultQuality: "480" }), { ...incoming, defaultQuality: "480" });
});

test("queue reconciliation keeps completed rows without duplicating incoming IDs", () => {
  const done = { id: "done", status: "completed" }, active = { id: "active", status: "queued" };
  assert.deepEqual(reconcileQueueJobs([done, active], [active]), [active, done]);
  assert.deepEqual(reconcileQueueJobs([done], [done]), [done]);
});

test("compact progress deltas merge into existing job and items without replacing files", () => {
  const files = [{ id: "keep-file", name: "keep.mp4", size: 1000 }];
  const sibling = { index: 2, title: "Sibling", status: "completed", progress: 100, downloadedBytes: 10, totalBytes: 10, speedBytesPerSec: 0, etaSeconds: 0, fileId: "sibling-file" };
  const jobA = {
    id: "job-a", title: "Job A", status: "queued", progress: null, currentItem: "", files,
    items: [
      { index: 1, title: "Item 1", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 1000, speedBytesPerSec: 0, etaSeconds: 0, error: "stale", fileId: "stale", fileIds: ["stale-a", "stale-b"], waitingToConvert: true },
      sibling,
    ],
  };
  const jobB = { id: "job-b", title: "Job B", status: "queued", progress: null, files: [] };
  const jobs = [jobA, jobB];
  const delta = {
    jobId: "job-a", status: "downloading", progress: 50, currentItem: "Item 1",
    downloadedBytes: 500, totalBytes: 1000, speedBytesPerSec: 100, etaSeconds: 5, activeItemCount: 1,
    item: { index: 1, status: "downloading", progress: 50, downloadedBytes: 500, totalBytes: 1000, speedBytesPerSec: 100, etaSeconds: 5 },
  };
  const next = applyJobProgress(jobs, delta);
  assert.equal(next[0].files, files);
  assert.equal(next[0].status, "downloading");
  assert.equal(next[0].progress, 50);
  assert.equal(next[0].speedBytesPerSec, 100);
  assert.equal(next[0].etaSeconds, 5);
  assert.equal(next[0].activeItemCount, 1);
  assert.equal(next[0].currentItem, "Item 1");
  assert.equal(next[0].items[1], sibling);
  assert.equal(next[0].items[0].status, "downloading");
  assert.equal(next[0].items[0].progress, 50);
  assert.equal(next[0].items[0].downloadedBytes, 500);
  assert.equal(next[0].items[0].speedBytesPerSec, 100);
  assert.equal(next[0].items[0].etaSeconds, 5);
  assert.equal(next[0].items[0].error, undefined);
  assert.equal(next[0].items[0].fileId, undefined);
  assert.equal(next[0].items[0].fileIds, undefined);
  assert.equal(next[0].items[0].waitingToConvert, false);
  assert.equal(next[1], jobB);
  assert.equal(jobA.status, "queued");
  assert.equal(jobA.items[0].status, "queued");
  const nextDelta = {
    ...delta,
    progress: null,
    activeItemCount: 0,
    item: {
      index: 1, status: "processing", progress: null, downloadedBytes: 500, totalBytes: 0,
      speedBytesPerSec: 0, etaSeconds: 0, error: "caption failed", fileId: "fresh-file",
      fileIds: ["fresh-file"], waitingToConvert: true,
    },
  };
  const next2 = applyJobProgress(next, nextDelta);
  assert.equal(next2[0].files, files);
  assert.equal(next2[0].progress, null);
  assert.equal(next2[0].activeItemCount, 0);
  assert.equal(next2[0].items[0].progress, null);
  assert.equal(next2[0].items[0].status, "processing");
  assert.equal(next2[0].items[0].error, "caption failed");
  assert.equal(next2[0].items[0].fileId, "fresh-file");
  assert.deepEqual(next2[0].items[0].fileIds, ["fresh-file"]);
  assert.equal(next2[0].items[0].waitingToConvert, true);
  assert.equal(next2[0].items[1], sibling);
  const unknown = applyJobProgress(next2, { ...delta, jobId: "unknown-job" });
  assert.equal(unknown, next2);
});

function queueProps(rows) {
  const noop = () => {};
  const props = { url: "", batchMode: false, drafts: [], serviceReady: true, inspecting: false, formError: "", mp3Supported: true, settings: { userCategories: ["General"], maxConcurrentDownloads: 3 }, rightsConfirmed: false, startPaused: false, submitting: false, visibleQueueRows: rows, activeCount: 0, totalCurrentSpeed: 0, completedQueueCount: 0, queuedCount: rows.length, jobs: rows.map(row => row.job), queuedJobsOrdered: [], busyAction: "", queueFilter: "all", search: "", filteredQueue: rows };
  for (const key of ["setUrl", "setBatchMode", "setDrafts", "inspectLinks", "setFormError", "applyMediaTypeToAll", "applyQualityToAll", "applyVideoStrategyToAll", "applyAudioFormatToAll", "applyAudioBitrateToAll", "applyCategoryToAll", "updatePlaylistSelection", "togglePlaylistEntry", "setRightsConfirmed", "setStartPaused", "addDownloads", "batchAction", "clearCompleted", "reorderQueuedJobs", "reorderPlaylistItems", "downloadNext", "setQueueFilter", "setSearch", "retryPlaylistItem", "retryAllFailedItems", "updateJobConfiguration", "bulkJobAction", "saveFile", "jobAction"]) props[key] = noop;
  return props;
}
function row(id, index = 1, kind = "video") {
  const item = { index, title: id, status: "queued", downloadedBytes: 0, totalBytes: 100, speedBytesPerSec: 0, etaSeconds: 0 };
  return { job: { id, title: id, url: "https://www.youtube.com/watch?v=abcdefghijk", kind, quality: "best", mediaType: "video", status: "queued", files: [], items: [item] }, item };
}

test("progress rerenders only its row and callbacks stay current after memo skips", async () => {
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  try {
    const rows = [row("first"), row("second")];
    const props = queueProps(rows);
    await act(async () => { root.render(createElement(QueuePage, props)); });
    globalThis.__reviewRows.length = 0;
    const changedItem = { ...rows[0].item, downloadedBytes: 10 };
    const nextRows = [{ ...rows[0], item: changedItem }, rows[1]];
    let command = "";
    const next = { ...props, filteredQueue: nextRows, visibleQueueRows: nextRows, jobAction: job => { command = job.id; } };
    await act(async () => { root.render(createElement(QueuePage, next)); });
    assert.deepEqual(globalThis.__reviewRows, ["first:1"]);
    await act(async () => { container.querySelector('[aria-label="Pause second"]').click(); });
    assert.equal(command, "second");
  } finally { await act(async () => root.unmount()); container.remove(); }
});

test("playlist controls remain visible when the first item is filtered out", async () => {
  const container = document.createElement("div"); document.body.append(container); const root = createRoot(container);
  try {
    await act(async () => root.render(createElement(QueuePage, queueProps([row("playlist", 2, "playlist")]))));
    assert.ok(container.querySelector('[aria-label="Pause playlist playlist"]'));
    assert.ok(container.querySelector('[aria-label="Select playlist"]'));
  } finally { await act(async () => root.unmount()); container.remove(); }
});

test("bulk delete sends only selected jobs still visible", async () => {
  const container = document.createElement("div"); document.body.append(container); const root = createRoot(container);
  try {
    const rows = [row("first"), row("second")]; const props = queueProps(rows); let deleted;
    props.bulkJobAction = async (action, ids) => { deleted = { action, ids }; return ids; };
    await act(async () => root.render(createElement(QueuePage, props)));
    await act(async () => { container.querySelector('[aria-label="Select first"]').click(); container.querySelector('[aria-label="Select second"]').click(); });
    await act(async () => root.render(createElement(QueuePage, { ...props, filteredQueue: [rows[0]] })));
    await act(async () => container.querySelector('[aria-label="Delete selected jobs"]').click());
    assert.deepEqual(deleted, { action: "delete", ids: ["first"] });
  } finally { await act(async () => root.unmount()); container.remove(); }
});

test("playlist progress does not render unchanged sibling rows", async () => {
  const container = document.createElement("div"); document.body.append(container); const root = createRoot(container);
  try {
    const first = row("playlist", 1, "playlist"), second = row("playlist", 2, "playlist");
    const job = { ...first.job, items: [first.item, second.item] };
    const rows = [{ job, item: first.item }, { job, item: second.item }];
    const props = queueProps(rows);
    await act(async () => root.render(createElement(QueuePage, props)));
    globalThis.__reviewRows.length = 0;
    const changed = { ...first.item, downloadedBytes: 20 };
    const updatedJob = { ...job, downloadedBytes: 20, currentItem: "changed", items: [changed, second.item] };
    const nextRows = [{ job: updatedJob, item: changed }, { job: updatedJob, item: second.item }];
    await act(async () => root.render(createElement(QueuePage, { ...props, filteredQueue: nextRows, visibleQueueRows: nextRows })));
    assert.deepEqual(globalThis.__reviewRows, ["playlist:1"]);
  } finally { await act(async () => root.unmount()); container.remove(); }
});


test("Vault search prefilter covers chapter titles and NFKC/case folding", () => {
  const job = {
    id: "search-job", title: "Ｃａｆｅ lecture", url: "https://www.youtube.com/watch?v=abcdefghijk",
    kind: "video", quality: "best", mediaType: "video", status: "completed", progress: 100,
    currentItem: "", completedCount: 1, totalCount: 1, error: "", createdAt: "2026-01-01T00:00:00Z",
    downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0,
    files: [{
      id: "search-file", name: "chapter.mp4", size: 10, chapterTitle: "Intro Straße",
      chapters: [{ startMs: 0, endMs: 1000, title: "Deep Ｔｕｎｅ" }],
    }],
  };
  assert.equal(libraryJobMatchesQuery(job, "deep tune"), true);
  assert.equal(libraryJobMatchesQuery(job, "cafe"), true);
  assert.equal(libraryJobMatchesQuery(job, "STRASSE"), true);
  assert.equal(clampLibrarySearch("x".repeat(250)).length, 200);
  assert.equal(foldLibraryText("Λόγος"), foldLibraryText("λόγοσ"));
  assert.equal(foldLibraryText("ΛΌΓΟΣ"), "λόγοσ");
  const emojiQuery = clampLibrarySearch("😀".repeat(80));
  assert.equal(emojiQuery, "😀".repeat(50));
  assert.equal(new TextEncoder().encode(emojiQuery).length, 200);
  const cjkQuery = clampLibrarySearch("漢".repeat(100));
  assert.equal(cjkQuery, "漢".repeat(66));
  assert.equal(new TextEncoder().encode(cjkQuery).length, 198);
});

test("switching link entry modes preserves inspected drafts", async () => {
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const draft = {
    url: "https://www.youtube.com/watch?v=abcdefghijk", kind: "video", title: "Draft clip", author: "Channel",
    durationSeconds: 60, availableQualities: [{ value: "best", label: "Best available", height: 0 }],
    audioOnlyAvailable: true, selectedQuality: "best", selectedVideoStrategy: "best", mediaType: "video",
    audioFormat: "mp3", splitByChapter: false, audioBitrate: "192k", subtitleLanguage: "", subtitleFormat: "vtt",
    category: "General", selectedPlaylistIndexes: [], playlistExpanded: false, captionTracks: [],
  };
  try {
    let draftUpdates = 0;
    const props = { ...queueProps([]), drafts: [draft], setDrafts: () => { draftUpdates++; } };
    await act(async () => root.render(createElement(QueuePage, props)));
    const modeButton = [...container.querySelectorAll("button")].find(button => button.textContent.trim() === "Multiple links");
    assert.ok(modeButton);
    await act(async () => modeButton.click());
    assert.equal(draftUpdates, 0);
    assert.ok(container.textContent.includes("Draft clip"));
    const singleButton = [...container.querySelectorAll("button")].find(button => button.textContent.trim() === "Single link");
    await act(async () => singleButton.click());
    assert.equal(draftUpdates, 0);
    assert.ok(container.textContent.includes("Draft clip"));
  } finally { await act(async () => root.unmount()); container.remove(); }
});

test("queue bulk header actions disable while another bulk operation is in flight", async () => {
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  try {
    const queued = row("queued");
    const pausedBase = row("paused");
    const paused = { job: { ...pausedBase.job, status: "paused" }, item: { ...pausedBase.item, status: "paused" } };
    const completedBase = row("completed");
    const completed = { job: { ...completedBase.job, status: "completed" }, item: { ...completedBase.item, status: "completed" } };
    const rows = [queued, paused, completed];
    const props = { ...queueProps(rows), busyAction: "bulk", completedQueueCount: 1 };
    await act(async () => root.render(createElement(QueuePage, props)));
    for (const label of ["Pause all", "Resume all", "Clear completed"]) {
      const target = [...container.querySelectorAll("button")].find(button => button.textContent.trim().startsWith(label));
      assert.ok(target, label);
      assert.equal(target.disabled, true, label);
    }
  } finally { await act(async () => root.unmount()); container.remove(); }
});

test("LibraryPage skips renders when props stay shallow-equal and reflects data changes", async () => {
  const originalFetch = globalThis.fetch;
  globalThis.fetch = async () => Response.json({ revision: 1, favorites: [], collections: [] });
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const baseJob = {
    id: "library-job", title: "Library job", url: "https://www.youtube.com/watch?v=abcdefghijk", kind: "video",
    quality: "best", mediaType: "video", status: "completed", progress: 100, currentItem: "", completedCount: 1,
    totalCount: 1, error: "", createdAt: "2026-01-01T00:00:00Z", downloadedBytes: 0, totalBytes: 0,
    speedBytesPerSec: 0, etaSeconds: 0,
    files: [{ id: "file-a", name: "a.mp4", title: "Clip A", size: 100, publishedAvailable: true }],
  };
  const jobs = [baseJob];
  const noop = () => {};
  const stable = {
    serviceReady: true, previewOpen: false, libraryJobs: jobs, visibleLibraryJobs: jobs, libraryTotalJobs: 1,
    libraryTotalFiles: 1, view: { sort: "recent" }, onViewChange: noop, librarySearch: "", setLibrarySearch: noop,
    libraryFilter: "all", setLibraryFilter: noop, libraryCategory: "all", setLibraryCategory: noop,
    libraryChannel: "all", setLibraryChannel: noop, libraryCategories: [], libraryChannels: [],
    libraryLayout: "grid", setLibraryLayout: noop,
    libraryStats: { files: 1, logicalBytes: 100, managedBytes: 0, publishedBytes: 0 },
    mediaCounts: { video: 1, audio: 0, favorites: 0, playlists: 0 }, playlistSources: [], onOrganizationSaved: noop,
    organizationRefreshKey: 0, hasMoreLibrary: false, loadingLibraryMore: false, loadMoreLibrary: noop,
    connection: { base: "http://127.0.0.1:8080", token: "" }, busyAction: "", previewFile: noop,
    filesystemAction: noop, jobAction: noop, bulkForgetLibraryItems: async () => null,
  };
  try {
    globalThis.__reviewLibraryRenders = 0;
    await act(async () => {
      root.render(createElement(LibraryPage, { ...stable }));
      await new Promise(resolve => setTimeout(resolve, 0));
    });
    const initial = globalThis.__reviewLibraryRenders;
    assert.ok(initial >= 1);
    await act(async () => { root.render(createElement(LibraryPage, { ...stable })); });
    assert.equal(globalThis.__reviewLibraryRenders, initial);
    const changedJobs = [{ ...baseJob, files: [...baseJob.files, { id: "file-b", name: "b.mp4", title: "Clip B", size: 100, publishedAvailable: true }] }];
    await act(async () => {
      root.render(createElement(LibraryPage, { ...stable, libraryJobs: changedJobs, visibleLibraryJobs: changedJobs, libraryTotalFiles: 2 }));
    });
    assert.ok(globalThis.__reviewLibraryRenders > initial);
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
  }
});

test("library organization loads when the service becomes ready and clears prior errors", async () => {
  const originalFetch = globalThis.fetch;
  let fail = true;
  let calls = 0;
  globalThis.fetch = async () => {
    calls++;
    return fail
      ? Response.json({ error: "Organization unavailable" }, { status: 503 })
      : Response.json({ revision: 2, favorites: ["job:file"], collections: [] });
  };
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const connection = { base: "http://127.0.0.1:8080", token: "" };
  function Harness({ serviceReady }) {
    const organization = useLibraryOrganization(connection, undefined, serviceReady);
    return createElement("div", { "data-ready": String(organization.ready), "data-writable": String(organization.writable) }, organization.error || "ok");
  }
  try {
    await act(async () => {
      root.render(createElement(Harness, { serviceReady: true }));
      await new Promise(resolve => setTimeout(resolve, 0));
    });
    assert.ok(calls >= 1);
    assert.equal(container.firstElementChild.getAttribute("data-ready"), "false");
    assert.match(container.textContent, /Organization unavailable/);
    fail = false;
    await act(async () => { root.render(createElement(Harness, { serviceReady: false })); });
    await act(async () => {
      root.render(createElement(Harness, { serviceReady: true }));
      await new Promise(resolve => setTimeout(resolve, 0));
    });
    assert.ok(calls >= 2);
    assert.equal(container.firstElementChild.getAttribute("data-ready"), "true");
    assert.equal(container.firstElementChild.getAttribute("data-writable"), "true");
    assert.equal(container.textContent, "ok");
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
  }
});


test("playlist catalog ignores scoped/filtered queries and keeps all playlist sources", () => {
  assert.equal(isPlaylistCatalogQuery({ sort: "recent" }), true);
  assert.equal(isPlaylistCatalogQuery({ sort: "recent", playlists: true }), true);
  assert.equal(isPlaylistCatalogQuery({ source: "pl-a" }), false);
  assert.equal(isPlaylistCatalogQuery({ q: "clip" }), false);
  assert.equal(isPlaylistCatalogQuery({ category: "Music" }), false);
  assert.equal(isPlaylistCatalogQuery({ favorites: true }), false);
  const jobs = [
    { id: "pl-a", kind: "playlist", title: "Alpha", files: [{ id: "a1" }, { id: "a2" }] },
    { id: "video", kind: "video", title: "Video", files: [{ id: "v1" }] },
    { id: "pl-b", kind: "playlist", title: "Beta", files: [{ id: "b1" }] },
  ];
  assert.deepEqual(playlistSourcesFromJobs(jobs), [
    { id: "pl-a", title: "Alpha", loaded: 2 },
    { id: "pl-b", title: "Beta", loaded: 1 },
  ]);
});

test("selected-job bulk buttons disable during any in-flight busy action", async () => {
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  try {
    const rows = [row("first"), row("second")];
    const props = queueProps(rows);
    await act(async () => root.render(createElement(QueuePage, props)));
    await act(async () => { container.querySelector('[aria-label="Select first"]').click(); });
    await act(async () => root.render(createElement(QueuePage, { ...props, busyAction: "first:pause" })));
    for (const label of ["Pause selected jobs", "Resume selected jobs", "Cancel selected jobs", "Delete selected jobs"]) {
      const target = container.querySelector('[aria-label="' + label + '"]');
      assert.ok(target, label);
      assert.equal(target.disabled, true, label);
    }
  } finally { await act(async () => root.unmount()); container.remove(); }
});


test("accepts /v/ links and trailing-slash watch/playlist URLs like the Go server", () => {
  assert.deepEqual(parseYouTubeURL("https://www.youtube.com/v/abcdefghijk"), { canonical: "https://www.youtube.com/watch?v=abcdefghijk", kind: "video" });
  assert.deepEqual(parseYouTubeURL("https://www.youtube.com/watch/?v=abcdefghijk"), { canonical: "https://www.youtube.com/watch?v=abcdefghijk", kind: "video" });
  assert.deepEqual(parseYouTubeURL("https://www.youtube.com/playlist/?list=PL_example"), { canonical: "https://www.youtube.com/playlist?list=PL_example", kind: "playlist" });
});

test("category/channel filter values respect the server's 200-byte UTF-8 limit", () => {
  assert.equal(libraryFilterValueAllowed("a".repeat(200)), true);
  assert.equal(libraryFilterValueAllowed("a".repeat(201)), false);
  assert.equal(libraryFilterValueAllowed("é".repeat(100)), true);
  assert.equal(libraryFilterValueAllowed("é".repeat(101)), false);
});

test("legacy organization data rejects control characters and enforces server collection limits", () => {
  assert.equal(isValidLibraryItemKey("job:file"), true);
  assert.equal(isValidLibraryItemKey("job\nfile"), false);
  assert.equal(isValidLibraryItemKey("job\u0000file"), false);
  assert.equal(isValidLibraryItemKey("x".repeat(257)), false);
  assert.equal(isValidLibraryItemKey("é".repeat(129)), false);
  assert.deepEqual(normalizeCollections([
    { id: "c_a", name: "Bad\nName", itemKeys: ["ok"] },
    { id: "c_b", name: "Valid", itemKeys: ["ok", "bad\nkey", "ok"] },
  ]), [{ id: "c_b", name: "Valid", itemKeys: ["ok"] }]);
  const full = Array.from({ length: 200 }, (_, index) => ({ id: `c_${index}`, name: `Collection ${index}`, itemKeys: [] }));
  assert.equal(addCollection(full, "c_new", "New collection"), full);
  assert.match(organizationPayloadError(Array.from({ length: 10001 }, (_, index) => `job:${index}`), [], 1), /favorites/);
  assert.match(organizationPayloadError([], Array.from({ length: 201 }, (_, index) => ({ id: `c_${index}`, name: `Collection ${index}`, itemKeys: [] })), 1), /collections/);
  const manyFavorites = Array.from({ length: 4000 }, (_, index) => `${String(index).padStart(6, "0")}:` + "x".repeat(180));
  assert.match(organizationPayloadError(manyFavorites, [], 1), /512 KiB/);
});

test("failed legacy organization migration recovers with the empty server document", async () => {
  const originalFetch = globalThis.fetch;
  const previousFavorites = window.localStorage.getItem("yt-dl-go:library-favorites-v2");
  const previousCollections = window.localStorage.getItem(libraryCollectionsKey);
  let putCalls = 0;
  globalThis.fetch = async (_url, init = {}) => {
    if (init.method === "PUT") {
      putCalls++;
      return Response.json({ error: "legacy organization rejected" }, { status: 400 });
    }
    return Response.json({ revision: 0, favorites: [], collections: [] });
  };
  window.localStorage.setItem("yt-dl-go:library-favorites-v2", JSON.stringify(["legacy:file"]));
  window.localStorage.setItem(libraryCollectionsKey, JSON.stringify([{ id: "c_legacy", name: "Legacy", itemKeys: ["legacy:file"] }]));
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const connection = { base: "http://127.0.0.1:8080", token: "" };
  function Harness() {
    const organization = useLibraryOrganization(connection, undefined, true);
    return createElement("div", null, `${organization.ready}|${organization.writable}|${organization.error}`);
  }
  try {
    await act(async () => {
      root.render(createElement(Harness));
      await new Promise(resolve => setTimeout(resolve, 0));
      await new Promise(resolve => setTimeout(resolve, 0));
    });
    assert.equal(putCalls, 1);
    assert.equal(container.textContent, "true|true|");
    assert.deepEqual(JSON.parse(window.localStorage.getItem(libraryCollectionsKey)), []);
    assert.deepEqual(JSON.parse(window.localStorage.getItem("yt-dl-go:library-favorites-v2")), []);
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
    if (previousFavorites === null) window.localStorage.removeItem("yt-dl-go:library-favorites-v2");
    else window.localStorage.setItem("yt-dl-go:library-favorites-v2", previousFavorites);
    if (previousCollections === null) window.localStorage.removeItem(libraryCollectionsKey);
    else window.localStorage.setItem(libraryCollectionsKey, previousCollections);
  }
});

test("organization validation errors block the change without disabling editing or issuing a PUT", async () => {
  const originalFetch = globalThis.fetch;
  let putCalls = 0;
  globalThis.fetch = async (_url, init = {}) => {
    if (init.method === "PUT") {
      putCalls++;
      const body = JSON.parse(init.body);
      return Response.json({ revision: body.revision + 1, favorites: body.favorites, collections: body.collections });
    }
    return Response.json({ revision: 1, favorites: [], collections: [{ id: "c_a", name: "Alpha", itemKeys: [] }] });
  };
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const connection = { base: "http://127.0.0.1:8080", token: "" };
  let hook;
  function Harness() {
    hook = useLibraryOrganization(connection, undefined, true);
    return createElement("div", null, `${hook.writable}|${hook.validationError}`);
  }
  try {
    await act(async () => {
      root.render(createElement(Harness));
      await new Promise(resolve => setTimeout(resolve, 0));
      await new Promise(resolve => setTimeout(resolve, 0));
    });
    await act(async () => { hook.setCollections(previous => previous); });
    assert.equal(putCalls, 0);
    await act(async () => {
      hook.setCollections(Array.from({ length: 201 }, (_, index) => ({ id: `c_${index}`, name: `Collection ${index}`, itemKeys: [] })));
    });
    assert.equal(putCalls, 0);
    assert.match(hook.validationError, /200 collections/);
    assert.equal(hook.collections.length, 1);
    assert.equal(hook.writable, true);
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
  }
});

test("settings edits made while a save is pending are preserved as dirty", async () => {
  const originalFetch = globalThis.fetch;
  const baseSettings = {
    defaultQuality: "best", defaultVideoStrategy: "best", allow360pFallback: false, maxConcurrentDownloads: 3,
    bandwidthLimitBytesPerSec: 0, notificationsEnabled: false, downloadLocation: "C:\\A",
    namingPattern: "{title}", subfolderSorting: "channel", outputFileMode: "0600", outputFolderMode: "0700",
    defaultCategory: "General", userCategories: ["General"], retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4,
  };
  let releasePut;
  let submitted;
  globalThis.fetch = async (_url, init = {}) => {
    submitted = JSON.parse(init.body);
    return new Promise(resolve => { releasePut = () => resolve(Response.json({ settings: submitted })); });
  };
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const connection = { base: "http://127.0.0.1:8080", token: "" };
  let hook;
  let latestSettings;
  let savedSettings;
  function Harness() {
    const [settings, setSettings] = useState(baseSettings);
    const [, setSources] = useState({});
    const [, setValues] = useState({});
    const [, setError] = useState("");
    const [, setNotice] = useState("");
    latestSettings = settings;
    hook = useSettings({
      connection, serviceReady: true, settings, setSettings,
      setRuntimeSettingSources: setSources, setRuntimeSettingValues: setValues, setServiceError: setError, setNotice,
      onSettingsSaved: value => { savedSettings = value; },
    });
    return null;
  }
  try {
    await act(async () => { root.render(createElement(Harness)); });
    await act(async () => { hook.changeSetting("downloadLocation", "C:\\B"); });
    let savePromise;
    await act(async () => { savePromise = hook.savePreferences({ preventDefault() {} }); });
    await act(async () => { hook.changeSetting("downloadLocation", "C:\\C"); });
    await act(async () => { releasePut(); await savePromise; });
    assert.equal(submitted.downloadLocation, "C:\\B");
    assert.equal(savedSettings.downloadLocation, "C:\\B");
    assert.equal(latestSettings.downloadLocation, "C:\\C");
    assert.equal(hook.settingsSaved, false);
    assert.equal(hook.settingsDirty, true);
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
  }
});

test("concurrent job actions keep the newer busy state after an older action settles", async () => {
  const originalFetch = globalThis.fetch;
  const releases = new Map();
  globalThis.fetch = (url, _init = {}) => {
    const path = new URL(url).pathname;
    const jobID = path.split("/")[3];
    return new Promise(resolve => {
      releases.set(jobID, () => resolve(Response.json({ id: jobID, title: jobID, status: "paused", files: [] })));
    });
  };
  const makeJob = id => ({ id, title: id, url: "https://www.youtube.com/watch?v=abcdefghijk", kind: "video", quality: "best", mediaType: "video", status: "queued", files: [] });
  const jobA = makeJob("job-a"), jobB = makeJob("job-b");
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  const connection = { base: "http://127.0.0.1:8080", token: "" };
  let hook;
  function Harness() {
    const [jobs, setJobs] = useState([jobA, jobB]);
    const [, setNotice] = useState("");
    hook = useJobs({ connection, serviceReady: true, jobs, setJobs, queuedJobsOrdered: [], setNotice, refreshLibrary: async () => [] });
    return null;
  }
  try {
    await act(async () => { root.render(createElement(Harness)); });
    let first, second;
    await act(async () => {
      first = hook.jobAction(jobA, "pause");
      second = hook.jobAction(jobB, "pause");
    });
    assert.deepEqual([...hook.busyActions].sort(), ["job-a", "job-b"]);
    await act(async () => { releases.get("job-a")(); await first; });
    assert.deepEqual(hook.busyActions, ["job-b"]);
    assert.equal(hook.busyAction, "job-b");
    await act(async () => { releases.get("job-b")(); await second; });
    assert.deepEqual(hook.busyActions, []);
  } finally {
    await act(async () => root.unmount());
    container.remove();
    globalThis.fetch = originalFetch;
  }
});

test("QueuePage disables rows for every concurrent busy action", async () => {
  const container = document.createElement("div"); document.body.append(container);
  const root = createRoot(container);
  try {
    const rows = [row("first"), row("second")];
    const props = queueProps(rows);
    await act(async () => root.render(createElement(QueuePage, { ...props, busyAction: "first", busyActions: ["first", "second"] })));
    assert.equal(container.querySelector('[aria-label="Pause first"]').disabled, true);
    assert.equal(container.querySelector('[aria-label="Pause second"]').disabled, true);
    await act(async () => root.render(createElement(QueuePage, { ...props, busyAction: "second", busyActions: ["second"] })));
    assert.equal(container.querySelector('[aria-label="Pause first"]').disabled, false);
    assert.equal(container.querySelector('[aria-label="Pause second"]').disabled, true);
  } finally { await act(async () => root.unmount()); container.remove(); }
});
