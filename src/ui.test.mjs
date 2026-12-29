import { afterEach, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { Window } from "happy-dom";
import { act, createElement } from "react";
import { HomePage } from "./pages/home";
import { mergeJobActionResult } from "./hooks/use-jobs";
import { terminalNotification } from "./components/downloader/view-model";
import { userFacingMessage } from "./lib/messages";
import { namingTokenNames, previewFilename, sanitizeFilenameComponent } from "./lib/naming";
import { addCollection, collectionNameIsAvailable, normalizeCollections, renameCollection, removeCollection, toggleCollectionItem } from "./lib/library-collections";
import { chooseMediaKeys, setCollectionBatch, setFavoriteBatch } from "./lib/library-selection";

describe("filename naming preview", () => {
  test("shows each token and sanitizes the single-pass preview like the publisher", () => {
    const values = Object.fromEntries(namingTokenNames.map(token => [token, token]));
    values["{channel}"] = "{title}";
    values["{title}"] = "CON: sample";
    values["{id}"] = "abc123";
    values["{fps}"] = "60";
    values["{codec}"] = "h264";
    values["{ext}"] = "mp4";
    expect(previewFilename("{channel} - {title} [{id}] [{fps}] [{codec}] {ext}", values, "mp4"))
      .toBe("{title} - CON- sample [abc123] [60] [h264] mp4.mp4");
    expect(previewFilename("sample.{ext}", values, "mp4")).toBe("sample.mp4");
    expect(sanitizeFilenameComponent("CON")).toBe("_CON");
  });
});


describe("Media Vault collection model", () => {
  test("rejects corrupt or duplicate collection entries while preserving valid memberships", () => {
    const value = [
      { id: "c_a", name: "  Watch Later  ", itemKeys: ["job:file", "job:file", "job:other"] },
      { id: "c_b", name: "watch later", itemKeys: [] },
      { id: "bad id!", name: "Invalid", itemKeys: [] },
      { id: "c_c", name: "Music", itemKeys: [null, "job:track"] },
    ];
    expect(normalizeCollections(value)).toEqual([
      { id: "c_a", name: "Watch Later", itemKeys: ["job:file", "job:other"] },
      { id: "c_c", name: "Music", itemKeys: ["job:track"] },
    ]);
    expect(normalizeCollections(null)).toEqual([]);
  });

  test("renaming and removing collections never alters unrelated memberships", () => {
    const created = addCollection([], "c_a", "Watch Later");
    expect(collectionNameIsAvailable(created, "watch later")).toBe(false);
    expect(addCollection(created, "c_b", "WATCH LATER")).toBe(created);
    const withFile = toggleCollectionItem(created, "c_a", "job:file", true);
    expect(toggleCollectionItem(withFile, "c_a", "job:file", true)).toEqual(withFile);
    const renamed = renameCollection(withFile, "c_a", "Videos");
    expect(renamed[0]).toEqual({ id: "c_a", name: "Videos", itemKeys: ["job:file"] });
    expect(removeCollection(renamed, "c_a")).toEqual([]);
  });
});

describe("Media Vault multi-selection", () => {
  test("handles single-click, additive toggle, range, and additive range within the visible result order", () => {
    const keys = ["a", "b", "c", "d"];
    expect(chooseMediaKeys(keys, [], "b", "", {})).toEqual(["b"]);
    expect(chooseMediaKeys(keys, ["b"], "d", "b", { range: true })).toEqual(["b", "c", "d"]);
    expect(chooseMediaKeys(keys, ["b", "c", "d"], "c", "b", { additive: true })).toEqual(["b", "d"]);
    expect(chooseMediaKeys(keys, ["a"], "d", "b", { additive: true, range: true })).toEqual(["a", "b", "c", "d"]);
    expect(chooseMediaKeys(["a", "c"], ["a", "b"], "c", "a", { range: true })).toEqual(["a", "c"]);
    expect(chooseMediaKeys(keys, ["b"], "missing", "b", {})).toEqual(["b"]);
  });

  test("changes favorites and collection membership without duplicates and enforces per-batch limits", () => {
    const keys = ["job:one", "job:two", "job:one"];
    expect(setFavoriteBatch(["job:one"], keys, true)).toEqual(["job:one", "job:two"]);
    expect(setFavoriteBatch(["job:one", "job:two", "other:file"], keys, false)).toEqual(["other:file"]);
    expect(setCollectionBatch(["job:one"], keys, true)).toEqual(["job:one", "job:two"]);
    expect(setCollectionBatch(["job:one", "job:two", "other:file"], keys, false)).toEqual(["other:file"]);
    const full = Array.from({ length: 10000 }, (_, i) => "item:" + i);
    expect(setFavoriteBatch(full, ["another:item"], true)).toBe(full);
    expect(setCollectionBatch(full, ["another:item"], true)).toBe(full);
  });
});

const testWindow = new Window({ url: "http://localhost:5173/" });
for (const key of ["window", "document", "HTMLElement", "HTMLInputElement", "Node", "Event", "MouseEvent"]) {
  globalThis[key] = key === "window" ? testWindow : testWindow[key];
}
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
let createRoot;
let root;
let container;
const realFetch = globalThis.fetch;
let requests;
let rows;
let rejectedBulkIDs;
let rejectedLibraryFileKeys;
let storageWarnings = [];
let missing;
let healthEngine;
let healthVersion;
let diagnosticsResponse;
let updateResponse;
let organizationResponse;
let liveEvent;
let keepEventsOpen;
let emitLiveEvent;
let notificationsEnabled;
let notificationPermission;
let notificationPermissionRequests;
let notifications;

const foldText = value => String(value ?? "").normalize("NFKC").toLowerCase().replace(/ß/g, "ss").replace(/ς/g, "σ");
const job = {
  id: "fixture-job", url: "https://www.youtube.com/playlist?list=PL_example",
  kind: "playlist", quality: "1080", status: "queued", title: "Test playlist",
  progress: null, currentItem: "", completedCount: 0, totalCount: null,
  files: [], error: "", createdAt: "2026-01-01T00:00:00Z",
};
const playlistEntries = [
  { index: 1, id: "abcdefghijk", title: "First video", author: "Channel A", durationSeconds: 60, thumbnailUrl: "https://i.ytimg.com/vi/abcdefghijk/hqdefault.jpg" },
  { index: 2, id: "lmnopqrstuv", title: "Second video", author: "Channel B", durationSeconds: 120, thumbnailUrl: "https://i.ytimg.com/vi/lmnopqrstuv/hqdefault.jpg" },
];
const inspection = {
  url: "https://www.youtube.com/playlist?list=PL_example", kind: "playlist",
  title: "Test playlist", author: "Test channel", itemCount: 2, audioOnlyAvailable: true,
  captionTracks: [
    { languageCode: "en", label: "English" },
    { languageCode: "es", label: "Spanish", autoGenerated: true },
  ],
  items: playlistEntries,
  note: "Native Go engine: legacy inspection note.",
  entries: playlistEntries,
};

beforeAll(async () => { ({ createRoot } = await import("react-dom/client")); });
beforeEach(async () => {
  requests = [];
  rows = [];
  rejectedBulkIDs = new Set();
  rejectedLibraryFileKeys = new Set();
  testWindow.confirm = () => true;
  delete testWindow.go;
  missing = [];
  storageWarnings = [];
  healthEngine = "native-go";
  healthVersion = "dev";
  diagnosticsResponse = { count: 0, issues: [] };
  updateResponse = { currentVersion: "dev", updateAvailable: false, developmentBuild: true, automaticUpdate: false, note: "Development build: external update checks are skipped." };
  organizationResponse = { revision: 0, favorites: [], collections: [] };
  testWindow.localStorage.removeItem("yt-dl-go:library-collections-v2");
  testWindow.localStorage.removeItem("yt-dl-go:library-favorites-v2");
  testWindow.localStorage.removeItem("yt-dl-go:library-sort-v2");
  liveEvent = null;
  keepEventsOpen = false;
  emitLiveEvent = null;
  notificationsEnabled = false;
  notificationPermission = "granted";
  notificationPermissionRequests = 0;
  notifications = [];
  class TestNotification {
    static get permission() { return notificationPermission; }
    static async requestPermission() {
      notificationPermissionRequests++;
      notificationPermission = "granted";
      return notificationPermission;
    }
    constructor(title, options = {}) { notifications.push({ title, options }); }
  }
  Object.defineProperty(testWindow, "Notification", { configurable: true, value: TestNotification });
  globalThis.fetch = async (url, init = {}) => {
    const path = new URL(url).pathname;
    requests.push({ url: String(url), path, ...init });
    if (path === "/api/health") return Response.json({ ready: missing.length === 0, missing, engine: healthEngine, version: healthVersion, commit: healthVersion === "dev" ? "unknown" : "abc123def456", buildDate: healthVersion === "dev" ? "unknown" : "2026-09-21T12:00:00Z", capabilities: { combinedStreamsOnly: false, adaptiveStreamsSupported: true, externalBinariesRequired: false, mp3AudioSupported: true } });
    if (path === "/api/diagnostics") return Response.json(diagnosticsResponse);
    if (path === "/api/library/export") return new Response("zip archive bytes", { headers: { "Content-Type": "application/zip" } });
    if (path === "/api/library/import" && init.method === "POST") return Response.json({ imported: 3, idempotent: false, organizationUpdated: true });
    if (path === "/api/library/organization") {
      if (init.method === "PUT") {
        const body = JSON.parse(init.body);
        if (body.revision !== organizationResponse.revision) {
          return Response.json({ error: "Vault organization was changed in another window. Reload before editing." }, { status: 409 });
        }
        organizationResponse = { revision: organizationResponse.revision + 1, favorites: body.favorites, collections: body.collections };
      }
      return Response.json(organizationResponse);
    }
    if (path === "/api/update") return Response.json(updateResponse);
    if (path === "/api/settings" && init.method === "PUT") {
      const settings = JSON.parse(init.body);
      notificationsEnabled = settings.notificationsEnabled === true;
      return Response.json({ settings, sources: { retention: "SQLite (active)", jobTimeout: "SQLite (active)", chromePath: "SQLite (active)", downloadSlots: "SQLite (active)" }, effective: { retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 } });
    }
    if (path === "/api/folders/select" && init.method === "POST") return Response.json({ path: "C:\\Media\\YouTube" });
    if (path === "/api/storage") return Response.json({ warnings: storageWarnings });
    if (path === "/api/settings") return Response.json({ settings: { defaultQuality: "best", defaultVideoStrategy: "best", allow360pFallback: false, maxConcurrentDownloads: 3, bandwidthLimitBytesPerSec: 0, notificationsEnabled, downloadLocation: "C:\\Downloads\\YouTube_Vault", namingPattern: "{channel} - {title} [{resolution}]", subfolderSorting: "channel", defaultCategory: "General", userCategories: ["General", "Music"], outputFileMode: "0600", outputFolderMode: "0700", retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 }, sources: { retention: "SQLite (active)", jobTimeout: "SQLite (active)", chromePath: "SQLite (active)", downloadSlots: "SQLite (active)" }, effective: { retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 } });
    if (path === "/api/events") {
      const settings = { defaultQuality: "best", defaultVideoStrategy: "best", allow360pFallback: false, maxConcurrentDownloads: 3, bandwidthLimitBytesPerSec: 0, notificationsEnabled, downloadLocation: "C:\\Downloads\\YouTube_Vault", namingPattern: "{channel} - {title} [{resolution}]", subfolderSorting: "channel", defaultCategory: "General", userCategories: ["General", "Music"], outputFileMode: "0600", outputFolderMode: "0700", retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 };
      const settingsSources = { retention: "SQLite (active)", jobTimeout: "SQLite (active)", chromePath: "SQLite (active)", downloadSlots: "SQLite (active)" };
      const settingsEffective = { retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 };
      const events = [{ type: "snapshot", jobs: rows, settings, settingsSources, settingsEffective }, ...(liveEvent ? [liveEvent] : [])];
      const body = events.map((event, index) => `id: ${index + 1}\nevent: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`).join("");
      if (keepEventsOpen) {
        let eventID = events.length;
        return new Response(new ReadableStream({
          start(controller) {
            controller.enqueue(new TextEncoder().encode(body));
            emitLiveEvent = event => controller.enqueue(new TextEncoder().encode(`id: ${++eventID}\nevent: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`));
          },
        }), { headers: { "Content-Type": "text/event-stream" } });
      }
      return new Response(body, { headers: { "Content-Type": "text/event-stream" } });
    }
    if (path === "/api/inspect") return Response.json(inspection);
    if (path === "/api/jobs" && init.method === "POST") return Response.json(job, { status: 202 });
    if (path === "/api/jobs") return Response.json({ jobs: rows });
    if (path === "/api/library/files") {
      const allItems = rows.flatMap(job => (job.files || []).map(file => ({ ...job, files: [file] })));
      const mediaCounts = {
        video: allItems.filter(job => (job.files[0].mediaType || job.mediaType || "video") === "video").length,
        audio: allItems.filter(job => (job.files[0].mediaType || job.mediaType || "video") === "audio").length,
        favorites: allItems.filter(job => organizationResponse.favorites.includes(job.id + ":" + job.files[0].id)).length,
        playlists: new Set(allItems.filter(job => job.kind === "playlist").map(job => job.id)).size,
      };
      const facets = valueFor => [...allItems.reduce((values, job) => {
        const value = valueFor(job);
        values.set(value, (values.get(value) || 0) + 1);
        return values;
      }, new Map())].map(([value, count]) => ({ value, count }));
      const params = new URL(url).searchParams;
      const type = params.get("type");
      const category = params.get("category");
      const channel = params.get("channel");
      const rawSearch = params.get("q") || "";
      if (new TextEncoder().encode(rawSearch).length > 200) return Response.json({ error: "q must be 200 characters or fewer" }, { status: 400 });
      const search = foldText(rawSearch.trim());
      const collection = organizationResponse.collections.find(value => value.id === params.get("collection"));
      let items = rows
        .flatMap(job => (job.files || []).map(file => ({ ...job, files: [file] })))
        .filter(job => {
          const file = job.files[0];
          const mediaType = file.mediaType || job.mediaType || "video";
          const mediaCategory = job.category || file.category || "Uncategorized";
          const mediaChannel = file.author?.trim() || "Unknown channel";
          const key = job.id + ":" + file.id;
          const text = foldText([job.title, job.url, job.category, file.title, file.name, file.outputName, file.author, file.category, file.chapterTitle, ...(file.chapters || []).map(chapter => chapter.title)].join(" "));
          return (!type || mediaType === type) && (!category || mediaCategory === category)
            && (!channel || mediaChannel === channel) && (!search || text.includes(search))
            && (params.get("favorites") !== "1" || organizationResponse.favorites.includes(key))
            && (!params.get("collection") || collection?.itemKeys.includes(key))
            && (params.get("playlists") !== "1" || job.kind === "playlist")
            && (!params.get("source") || job.id === params.get("source"))
            && (params.get("recent") !== "1" || new Date(job.createdAt).getTime() > Date.now() - 30 * 86400000);
        });
      const sort = params.get("sort") || "recent";
      const compareKey = job => {
        const file = job.files[0];
        if (sort === "title") return (file.title || file.outputName || file.name || "").toLowerCase();
        if (sort === "size") return file.size || 0;
        if (sort === "duration") return file.durationSeconds || 0;
        return job.createdAt;
      };
      items = items.sort((a, b) => {
        const ka = compareKey(a), kb = compareKey(b);
        const direction = sort === "oldest" || sort === "title" ? 1 : -1;
        return (ka < kb ? -direction : ka > kb ? direction : 0) ||
          (a.files[0].id < b.files[0].id ? -direction : a.files[0].id > b.files[0].id ? direction : 0);
      });
      const limit = Number(params.get("limit") || 50);
      const offset = Number(params.get("cursor") || 0);
      const paged = items.slice(offset, offset + limit);
      return Response.json({
        mediaCounts,
        categories: facets(job => job.category || job.files[0].category || "Uncategorized"),
        channels: facets(job => job.files[0].author?.trim() || "Unknown channel"),
        stats: { files: allItems.length, logicalBytes: allItems.reduce((sum, job) => sum + job.files[0].size, 0), managedBytes: 0, publishedBytes: 0 },
        jobs: paged, totalFiles: items.length, totalJobs: new Set(items.map(job => job.id)).size,
        nextCursor: offset + limit < items.length ? String(offset + limit) : undefined,
      });
    }
    if (path === "/api/library") return Response.json({ jobs: rows.filter(item => ["completed", "partial", "failed", "cancelled"].includes(item.status) && item.files?.length > 0) });
    if (path === "/api/queue/order" && init.method === "PUT") {
      const { jobIds } = JSON.parse(init.body);
      const ordered = jobIds.map((id, index) => ({ ...rows.find(item => item.id === id), queuePosition: index + 1 }));
      rows = rows.map(item => ordered.find(updated => updated.id === item.id) ?? item);
      return Response.json({ jobs: ordered });
    }
    if (path === "/api/jobs/bulk" && init.method === "POST") {
      const { action, jobIds } = JSON.parse(init.body);
      if (jobIds.length > 100) return Response.json({ error: "Too many IDs" }, { status: 400 });
      const accepted = jobIds.filter(id => !rejectedBulkIDs.has(id));
      const deletedIds = action === "delete" ? accepted : [];
      const updates = rows.filter(item => accepted.includes(item.id)).map(item => ({ ...item, status: action === "pause" ? "paused" : action === "resume" ? "queued" : action === "cancel" ? "cancelled" : item.status }));
      rows = rows.filter(item => !deletedIds.includes(item.id)).map(item => updates.find(update => update.id === item.id) ?? item);
      return Response.json({ jobs: updates.filter(() => action !== "delete"), deletedIds, failures: jobIds.filter(id => rejectedBulkIDs.has(id)).map(jobId => ({ jobId, error: "Job has an active transfer" })) });
    }
    if (path.endsWith("/retry-failed") && init.method === "POST") {
      const id = path.split("/").at(-2);
      const current = rows.find(item => item.id === id) ?? job;
      const updated = { ...current, status: "queued", items: (current.items ?? []).map(item => ["failed", "cancelled"].includes(item.status) ? { ...item, status: "queued", error: "", retryRequested: true } : item) };
      rows = rows.map(item => item.id === id ? updated : item);
      return Response.json(updated, { status: 202 });
    }
    if (path.endsWith("/configuration") && init.method === "PUT") {
      const id = path.split("/").at(-2);
      const current = rows.find(item => item.id === id) ?? job;
      const updated = { ...current, ...JSON.parse(init.body) };
      rows = rows.map(item => item.id === id ? updated : item);
      return Response.json(updated);
    }
    if (path.endsWith("/next") && init.method === "POST") {
      const id = path.split("/").at(-2);
      const queued = rows.filter(item => item.status === "queued").sort((a, b) => (a.queuePosition ?? 999) - (b.queuePosition ?? 999));
      const ordered = [queued.find(item => item.id === id), ...queued.filter(item => item.id !== id)].filter(Boolean).map((item, index) => ({ ...item, queuePosition: index + 1 }));
      rows = rows.map(item => ordered.find(updated => updated.id === item.id) ?? item);
      return Response.json({ jobs: ordered });
    }
    if (path.endsWith("/items") && init.method === "PUT") {
      const id = path.split("/").at(-2);
      const current = rows.find(item => item.id === id) ?? job;
      const { playlistIndexes } = JSON.parse(init.body);
      const items = playlistIndexes.map((playlistIndex, index) => ({ ...current.items.find(item => item.playlistIndex === playlistIndex), index: index + 1 }));
      const updated = { ...current, items };
      rows = rows.map(item => item.id === id ? updated : item);
      return Response.json(updated);
    }
    if (path.endsWith("/cancel")) return Response.json({ ...job, status: "cancelled" });
    if (path.endsWith("/pause")) return Response.json({ ...job, status: "paused" });
    if (path.endsWith("/resume")) return Response.json({ ...job, status: "queued" });
    if (path.endsWith("/retry-item") && init.method === "POST") {
      const id = path.split("/").at(-2);
      const current = rows.find(item => item.id === id) ?? job;
      const { index } = JSON.parse(init.body);
      const updated = {
        ...current,
        status: "queued",
        error: "",
        queuePosition: 99,
        items: (current.items ?? []).map(item => item.index === index
          ? { ...item, status: "queued", error: "", retryRequested: true }
          : item),
      };
      rows = rows.map(item => item.id === id ? updated : item);
      return Response.json(updated, { status: 202 });
    }
    if (path.endsWith("/retry")) return Response.json({ ...job, id: "retried-job" }, { status: 202 });
    if (path.endsWith("/ticket")) return Response.json({ path: "/api/downloads/test-ticket" });
    if (path.endsWith("/thumbnail") && init.method !== "POST") return new Response(new Blob(["local-thumbnail"], { type: "image/jpeg" }), { status: 200, headers: { "Content-Type": "image/jpeg" } });
    if (path.endsWith("/filesystem") && init.method === "POST") return Response.json({ path: "C:\\Media\\test.mp4" });
    if (init.method === "DELETE" && path.endsWith("/published")) {
      const current = rows[0] ?? job;
      return Response.json({ ...current, files: (current.files ?? []).map(file => ({ ...file, publishedAvailable: false })) });
    }
    if (init.method === "DELETE" && path.endsWith("/managed")) {
      const current = rows[0] ?? job;
      return Response.json({ ...current, files: (current.files ?? []).map(file => ({ ...file, managedAvailable: false })) });
    }
    if (init.method === "DELETE" && path.includes("/library-items/")) {
      const parts = path.split("/");
      const itemKey = parts[3] + ":" + parts[5];
      if (rejectedLibraryFileKeys.has(itemKey)) return Response.json({ error: "Vault item is in use" }, { status: 409 });
      rows = rows.map(item => item.id === parts[3]
        ? { ...item, files: (item.files ?? []).filter(file => file.id !== parts[5]) }
        : item);
      return new Response(null, { status: 204 });
    }
    if (init.method === "DELETE") return new Response(null, { status: 204 });
    return Response.json({ error: "Not found." }, { status: 404 });
  };
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(createElement(HomePage));
    await new Promise(resolve => setTimeout(resolve, 0));
  });
});
afterEach(async () => {
  delete testWindow.go;
  await act(async () => root.unmount());
  container.remove();
  globalThis.fetch = realFetch;
});

function button(label) {
  const buttons = [...container.querySelectorAll("button")];
  return buttons.find(item => item.textContent.trim() === label)
    ?? buttons.find(item => item.textContent.trim().startsWith(label));
}
async function click(element) {
  expect(element).toBeTruthy();
  await act(async () => { element.click(); });
}
async function contextMenu(element) {
  expect(element).toBeTruthy();
  await act(async () => { element.dispatchEvent(new testWindow.MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 240, clientY: 180 })); });
  return document.querySelector('[role="menu"]');
}
function menuItem(label) {
  return [...document.querySelectorAll('[role="menuitem"]')].find(item => item.textContent === label);
}
async function setInput(element, value) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(testWindow.HTMLInputElement.prototype, "value").set.call(element, value);
    element.dispatchEvent(new testWindow.Event("input", { bubbles: true }));
  });
}
async function setTextarea(element, value) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(testWindow.HTMLTextAreaElement.prototype, "value").set.call(element, value);
    element.dispatchEvent(new testWindow.Event("input", { bubbles: true }));
  });
}
async function setSelect(element, value) {
  await act(async () => {
    Object.getOwnPropertyDescriptor(testWindow.HTMLSelectElement.prototype, "value").set.call(element, value);
    element.dispatchEvent(new testWindow.Event("change", { bubbles: true }));
  });
}
async function connect() {
  expect(container.textContent).toContain("Ready");
}
async function remount() {
  requests = [];
  await act(async () => root.unmount());
  root = createRoot(container);
  await act(async () => {
    root.render(createElement(HomePage));
    await new Promise(resolve => setTimeout(resolve, 10));
  });
}

describe("Downloader UI and Go API integration", () => {
  test("keeps global Browse counts across section changes, filters, and pagination and refreshes favorites", async () => {
    const files = Array.from({ length: 62 }, (_, index) => ({
      id: `count-${index}`, title: `Count media ${index}`, name: `${index}.mp4`, size: 100,
      mediaType: index < 7 ? "video" : "audio", publishedAvailable: true,
    }));
    rows = [{ ...job, status: "completed", files }];
    organizationResponse = { revision: 1, favorites: ["fixture-job:count-0", "missing:stale"], collections: [] };
    await remount();
    await click(button("Vault"));
    const counts = () => [...container.querySelectorAll('nav[aria-label="Media sections"] button')].map(item => item.textContent.trim());
    const expected = ["All media62", "Videos7", "Audio55", "Favorites1", "Recently added", "Playlists1", "Channels1"];
    expect(counts()).toEqual(expected);
    for (const section of ["Videos", "Audio", "Favorites", "Recently added", "Playlists", "All media"]) {
      const target = [...container.querySelectorAll('nav[aria-label="Media sections"] button')].find(item => item.textContent.startsWith(section));
      await click(target);
      await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
      expect(counts()).toEqual(expected);
    }
    await click(button("Load more"));
    expect(counts()).toEqual(expected);
    await setInput(container.querySelector('input[aria-label="Search vault"]'), "Count media 0");
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(counts().slice(0, 6)).toEqual(expected.slice(0, 6));
    await click(container.querySelector('button[aria-label="Remove favorite: Count media 0"]'));
    expect(counts()[3]).toBe("Favorites0");
  });

  test("opens status-aware download menus and runs the existing pause command", async () => {
    rows = [{ ...job, kind: "video", title: "Context clip", url: "https://www.youtube.com/watch?v=abcdefghijk", status: "downloading" }];
    await remount();
    await contextMenu(container.querySelector('article[aria-label="Context clip"]'));
    expect(menuItem("Pause")).toBeTruthy();
    expect(menuItem("Resume")).toBeUndefined();
    expect(menuItem("Retry")).toBeUndefined();
    await click(menuItem("Pause"));
    expect(requests.some(item => item.path === "/api/jobs/fixture-job/pause" && item.method === "POST")).toBe(true);
    expect(document.querySelector('[role="menu"]')).toBeNull();
  });

  test("supports menu keyboard navigation, focus restoration, outside dismissal, and native text menus", async () => {
    rows = [{ ...job, kind: "video", title: "Keyboard clip", status: "paused" }];
    await remount();
    const card = container.querySelector('article[aria-label="Keyboard clip"]');
    card.focus();
    await act(async () => { card.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "F10", shiftKey: true, bubbles: true, cancelable: true })); });
    expect(document.activeElement).toBe(menuItem("Resume"));
    await act(async () => { document.activeElement.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "ArrowDown", bubbles: true })); });
    expect(document.activeElement).toBe(menuItem("Cancel"));
    await act(async () => { document.activeElement.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "Escape", bubbles: true })); });
    expect(document.querySelector('[role="menu"]')).toBeNull();
    expect(document.activeElement).toBe(card);
    await contextMenu(card);
    await act(async () => { document.body.dispatchEvent(new testWindow.Event("pointerdown", { bubbles: true })); });
    expect(document.querySelector('[role="menu"]')).toBeNull();
    await contextMenu(container.querySelector('input[aria-label="Search queue"]'));
    expect(document.querySelector('[role="menu"]')).toBeNull();
  });

  test("Vault menus target the right-clicked file and keep scoped deletion confirmation", async () => {
    rows = [{ ...job, status: "completed", files: [
      { id: "first", title: "First clip", name: "first.mp4", size: 1024, publishedAvailable: true, outputRelativePath: "first.mp4" },
      { id: "second", title: "Second clip", name: "second.mp4", size: 1024, publishedAvailable: true, outputRelativePath: "second.mp4" },
    ] }];
    await remount();
    await click(button("Vault"));
    const card = container.querySelector('[data-media-card][aria-label="Select Second clip"]');
    await contextMenu(card);
    expect(card.getAttribute("aria-pressed")).toBe("true");
    await click(menuItem("Reveal"));
    expect(JSON.parse(requests.find(item => item.path.endsWith("/filesystem")).body)).toEqual({ fileId: "second", action: "reveal" });
    await contextMenu(card);
    testWindow.confirm = () => false;
    await click(menuItem("Delete selected file"));
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
    await contextMenu(card);
    testWindow.confirm = () => true;
    await click(menuItem("Delete selected file"));
    expect(requests.some(item => item.path === "/api/jobs/fixture-job/library-files/second" && item.method === "DELETE")).toBe(true);
    expect(requests.some(item => item.path.endsWith("/all") && item.method === "DELETE")).toBe(false);
  });

  test("Vault menus preserve multi-selection and disable unavailable file commands", async () => {
    rows = [{ ...job, status: "completed", files: [
      { id: "first", title: "First clip", name: "first.mp4", size: 1024, publishedAvailable: true, outputRelativePath: "first.mp4" },
      { id: "second", title: "Missing clip", name: "missing.mp4", size: 1024, publishedAvailable: false },
    ] }];
    await remount();
    await click(button("Vault"));
    const first = container.querySelector('[data-media-card][aria-label="Select First clip"]');
    const second = container.querySelector('[data-media-card][aria-label="Select Missing clip"]');
    await contextMenu(second);
    expect(menuItem("Preview").disabled).toBe(true);
    expect(menuItem("Reveal").disabled).toBe(true);
    expect(menuItem("Delete selected file").disabled).toBe(true);
    expect(menuItem("Forget item").disabled).toBe(false);
    await act(async () => { document.body.dispatchEvent(new testWindow.Event("pointerdown", { bubbles: true })); });
    await click(first);
    await act(async () => { second.dispatchEvent(new testWindow.MouseEvent("click", { bubbles: true, ctrlKey: true })); });
    await contextMenu(first);
    expect(menuItem("Favorite 2 selected items")).toBeTruthy();
    expect(menuItem("Delete entire download")).toBeUndefined();
    await click(menuItem("Favorite 2 selected items"));
    expect([...organizationResponse.favorites].sort()).toEqual(["fixture-job:first", "fixture-job:second"]);
  });

  test("Settings context commands reveal advanced settings and leave input editing native", async () => {
    await click(button("Settings"));
    await contextMenu(container.querySelector('div[aria-label="Settings"]'));
    await click(menuItem("Show advanced settings"));
    expect(container.querySelector('button[aria-label="Advanced settings"]').getAttribute("aria-expanded")).toBe("true");
    await contextMenu(container.querySelector("#download-location"));
    expect(document.querySelector('[role="menu"]')).toBeNull();
  });

  test("associates inline link feedback with single and multiple link fields", async () => {
    for (const multiple of [false, true]) {
      if (multiple) await click(button("Multiple links"));
      const input = container.querySelector("#video-url");
      expect(button("View options").disabled).toBe(true);
      expect(input.getAttribute("aria-describedby")).toBe("video-url-feedback");
      expect(container.querySelector("#video-url-feedback").textContent).toContain("Paste a YouTube link");
      await (multiple ? setTextarea : setInput)(input, "not-a-link");
      await click(button("View options"));
      expect(input.getAttribute("aria-invalid")).toBe("true");
      expect(container.querySelector("#video-url-feedback").textContent).toBe("Enter a complete YouTube link, including https://");
      expect(requests.some(item => item.path === "/api/inspect")).toBe(false);
      await (multiple ? setTextarea : setInput)(input, "");
      expect(input.getAttribute("aria-invalid")).toBe("false");
    }
  });

  test("shows unsaved preferences across tabs and clears the indicator after revert or save", async () => {
    await click(button("Settings"));
    expect(container.querySelectorAll('button[type="submit"]')).toHaveLength(1);
    const about = [...container.querySelectorAll("details")].find(node => node.querySelector("summary")?.textContent === "About & updates");
    expect(about.open).toBe(false);
    const originalPath = container.querySelector("#download-location").value;
    await setInput(container.querySelector("#download-location"), originalPath + "-new");
    expect(container.textContent).toContain("Unsaved changes");
    await click(button("Queue"));
    await click(button("Settings"));
    expect(container.textContent).toContain("Unsaved changes");
    await setInput(container.querySelector("#download-location"), originalPath);
    expect(container.textContent).not.toContain("Unsaved changes");
    await setInput(container.querySelector("#download-location"), originalPath + "-saved");
    await click(button("Save preferences"));
    expect(container.textContent).not.toContain("Unsaved changes");
    expect(button("Saved")).toBeTruthy();
  });

  test("retains a thumbnail placeholder when artwork is missing or fails", async () => {
    rows = [{ ...job, status: "completed", files: [
      { id: "missing-art", name: "missing.mp4", size: 1000, publishedAvailable: true },
      { id: "broken-art", name: "broken.mp4", size: 1000, publishedAvailable: true, thumbnailUrl: "https://i.ytimg.com/vi/broken/hqdefault.jpg" },
    ] }];
    await remount();
    await click(button("Vault"));
    expect(container.querySelectorAll("[data-media-card] [data-thumbnail-placeholder]")).toHaveLength(2);
    const image = container.querySelector('[data-media-card] img');
    await act(async () => image.dispatchEvent(new testWindow.Event("error")));
    expect(container.querySelector('[data-media-card] img')).toBeNull();
    expect(container.querySelectorAll("[data-media-card] [data-thumbnail-placeholder]")).toHaveLength(2);
  });

  test("uses desktop app language across the main screens and advanced settings", async () => {
    const assertProductCopy = () => {
      const copy = container.textContent + [...container.querySelectorAll("[title], [aria-label]")].map(element => `${element.getAttribute("title") || ""} ${element.getAttribute("aria-label") || ""}`).join(" ");
      expect(copy).not.toMatch(/SQLite|\bGo (?:service|backend|worker|duration|engine|powered)|\bbackend\b|HTTP Range|\bSSE\b|127\.0\.0\.1|localhost|Notification API|CHROME_PATH/i);
    };
    assertProductCopy();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/playlist?list=PL_example");
    await click(button("View options"));
    assertProductCopy();
    await click(button("Vault"));
    assertProductCopy();
    await click(button("Settings"));
    assertProductCopy();
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    assertProductCopy();
    expect(container.textContent).toContain("Currently applied:");
    expect(container.textContent).not.toContain("source:");
  });
  test("turns internal data failures into actionable app messages without changing media errors", () => {
    expect(userFacingMessage("SQLite database is locked")).toContain("Close any other copy");
    expect(userFacingMessage("state database schema is malformed")).toContain("Keep a backup");
    expect(userFacingMessage("The built-in Go service is starting")).toBe("The app is starting");
    expect(userFacingMessage("This video is unavailable in your region")).toBe("This video is unavailable in your region");
    expect(userFacingMessage("Could not download SQLite tutorial: video unavailable")).toBe("Could not download SQLite tutorial: video unavailable");
  });

  test("connects to the built-in Go service automatically", () => {
    expect(container.textContent).toContain("No downloads yet");
    expect(container.textContent).toContain("Ready");
    expect(requests.some(item => item.path === "/api/health")).toBe(true);
    expect(requests.some(item => item.path === "/api/jobs")).toBe(true);
    expect(requests.some(item => item.path === "/api/settings")).toBe(true);
    expect(requests.every(item => item.url.startsWith("http://127.0.0.1:8080/"))).toBe(true);
  });
  test("does not hide service readiness failures", async () => {
    missing = ["writable storage"];
    await remount();
    await click(button("Settings"));
    expect(container.querySelector('[role="alert"]').textContent).toContain("writable storage");
    expect(container.querySelector('[role="status"][aria-label="App reconnecting"]')).toBeTruthy();
    expect(requests.some(item => item.path === "/api/jobs")).toBe(false);
  });
  test("shows saved corruption diagnostics without exposing quarantined payloads", async () => {
    diagnosticsResponse = {
      count: 1,
      issues: [{ id: 1, detectedAt: "2026-09-24T12:00:00Z", sourceTable: "queue_items", sourceColumn: "file_ids_json", recordKey: "job/item:1", error: "malformed JSON", action: "Cleared malformed grouped-file IDs; preserved the primary file." }],
    };
    await remount();
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    await act(async () => new Promise(resolve => setTimeout(resolve, 0)));
    expect(requests.some(item => item.path === "/api/diagnostics")).toBe(true);
    expect(container.textContent).toContain("Saved data diagnostics");
    expect(container.textContent).toContain("Vault entry");
    expect(container.textContent).toContain("Saved information was repaired");
    expect(container.textContent).not.toContain("private-raw-payload");
  });
  test("downloads the Vault export archive from Settings", async () => {
    const originalCreate = URL.createObjectURL;
    const originalRevoke = URL.revokeObjectURL;
    const originalClick = testWindow.HTMLAnchorElement.prototype.click;
    URL.createObjectURL = () => "blob:library-export";
    URL.revokeObjectURL = () => {};
    let target;
    testWindow.HTMLAnchorElement.prototype.click = function () { target = this.href; };
    try {
      await remount();
      await click(button("Settings"));
      await click(button("Export Vault"));
      expect(requests.some(item => item.path === "/api/library/export" && item.method === undefined)).toBe(true);
      expect(target).toBe("blob:library-export");
      expect(container.textContent).toContain("Vault export downloaded.");
      expect(container.textContent).toContain("Media files are not included.");
      expect(container.textContent).toContain("The ZIP also includes a private database snapshot");
    } finally {
      URL.createObjectURL = originalCreate;
      URL.revokeObjectURL = originalRevoke;
      testWindow.HTMLAnchorElement.prototype.click = originalClick;
    }
  });
  test("uploads a Vault export ZIP from Settings and refreshes Vault data", async () => {
    await remount();
    await click(button("Settings"));
    const libraryRequestsBeforeImport = requests.filter(item => item.path === "/api/library/files").length;
    const input = container.querySelector('input[type="file"][aria-label="Choose Vault export ZIP"]');
    expect(input).toBeTruthy();
    const archive = new testWindow.File(["zip archive bytes"], "vault.zip", { type: "application/zip" });
    Object.defineProperty(input, "files", { configurable: true, value: [archive] });
    await act(async () => { input.dispatchEvent(new testWindow.Event("change", { bubbles: true })); });
    await act(async () => new Promise(resolve => setTimeout(resolve, 0)));
    const request = requests.find(item => item.path === "/api/library/import");
    expect(request?.method).toBe("POST");
    expect(new Headers(request?.headers).get("Content-Type")).toBe("application/zip");
    expect(request?.body).toBe(archive);
    expect(requests.filter(item => item.path === "/api/library/files").length).toBeGreaterThan(libraryRequestsBeforeImport);
    expect(container.textContent).toContain("Imported 3 Vault files and restored favorites and collections.");
    expect(container.textContent).toContain("settings, queues, and history stay on this device");
  });
  test("rejects an incompatible backend without manual setup", async () => {
    healthEngine = undefined;
    await remount();
    await click(button("Settings"));
    expect(container.querySelector('[role="alert"]').textContent).toContain("Please reinstall the latest version");
    expect(requests.some(item => item.path === "/api/jobs")).toBe(false);
  });
  test("inspects a playlist and submits it only after permission confirmation", async () => {
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk&list=PL_example&index=4");
    await click(button("View options"));
    expect(requests.some(item => item.path === "/api/inspect" && JSON.parse(item.body).url === inspection.url)).toBe(true);
    expect(container.textContent).toContain("Test playlist");
    expect(container.textContent).toContain("2 of 2 selectable playlist items selected");
    expect(button("Add 2 to queue").disabled).toBe(true);
    await click(button("Choose items"));
    await click(container.querySelector('input[aria-label="Select playlist item 2"]'));
    expect(container.textContent).toContain("1 of 2 selectable playlist items selected");
    const category = container.querySelector('select[aria-label^="Category for"]');
    await setSelect(category, "Music");
    const videoFormat = container.querySelector('select[aria-label^="Video format for"]');
    expect(videoFormat).toBeTruthy();
    await setSelect(videoFormat, "vp9");
    await click(container.querySelector('input[aria-label="Confirm download rights"]'));
    await click(button("Add 1 to queue"));
    const create = requests.find(item => item.path === "/api/jobs" && item.method === "POST");
    expect(JSON.parse(create.body)).toEqual({
      url: inspection.url, quality: "best", videoStrategy: "vp9", mediaType: "video", category: "Music", rightsConfirmed: true,
      items: [playlistEntries[0]],
    });
    expect(container.textContent).toContain("1 download added to the queue.");
  });
  test("queues a selected caption language and SRT sidecar format", async () => {
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/playlist?list=PL_example");
    await click(button("View options"));
    const captions = container.querySelector('select[aria-label^="Captions for"]');
    expect(captions).toBeTruthy();
    expect(captions.textContent).toContain("English");
    expect(captions.textContent).toContain("Spanish · auto");
    await setSelect(captions, "en");
    const format = container.querySelector('select[aria-label^="Caption format for"]');
    expect(format).toBeTruthy();
    await setSelect(format, "srt");
    await click(container.querySelector('input[aria-label="Confirm download rights"]'));
    await click(button("Add 2 to queue"));
    expect(container.textContent).toContain("2 downloads added to the queue.");
    const creates = requests.filter(item => item.path === "/api/jobs" && item.method === "POST");
    const body = JSON.parse(creates.at(-1).body);
    expect(body.subtitleLanguage).toBe("en");
    expect(body.subtitleFormat).toBe("srt");
  });

  test("applies batch inspection settings without removing per-item controls", async () => {
    await connect();
    await click(button("Multiple links"));
    await setTextarea(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk\nhttps://www.youtube.com/watch?v=lmnopqrstuv");
    await click(button("View options"));
    expect(container.querySelector('select[aria-label="Apply media type to all"]')).toBeTruthy();
    expect(container.querySelector('select[aria-label="Apply video format to all"]')).toBeTruthy();
    expect(container.querySelector('select[aria-label="Apply MP3 bitrate to all"]')).toBeTruthy();

    await setSelect(container.querySelector('select[aria-label="Apply quality to all"]'), "720");
    await setSelect(container.querySelector('select[aria-label="Apply category to all"]'), "Music");

    const qualities = [...container.querySelectorAll('select[aria-label^="Quality for"]')];
    const categories = [...container.querySelectorAll('select[aria-label^="Category for"]')];
    expect(qualities).toHaveLength(2);
    expect(categories).toHaveLength(2);
    expect(qualities.every(item => item.value === "720")).toBe(true);
    expect(categories.every(item => item.value === "Music")).toBe(true);

    await setSelect(categories[0], "General");
    expect(categories[0].value).toBe("General");
    expect(categories[1].value).toBe("Music");
  });
  test("supports Select all, Clear all, and MP3 aggregate estimates for playlists", async () => {
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/playlist?list=PL_example");
    await click(button("View options"));
    await click(button("Choose items"));
    await click(button("Clear all"));
    expect(container.textContent).toContain("0 of 2 selectable playlist items selected");
    expect(button("Add 0 to queue").disabled).toBe(true);
    await click(button("Select all"));
    expect(container.textContent).toContain("2 of 2 selectable playlist items selected");
    await setSelect(container.querySelector('select[aria-label^="Media type for"]'), "audio");
    expect(container.textContent).toContain("Approx. MP3 output");
  });

  test("queues original M4A audio without an MP3 bitrate", async () => {
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk&list=PL_example&index=4");
    await click(button("View options"));
    await setSelect(container.querySelector('select[aria-label^="Media type for"]'), "audio");
    await setSelect(container.querySelector('select[aria-label^="Audio format for"]'), "m4a");
    expect(container.querySelector('select[aria-label^="MP3 bitrate for"]')).toBeFalsy();
    await click(container.querySelector('input[aria-label="Confirm download rights"]'));
    await click(button("Add 2 to queue"));
    const creates = requests.filter(item => item.path === "/api/jobs" && item.method === "POST");
    const body = JSON.parse(creates.at(-1).body);
    expect(body.audioFormat).toBe("m4a");
    expect(body.audioBitrate).toBeUndefined();
    expect(body.mediaType).toBe("audio");
  });

  test("shows build metadata and an available stable release", async () => {
    healthVersion = "v1.1.0";
    updateResponse = {
      currentVersion: "v1.1.0",
      latestVersion: "v1.2.0",
      updateAvailable: true,
      releaseUrl: "https://github.com/ajbergh/yt-dl-go/releases/tag/v1.2.0",
      publishedAt: "2026-09-21T12:00:00Z",
      automaticUpdate: false,
      note: "Automatic self-update is disabled until OS-native signing/notarization and rollback-safe replacement are implemented.",
    };
    await remount();
    await click(button("Settings"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(container.textContent).toContain("Version v1.1.0");
    expect(container.textContent).toContain("v1.2.0 is available");
    const releaseLink = [...container.querySelectorAll("a")].find(link => link.textContent.includes("View update"));
    expect(releaseLink?.getAttribute("href")).toBe("https://github.com/ajbergh/yt-dl-go/releases/tag/v1.2.0");
    expect(requests.some(item => item.path === "/api/update")).toBe(true);
  });

  test("shows development build update state without pretending self-update is available", async () => {
    await click(button("Settings"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
    expect(container.textContent).toContain("Version Preview");
    expect(container.textContent).toContain("You are using a preview version");
    expect(container.textContent).toContain("Updates are installed manually");
  });

  test("hides advanced tweaks initially and preserves edits when collapsed", async () => {
    await click(button("Settings"));
    const toggle = () => container.querySelector('button[aria-label="Advanced settings"]');
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    expect(container.querySelector("#advanced-settings")).toBeNull();
    expect(requests.some(item => item.path === "/api/diagnostics")).toBe(false);
    expect(container.querySelector("#download-location")).toBeTruthy();
    expect(container.querySelector('button[aria-label="System notifications"]')).toBeTruthy();
    expect(container.textContent).toContain("Best available");
    await click(toggle());
    expect(toggle().getAttribute("aria-expanded")).toBe("true");
    await setSelect(container.querySelector('select[aria-label="Default video format"]'), "vp9");
    await click(toggle());
    expect(container.querySelector("#advanced-settings")).toBeNull();
    expect(container.textContent).toContain("Prefer VP9");
    await click(button("Save preferences"));
    const save = requests.find(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(save.body).defaultVideoStrategy).toBe("vp9");
    await click(toggle());
    expect(container.querySelector('select[aria-label="Default video format"]').value).toBe("vp9");
  });

  test("restores automatic video selection while preserving output and transfer preferences", async () => {
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    await setSelect(container.querySelector('select[aria-label="Default maximum video quality"]'), "720");
    await setSelect(container.querySelector('select[aria-label="Default video format"]'), "av1");
    await click(container.querySelector('input[aria-label="Allow 360p recovery fallback"]'));
    await setInput(container.querySelector('input[aria-label="Global bandwidth limit in MiB per second"]'), "5");
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    await click(button("Use automatic video defaults"));
    await click(button("Save preferences"));
    const save = requests.find(item => item.path === "/api/settings" && item.method === "PUT");
    const saved = JSON.parse(save.body);
    expect(saved.defaultQuality).toBe("best");
    expect(saved.defaultVideoStrategy).toBe("best");
    expect(saved.allow360pFallback).toBe(false);
    expect(saved.bandwidthLimitBytesPerSec).toBe(5 * 1024 * 1024);
    expect(saved.outputFileMode).toBe("0600");
    expect(saved.outputFolderMode).toBe("0700");
    expect(saved.storageMode).toBeUndefined();
  });

  test("warns about low destination disk space without blocking downloads", async () => {
    storageWarnings = [{ path: "C:\\Downloads\\YouTube_Vault", freeBytes: 4, totalBytes: 100, freePercent: 4 }];
    await remount();
    expect(container.textContent).toContain("Low disk space:");
    expect(container.textContent).toContain("less than 5% free. Downloads will continue.");
    expect(container.textContent).toContain("C:\\Downloads\\YouTube_Vault");
    storageWarnings = [];
    await remount();
    expect(container.textContent).not.toContain("Low disk space:");
  });

  test("persists only a supported preference through the service API", async () => {
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    expect(container.textContent).toContain("Performance and limits");
    expect(container.textContent).toContain("Currently applied:");
    expect(container.querySelector('input[aria-label="Maximum bytes per job"]')).toBeNull();
    const quality = container.querySelector('select[aria-label="Default maximum video quality"]');
    await act(async () => {
      Object.getOwnPropertyDescriptor(testWindow.HTMLSelectElement.prototype, "value").set.call(quality, "720");
      quality.dispatchEvent(new testWindow.Event("change", { bubbles: true }));
    });
    const videoFormat = container.querySelector('select[aria-label="Default video format"]');
    expect(videoFormat).toBeTruthy();
    await setSelect(videoFormat, "av1");
    await click(button("Save preferences"));
    const save = requests.find(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(save.body)).toEqual({ defaultQuality: "720", defaultVideoStrategy: "av1", allow360pFallback: false, maxConcurrentDownloads: 3, bandwidthLimitBytesPerSec: 0, notificationsEnabled: false, downloadLocation: "C:\\Downloads\\YouTube_Vault", namingPattern: "{channel} - {title} [{resolution}]", subfolderSorting: "channel", defaultCategory: "General", userCategories: ["General", "Music"], outputFileMode: "0600", outputFolderMode: "0700", retention: "never", jobTimeout: "none", chromePath: "", downloadSlots: 4 });
    expect(container.textContent).toContain("Saved");
  });
  test("keeps 360p recovery disabled unless the user opts in", async () => {
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    const fallback = container.querySelector('input[aria-label="Allow 360p recovery fallback"]');
    expect(fallback).toBeTruthy();
    expect(fallback.checked).toBe(false);
    await click(fallback);
    await click(button("Save preferences"));
    const save = requests.find(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(save.body).allow360pFallback).toBe(true);
  });
  test("persists a global bandwidth limit in MiB per second", async () => {
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    const bandwidth = container.querySelector('input[aria-label="Global bandwidth limit in MiB per second"]');
    expect(bandwidth).toBeTruthy();
    expect(bandwidth.value).toBe("0");
    await setInput(bandwidth, "5");
    expect(container.textContent).toContain("5 MiB/s");
    await click(button("Save preferences"));
    const saves = requests.filter(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(saves.at(-1).body).bandwidthLimitBytesPerSec).toBe(5 * 1024 * 1024);
  });

  test("maps all roadmap terminal notification classes to concise system alerts", () => {
    const base = {
      ...job,
      title: "Notification fixture",
      completedCount: 1,
      totalCount: 2,
    };

    expect(terminalNotification({ ...base, kind: "playlist", status: "completed", error: "" })).toEqual({
      title: "Batch completed",
      body: "Notification fixture finished successfully.",
    });

    const failed = terminalNotification({ ...base, kind: "video", status: "failed", error: "Network request failed." });
    expect(failed?.title).toBe("Download failed");
    expect(failed?.body).toContain("Network request failed.");

    const partial = terminalNotification({ ...base, kind: "playlist", status: "partial", error: "One item failed." });
    expect(partial?.title).toBe("Playlist partially completed");
    expect(partial?.body).toContain("1 of 2 files completed");

    const storage = terminalNotification({ ...base, kind: "video", status: "failed", error: "Output storage disk is full." });
    expect(storage?.title).toBe("Download storage error");
    expect(storage?.body).toContain("Output storage disk is full.");

    expect(terminalNotification({ ...base, status: "downloading", error: "" })).toBeNull();
  });

  test("requests notification permission only when explicitly enabled and persists the choice", async () => {
    notificationPermission = "default";
    await click(button("Settings"));
    const toggle = container.querySelector('button[role="switch"][aria-label="System notifications"]');
    expect(toggle).toBeTruthy();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(notificationPermissionRequests).toBe(0);
    await click(toggle);
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 0)); });
    expect(notificationPermissionRequests).toBe(1);
    expect(container.querySelector('button[role="switch"][aria-label="System notifications"]').getAttribute("aria-checked")).toBe("true");
    expect(container.textContent).toContain("System notifications enabled");
    await click(button("Save preferences"));
    const saves = requests.filter(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(saves.at(-1).body).notificationsEnabled).toBe(true);
  });

  test("emits a system notification only for a live terminal transition", async () => {
    notificationsEnabled = true;
    notificationPermission = "granted";
    rows = [{
      ...job,
      id: "notify-job",
      kind: "video",
      mediaType: "video",
      title: "Notification fixture",
      status: "downloading",
      progress: 50,
      totalCount: 1,
      items: [{ index: 1, videoId: "abcdefghijk", title: "Notification fixture", status: "downloading", progress: 50, downloadedBytes: 500, totalBytes: 1000, speedBytesPerSec: 100, etaSeconds: 5 }],
    }];
    liveEvent = {
      type: "job-status",
      job: {
        ...rows[0],
        status: "completed",
        progress: 100,
        completedCount: 1,
        files: [{ id: "done-file", name: "done.mp4", size: 1000 }],
        items: [{ ...rows[0].items[0], status: "completed", progress: 100, downloadedBytes: 1000, totalBytes: 1000, speedBytesPerSec: 0, etaSeconds: 0, fileId: "done-file" }],
      },
    };
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(notifications).toHaveLength(1);
    expect(notifications[0].title).toBe("Download completed");
    expect(notifications[0].options.body).toContain("Notification fixture");
  });

  test("counts playlist downloads only on Queue and notifies each task once", async () => {
    notificationsEnabled = true;
    keepEventsOpen = true;
    const items = ["First task", "Second task", "Previously completed task"].map((title, index) => ({
      index: index + 1, title, status: index === 2 ? "completed" : "downloading",
      progress: 50, downloadedBytes: 500, totalBytes: 1000, speedBytesPerSec: 100, etaSeconds: 5,
    }));
    rows = [{ ...job, id: "playlist-tasks", status: "downloading", totalCount: 3, items,
      files: [{ id: "existing-file", name: "existing.mp4", size: 1000 }] }];
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    const nav = container.querySelector('nav[aria-label="Main navigation"]');
    expect([...nav.querySelectorAll("button")].find(node => node.textContent.startsWith("Queue")).textContent).toBe("Queue3");
    expect([...nav.querySelectorAll("button")].find(node => node.textContent.startsWith("Vault")).textContent).toBe("Vault");
    expect(notifications).toHaveLength(0);

    const completed = { ...rows[0], items: items.map(item => item.index === 1 ? { ...item, status: "completed" } : item) };
    await act(async () => {
      emitLiveEvent({ type: "job-file-finalized", job: completed });
      emitLiveEvent({ type: "snapshot", jobs: [completed] });
      await new Promise(resolve => setTimeout(resolve, 20));
    });
    expect(notifications).toHaveLength(1);
    expect(notifications[0].title).toBe("Download completed");
    expect(notifications[0].options.body).toContain("First task");

    const finished = { ...completed, status: "partial", items: completed.items.map(item => item.index === 2 ? { ...item, status: "failed", error: "Network request failed." } : item) };
    await act(async () => {
      emitLiveEvent({ type: "job-status", job: finished });
      emitLiveEvent({ type: "job-status", job: finished });
      await new Promise(resolve => setTimeout(resolve, 20));
    });
    expect(notifications).toHaveLength(2);
    expect(notifications[1].title).toBe("Download failed");
    expect(notifications[1].options.body).toContain("Second task");
    expect(notifications[0].options.tag).not.toBe(notifications[1].options.tag);
  });

  test("uses the native folder picker for download location", async () => {
    await click(button("Settings"));
    await click(button("Browse"));
    expect(requests.some(item => item.path === "/api/folders/select" && item.method === "POST")).toBe(true);
    expect(container.querySelector("#download-location").value).toBe("C:\\Media\\YouTube");
    expect(container.textContent).toContain("Download folder selected");
  });
  test("uses the download folder as the only vault location", async () => {
    await click(button("Settings"));
    await click(container.querySelector('button[aria-label="Advanced settings"]'));
    expect(container.querySelector('input[name="storage-mode"]')).toBeNull();
    expect(container.textContent).toContain("This folder is your vault");
    await click(button("Save preferences"));
    const saves = requests.filter(item => item.path === "/api/settings" && item.method === "PUT");
    expect(JSON.parse(saves.at(-1).body).storageMode).toBeUndefined();
  });
  test("applies live SSE job progress without repeated full-list polling", async () => {
    rows = [{
      ...job,
      id: "live-job",
      kind: "video",
      title: "Live video",
      status: "queued",
      mediaType: "video",
      progress: null,
      totalCount: 1,
      items: [{ index: 1, videoId: "abcdefghijk", title: "Live video", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 1000, speedBytesPerSec: 0, etaSeconds: 0 }],
    }];
    liveEvent = {
      type: "job-progress",
      job: {
        ...rows[0],
        status: "downloading",
        progress: 50,
        downloadedBytes: 500,
        totalBytes: 1000,
        speedBytesPerSec: 100,
        etaSeconds: 5,
        items: [{ ...rows[0].items[0], status: "downloading", progress: 50, downloadedBytes: 500, speedBytesPerSec: 100, etaSeconds: 5 }],
      },
    };
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(container.textContent).toContain("Downloading 50%");
    expect(requests.some(item => item.path === "/api/events")).toBe(true);
    expect(requests.filter(item => item.path === "/api/jobs" && !item.method)).toHaveLength(1);
  });

  test("applies compact SSE progress deltas without replacing files or polling the full queue", async () => {
    rows = [{
      ...job,
      id: "delta-job",
      kind: "video",
      title: "Delta video",
      status: "downloading",
      mediaType: "video",
      progress: 10,
      downloadedBytes: 100,
      totalBytes: 1000,
      speedBytesPerSec: 10,
      etaSeconds: 90,
      totalCount: 1,
      files: [{ id: "keep-file", name: "keep.mp4", size: 1000 }],
      items: [{ index: 1, videoId: "abcdefghijk", title: "Delta video", status: "downloading", progress: 10, downloadedBytes: 100, totalBytes: 1000, speedBytesPerSec: 10, etaSeconds: 90 }],
    }];
    liveEvent = {
      type: "job-progress",
      jobProgress: {
        jobId: "delta-job",
        status: "downloading",
        progress: 50,
        currentItem: "Delta video",
        downloadedBytes: 500,
        totalBytes: 1000,
        speedBytesPerSec: 100,
        etaSeconds: 5,
        activeItemCount: 1,
        item: { index: 1, status: "downloading", progress: 50, downloadedBytes: 500, totalBytes: 1000, speedBytesPerSec: 100, etaSeconds: 5 },
      },
    };
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(container.textContent).toContain("Downloading 50%");
    expect(requests.filter(item => item.path === "/api/jobs" && !item.method)).toHaveLength(1);
  });

  test("shows a downloaded track waiting for a conversion slot separately from active conversion", async () => {
    const audioItem = { index: 1, videoId: "abcdefghijk", title: "Waiting track", status: "processing", progress: 100, downloadedBytes: 1000, totalBytes: 1000, speedBytesPerSec: 0, etaSeconds: 0 };
    rows = [{
      ...job,
      id: "convert-job",
      kind: "video",
      title: "Convert video",
      status: "processing",
      mediaType: "audio",
      audioFormat: "mp3",
      audioBitrate: "192k",
      progress: 100,
      totalCount: 1,
      items: [{ ...audioItem, waitingToConvert: true }],
    }];
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(container.textContent).toContain("Waiting to convert");
    expect(container.textContent).toContain("Downloaded · waiting for a conversion slot");
    expect(container.textContent).not.toContain("Converting audio to MP3");
    rows = [{ ...rows[0], items: [audioItem] }];
    await remount();
    await connect();
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(container.textContent).toContain("Converting audio to MP3");
    expect(container.textContent).not.toContain("Waiting to convert");
  });

  test("renders persisted queue order and moves a queued job next", async () => {
    rows = [
      { ...job, id: "job-a", title: "First queued", status: "queued", queuePosition: 1, createdAt: "2026-01-01T00:00:00Z", items: [{ index: 1, playlistIndex: 2, videoId: "abcdefghijk", title: "Item 2", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 }, { index: 2, playlistIndex: 4, videoId: "lmnopqrstuv", title: "Item 4", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 }] },
      { ...job, id: "job-b", title: "Second queued", status: "queued", queuePosition: 2, createdAt: "2026-01-01T00:01:00Z", kind: "video", items: [{ index: 1, videoId: "abcdefghijk", title: "Video B", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 }] },
    ];
    await remount();
    await connect();
    expect(container.textContent).toContain("Queued work order");
    expect(container.querySelector('button[aria-label="Drag First queued"]')).toBeTruthy();
    expect(container.querySelector('button[aria-label="Drag Item 2"]')).toBeTruthy();
    expect(container.querySelector('button[aria-label="Drag Item 4"]')).toBeTruthy();
    const nextButtons = [...container.querySelectorAll("button")].filter(item => item.textContent.trim() === "Download next");
    expect(nextButtons).toHaveLength(2);
    expect(nextButtons[0].disabled).toBe(true);
    await click(nextButtons[1]);
    expect(requests.some(item => item.path === "/api/jobs/job-b/next" && item.method === "POST")).toBe(true);
    expect(container.textContent).toContain('"Second queued" will be the next queued job to start.');
  });

  test("retries only one failed playlist item and preserves successful siblings", async () => {
    rows = [{
      ...job,
      id: "partial-playlist",
      title: "Partial playlist",
      status: "partial",
      completedCount: 1,
      totalCount: 2,
      error: "1 entry failed",
      files: [{ id: "file-1", name: "000001-abcdefghijk.mp4", size: 1024 }],
      items: [
        { index: 1, playlistIndex: 1, videoId: "abcdefghijk", title: "Completed sibling", status: "completed", progress: 100, downloadedBytes: 1024, totalBytes: 1024, speedBytesPerSec: 0, etaSeconds: 0, fileId: "file-1" },
        { index: 2, playlistIndex: 2, videoId: "lmnopqrstuv", title: "Failed sibling", status: "failed", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0, error: "Download interrupted" },
      ],
      failures: [{ index: 2, error: "Download interrupted" }],
    }];
    await remount();
    await connect();
    const retryButton = container.querySelector('button[aria-label="Retry item Failed sibling"]');
    expect(retryButton).toBeTruthy();
    expect(container.querySelector('button[aria-label="Retry item Completed sibling"]')).toBeFalsy();
    await click(retryButton);
    const retryRequest = requests.find(item => item.path === "/api/jobs/partial-playlist/retry-item" && item.method === "POST");
    expect(JSON.parse(retryRequest.body)).toEqual({ index: 2 });
    expect(container.textContent).toContain('Retrying only "Failed sibling"');
    expect(container.querySelector('button[aria-label="Retry item Failed sibling"]')).toBeFalsy();
    expect(rows[0].items[0].fileId).toBe("file-1");
  });

  test("retries every failed playlist item in one request", async () => {
    rows = [{
      ...job, id: "retry-all", status: "partial", kind: "playlist", title: "Retry all playlist",
      items: [
        { index: 1, playlistIndex: 1, videoId: "abcdefghijk", title: "Failed one", status: "failed", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 },
        { index: 2, playlistIndex: 2, videoId: "lmnopqrstuv", title: "Failed two", status: "cancelled", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 },
      ],
    }];
    await remount();
    await connect();
    await click(container.querySelector('button[aria-label="Retry all failed items in Retry all playlist"]'));
    const request = requests.find(item => item.path === "/api/jobs/retry-all/retry-failed");
    expect(request?.method).toBe("POST");
    expect(rows[0].items.every(item => item.retryRequested)).toBe(true);
  });

  test("edits a queued job's quality and category", async () => {
    rows = [{ ...job, id: "queued-edit", status: "queued", title: "Editable job", category: "General", kind: "video", mediaType: "video", items: [{ index: 1, videoId: "abcdefghijk", title: "Editable video", status: "queued", progress: null, downloadedBytes: 0, totalBytes: 0, speedBytesPerSec: 0, etaSeconds: 0 }] }];
    await remount();
    await connect();
    await click(container.querySelector('button[aria-label="Edit queued settings for Editable job"]'));
    await setSelect(container.querySelector('select[aria-label="Quality for Editable job"]'), "720");
    await setSelect(container.querySelector('select[aria-label="Category for Editable job"]'), "Music");
    await click(button("Save queue settings"));
    const request = requests.find(item => item.path === "/api/jobs/queued-edit/configuration");
    expect(JSON.parse(request.body)).toEqual({ quality: "720", videoStrategy: "best", category: "Music" });
  });

  test("bulk pause uses one job-ID request", async () => {
    rows = [{ ...job, id: "bulk-pause", status: "downloading", title: "Bulk pause", kind: "video", items: [{ index: 1, videoId: "abcdefghijk", title: "Bulk pause", status: "downloading", progress: 20, downloadedBytes: 10, totalBytes: 50, speedBytesPerSec: 0, etaSeconds: 0 }] }];
    await remount();
    await connect();
    await click(container.querySelector('input[aria-label="Select Bulk pause"]'));
    await click(container.querySelector('button[aria-label="Pause selected jobs"]'));
    const request = requests.find(item => item.path === "/api/jobs/bulk");
    expect(JSON.parse(request.body)).toEqual({ action: "pause", jobIds: ["bulk-pause"] });
    expect(rows[0].status).toBe("paused");
  });

  test("resumes more than 100 jobs in bounded batches", async () => {
    rows = Array.from({ length: 101 }, (_, index) => ({ ...job, id: `bulk-${index}`, title: `Paused ${index}`, kind: "video", mediaType: "video", status: "paused" }));
    await remount();
    await click(button("Resume all"));
    const batches = requests.filter(item => item.path === "/api/jobs/bulk").map(item => JSON.parse(item.body));
    expect(batches.map(batch => batch.jobIds.length)).toEqual([100, 1]);
    expect(new Set(batches.flatMap(batch => batch.jobIds)).size).toBe(101);
    expect(rows.every(item => item.status === "queued")).toBe(true);
  });

  test("retains failed selections after partial and all-failed bulk deletion", async () => {
    rows = ["removed", "retained"].map(id => ({ ...job, id, title: id, kind: "video", mediaType: "video", status: "failed" }));
    rejectedBulkIDs.add("retained");
    await remount();
    await click(container.querySelector('input[aria-label="Select removed"]'));
    await click(container.querySelector('input[aria-label="Select retained"]'));
    await click(container.querySelector('button[aria-label="Delete selected jobs"]'));
    expect(rows.map(item => item.id)).toEqual(["retained"]);
    expect(container.querySelector('input[aria-label="Select retained"]').checked).toBe(true);
    await click(container.querySelector('button[aria-label="Delete selected jobs"]'));
    expect(container.querySelector('input[aria-label="Select retained"]').checked).toBe(true);
    const batches = requests.filter(item => item.path === "/api/jobs/bulk").map(item => JSON.parse(item.body));
    expect(batches[1].jobIds).toEqual(["retained"]);
    expect(container.textContent).toContain("could not be removed");
  });

  test("submits a new job with the add-as-paused choice", async () => {
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk");
    await click(button("View options"));
    await click(container.querySelector('input[aria-label="Confirm download rights"]'));
    await click(container.querySelector('input[aria-label="Add as paused"]'));
    await click(button("Add 2 to queue"));
    const request = requests.find(item => item.path === "/api/jobs" && item.method === "POST");
    expect(JSON.parse(request.body).startPaused).toBe(true);
  });

  test("does not regress newer SSE lifecycle state with stale action acknowledgements", () => {
    const active = { ...job, status: "downloading" };
    const paused = { ...active, status: "paused", error: "Paused." };
    const cancelled = { ...active, status: "cancelled", error: "Cancelled." };
    const resumed = { ...active, status: "downloading", error: "" };

    expect(mergeJobActionResult(paused, { ...active, error: "Pausing..." }, "pause")).toEqual(paused);
    expect(mergeJobActionResult(cancelled, { ...active, error: "Cancelling..." }, "cancel")).toEqual(cancelled);
    expect(mergeJobActionResult(resumed, { ...active, status: "queued" }, "resume")).toEqual(resumed);
    expect(mergeJobActionResult(active, paused, "pause")).toEqual(paused);
  });

  test("pauses a running job through the backend", async () => {
    rows = [{ ...job, status: "downloading" }];
    await remount();
    await connect();
    await click(button("Pause batch"));
    expect(requests.some(item => item.path.endsWith("/pause") && item.method === "POST")).toBe(true);
  });
  test("filters the Vault by category and channel and persists layout preference", async () => {
    rows = [
      { ...job, id: "music-job", status: "completed", title: "Road Trip", category: "Music", mediaType: "audio", audioFormat: "m4a", completedCount: 1, totalCount: 1, files: [
        { id: "music-file", name: "001-song.m4a", title: "Song", author: "Channel A", category: "Music", size: 1024, managedAvailable: true, publishedAvailable: true, outputRelativePath: "Channel A/Song.m4a" },
      ] },
      { ...job, id: "coding-job", status: "completed", title: "Go Tutorial", category: "Coding", mediaType: "video", completedCount: 1, totalCount: 1, files: [
        { id: "coding-file", name: "001-code.mp4", title: "Pointers", author: "Channel B", category: "Coding", size: 2048, managedAvailable: true, publishedAvailable: false },
      ] },
    ];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.textContent).toContain("2 of 2 matching media loaded");
    expect(container.textContent).not.toContain("App storage");
    expect(container.textContent).toContain("Vault size");

    await setSelect(container.querySelector('select[aria-label="Filter vault by category"]'), "Music");
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(1);
    expect(container.textContent).toContain("Road Trip");

    await setSelect(container.querySelector('select[aria-label="Filter vault by channel"]'), "Channel A");
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(1);

    await click(button("List"));
    expect(window.localStorage.getItem("yt-dl-go:library-layout")).toBe("list");
    await remount();
    await click(button("Vault"));
    expect(button("List").getAttribute("aria-pressed")).toBe("true");
    window.localStorage.removeItem("yt-dl-go:library-layout");
  });


  test("creates, renames and deletes a collection without deleting any media files", async () => {
    rows = [{ ...job, id: "collection-job", title: "Playlist", status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "clip-a", name: "a.mp4", title: "Clip A", size: 1024, publishedAvailable: true },
      { id: "clip-b", name: "b.mp4", title: "Clip B", size: 2048, publishedAvailable: true },
    ] }];
    testWindow.localStorage.removeItem("yt-dl-go:library-collections-v2");
    await remount();
    await connect();
    await click(button("Vault"));
    await click(container.querySelector('button[aria-label="New collection"]'));
    await setInput(container.querySelector('input[aria-label="Collection name"]'), "Travel");
    await click(button("Create collection"));
    expect(JSON.parse(testWindow.localStorage.getItem("yt-dl-go:library-collections-v2"))[0].name).toBe("Travel");

    await click(button("All media"));
    await click(container.querySelector('[role="button"][aria-label="Select Clip B"]'));
    const checkbox = container.querySelector('input[aria-label="Add Clip B to Travel"]');
    expect(checkbox).toBeTruthy();
    await click(checkbox);
    expect(JSON.parse(testWindow.localStorage.getItem("yt-dl-go:library-collections-v2"))[0].itemKeys).toEqual(["collection-job:clip-b"]);

    await click(container.querySelector('button[title="Travel"]'));
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(1);
    expect(container.textContent).toContain("Clip B");

    await click(container.querySelector('button[aria-label="Rename collection Travel"]'));
    await setInput(container.querySelector('input[aria-label="Rename collection"]'), "Sailing");
    await click(button("Save collection name"));
    expect(container.querySelector('button[title="Sailing"]')).toBeTruthy();

    const originalConfirm = testWindow.confirm;
    testWindow.confirm = () => true;
    try {
      await click(container.querySelector('button[aria-label="Delete collection Sailing"]'));
    } finally {
      testWindow.confirm = originalConfirm;
    }
    expect(JSON.parse(testWindow.localStorage.getItem("yt-dl-go:library-collections-v2"))).toEqual([]);
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
    testWindow.localStorage.removeItem("yt-dl-go:library-collections-v2");
  });

  test("hydrates favorites and collections from the backend across remounts", async () => {
    organizationResponse = {
      revision: 5,
      favorites: ["library-job:source-file"],
      collections: [{ id: "saved-collection", name: "Saved", itemKeys: ["library-job:source-file"] }],
    };
    rows = [{ ...job, id: "library-job", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "source-file", name: "track.m4a", title: "Saved track", size: 1024, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.querySelector('button[title="Saved"]')).toBeTruthy();
    expect(container.querySelector('button[aria-label="Remove favorite: Saved track"]')).toBeTruthy();
    await click(container.querySelector('button[aria-label="Remove favorite: Saved track"]'));
    expect(organizationResponse.revision).toBe(6);
    expect(organizationResponse.favorites).toEqual([]);
    await remount();
    await click(button("Vault"));
    expect(container.querySelector('button[title="Saved"]')).toBeTruthy();
    expect(container.querySelector('button[aria-label="Add favorite: Saved track"]')).toBeTruthy();
    expect(requests.some(item => item.path === "/api/library/organization")).toBe(true);
  });

  test("browses loaded playlist media separately from standalone videos", async () => {
    rows = [
      { ...job, id: "playlist-job", kind: "playlist", title: "Trip playlist", status: "completed", mediaType: "video", completedCount: 1, totalCount: 1, files: [
        { id: "trip-clip", name: "trip.mp4", title: "Trip clip", size: 1024, publishedAvailable: true },
      ] },
      { ...job, id: "standalone-job", kind: "video", title: "Standalone", status: "completed", mediaType: "video", completedCount: 1, totalCount: 1, files: [
        { id: "single-clip", name: "single.mp4", title: "Single clip", size: 1024, publishedAvailable: true },
      ] },
    ];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(2);
    await click(button("Playlists"));
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(1);
    expect(container.textContent).toContain("Trip clip");
  });

  test("renders media files individually and persists favorites", async () => {
    rows = [{ ...job, id: "playlist-library", kind: "playlist", status: "completed", title: "Weekend playlist", completedCount: 2, totalCount: 2, files: [
      { id: "first-clip", name: "first.mp4", title: "First clip", size: 1024, mediaType: "video", publishedAvailable: true, outputRelativePath: "Channel A/first.mp4" },
      { id: "second-clip", name: "second.mp4", title: "Second clip", size: 2048, mediaType: "video", publishedAvailable: true, outputRelativePath: "Channel A/second.mp4" },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.querySelectorAll('section[aria-labelledby="library-heading"] article')).toHaveLength(2);
    expect(container.textContent).toContain("First clip");
    expect(container.textContent).toContain("Second clip");
    const favorite = container.querySelector('button[aria-label="Add favorite: Second clip"]');
    expect(favorite).toBeTruthy();
    await click(favorite);
    expect(JSON.parse(window.localStorage.getItem("yt-dl-go:library-favorites-v2"))).toContain("playlist-library:second-clip");
    const card = container.querySelector('[role="button"][aria-label="Select Second clip"]');
    await click(card);
    expect(container.querySelector('[aria-label="Selected media details"]').textContent).toContain("Second clip");
    window.localStorage.removeItem("yt-dl-go:library-favorites-v2");
  });

  test("selects loaded media with shift and control clicks, then applies one persisted bulk organization update", async () => {
    const files = ["Alpha", "Beta", "Gamma"].map((name, index) => ({
      id: "file-" + index, name: name + ".mp4", title: name, size: 1024,
      mediaType: "video", outputRelativePath: "Videos/" + name + ".mp4", publishedAvailable: true,
    }));
    rows = [{ ...job, id: "bulk-media-job", status: "completed", completedCount: 3, totalCount: 3, files }];
    organizationResponse = { revision: 1, favorites: [], collections: [{ id: "c_media", name: "Watch Later", itemKeys: [] }] };
    await remount();
    await connect();
    await click(button("Vault"));
    const card = name => container.querySelector('[role="button"][aria-label="Select ' + name + '"]');
    await click(card("Alpha"));
    await act(async () => card("Gamma").dispatchEvent(new testWindow.MouseEvent("click", { bubbles: true, shiftKey: true })));
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("3 loaded media items selected");
    await act(async () => card("Beta").dispatchEvent(new testWindow.MouseEvent("click", { bubbles: true, ctrlKey: true })));
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("2 loaded media items selected");
    await click(button("Select all loaded"));
    await click(button("Favorite selected"));
    expect([...organizationResponse.favorites].sort()).toEqual(["bulk-media-job:file-0", "bulk-media-job:file-1", "bulk-media-job:file-2"]);
    await setSelect(container.querySelector('select[aria-label="Bulk collection"]'), "c_media");
    await click(button("Add to collection"));
    expect([...organizationResponse.collections[0].itemKeys].sort()).toEqual([...organizationResponse.favorites].sort());
    await click(button("Remove favorites"));
    expect(organizationResponse.favorites).toEqual([]);
    await click(button("Remove from collection"));
    expect(organizationResponse.collections[0].itemKeys).toEqual([]);
    await click(button("Clear selection"));
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]')).toBeNull();
    expect(requests.filter(item => item.path === "/api/library/organization" && item.method === "PUT")).toHaveLength(4);
  });

  test("Ctrl/Cmd+A and Escape select and clear loaded media without hijacking search input", async () => {
    rows = [{ ...job, id: "keyboard-media", status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "a", name: "a.mp4", title: "Alpha", size: 100, publishedAvailable: true },
      { id: "b", name: "b.mp4", title: "Beta", size: 100, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    const first = container.querySelector('[role="button"][aria-label="Select Alpha"]');
    await act(async () => {
      first.focus();
      testWindow.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "a", ctrlKey: true, bubbles: true, cancelable: true }));
    });
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("2 loaded media items selected");
    await act(async () => {
      testWindow.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
    });
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]')).toBeNull();
    const search = container.querySelector('input[aria-label="Search vault"]');
    await act(async () => {
      search.focus();
      testWindow.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "a", ctrlKey: true, bubbles: true, cancelable: true }));
    });
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]')).toBeNull();
  });

  test("bulk forgetting asks once, never deletes disk files, and leaves failed items selected", async () => {
    rows = [{ ...job, id: "bulk-forget-job", status: "completed", completedCount: 3, totalCount: 3, files: [
      { id: "one", name: "One.mp4", title: "One", size: 100, publishedAvailable: true },
      { id: "two", name: "Two.mp4", title: "Two", size: 100, publishedAvailable: true },
      { id: "three", name: "Three.mp4", title: "Three", size: 100, publishedAvailable: true },
    ] }];
    rejectedLibraryFileKeys.add("bulk-forget-job:two");
    await remount();
    await connect();
    await click(button("Vault"));
    await click(button("Select all loaded"));
    const prompts = [];
    const originalConfirm = testWindow.confirm;
    try {
      testWindow.confirm = message => { prompts.push(message); return false; };
      await click(button("Forget selected (keep files)"));
      expect(prompts).toHaveLength(1);
      expect(prompts[0]).toContain("Downloaded files and job history remain on disk");
      expect(requests.some(item => item.method === "DELETE")).toBe(false);
      testWindow.confirm = () => true;
      await click(button("Forget selected (keep files)"));
      const deleted = requests.filter(item => item.method === "DELETE");
      expect(deleted).toHaveLength(3);
      expect(deleted.every(item => item.path.includes("/library-items/"))).toBe(true);
      expect(deleted.some(item => item.path.endsWith("/all") || item.path.includes("/library-files/"))).toBe(false);
      expect(container.textContent).toContain("Removed 2 selected Vault entries");
      expect(container.textContent).toContain("1 could not be removed");
      expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("1 loaded media item selected");
    } finally {
      testWindow.confirm = originalConfirm;
    }
  });

  test("paginates more than 100 files from one playlist without dropping repeated source IDs", async () => {
    const files = Array.from({ length: 102 }, (_, i) => ({
      id: "media-" + String(i).padStart(3, "0"), name: "media-" + String(i).padStart(3, "0") + ".mp4",
      title: "Media " + String(i).padStart(3, "0"), size: 100 + i, publishedAvailable: true,
    }));
    rows = [{ ...job, id: "one-large-playlist", status: "completed", completedCount: 102, totalCount: 102, files }];
    await remount();
    await connect();
    await click(button("Vault"));
    const cards = () => container.querySelectorAll('[data-media-card]');
    expect(cards()).toHaveLength(50);
    expect(container.textContent).toContain("50 of 102 matching media loaded");
    await click(button("Load more"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(cards()).toHaveLength(100);
    await click(button("Load more"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
    expect(cards()).toHaveLength(102);
    expect(button("Load more")).toBeUndefined();
    expect(new Set([...cards()].map(card => card.getAttribute("aria-label"))).size).toBe(102);
    await setSelect(container.querySelector('select[aria-label="Sort vault"]'), "title");
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 320)); });
    expect(cards()).toHaveLength(50);
    expect(cards()[0].getAttribute("aria-label")).toBe("Select Media 000");
    expect(container.textContent).toContain("50 of 102 matching media loaded");
    expect(requests.some(req => req.path === "/api/library/files" && req.url.includes("sort=title"))).toBe(true);
  });

  test("refreshes finalized active files without losing loaded pages or the selected sort", async () => {
    keepEventsOpen = true;
    rows = [{ ...job, id: "live-playlist", status: "downloading", files: Array.from({ length: 102 }, (_, i) => ({
      id: "live-" + i, name: `track-${String(i).padStart(3, "0")}.mp4`, title: `Track ${String(i).padStart(3, "0")}`,
      size: 1024, publishedAvailable: true,
    })) }];
    await remount();
    await connect();
    await click(button("Vault"));
    await setSelect(container.querySelector('select[aria-label="Sort vault"]'), "title");
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 320)); });
    await click(button("Load more"));
    await click(button("Load more"));
    expect(container.querySelectorAll('[data-media-card]')).toHaveLength(102);
    rows[0] = { ...rows[0], files: [...rows[0].files, { id: "new-live", name: "new.mp4", title: "Track 103", size: 2048, publishedAvailable: true }] };
    await act(async () => {
      emitLiveEvent({ type: "job-file-finalized", job: rows[0] });
      await new Promise(resolve => setTimeout(resolve, 30));
    });
    const cards = [...container.querySelectorAll('[data-media-card]')];
    expect(cards).toHaveLength(103);
    expect(new Set(cards.map(card => card.getAttribute("aria-label"))).size).toBe(103);
    expect(cards.at(-1).getAttribute("aria-label")).toBe("Select Track 103");
    expect(container.querySelector('select[aria-label="Sort vault"]').value).toBe("title");
    expect(button("Load more")).toBeUndefined();
  });

  test("keeps active finalized files playable while disabling stopped-job mutations and mixed bulk forget", async () => {
    const file = { id: "active-file", name: "active.mp4", title: "Active file", size: 1024, publishedAvailable: true, outputRelativePath: "active.mp4" };
    rows = [
      { ...job, id: "active-job", status: "processing", files: [file] },
      { ...job, id: "stopped-job", status: "completed", files: [{ ...file, id: "stopped-file", title: "Stopped file" }] },
    ];
    await remount();
    await connect();
    await click(button("Vault"));
    await click(container.querySelector('[data-media-card][aria-label="Select Active file"]'));
    for (const label of ["Preview", "Reveal", "Copy path", "Open folder"]) expect(button(label).disabled).toBe(false);
    for (const label of ["Forget item", "Delete selected file", "Delete entire download"]) expect(button(label).disabled).toBe(true);
    await click(container.querySelector('button[aria-label="Select all visible media"]'));
    expect(button("Forget selected (keep files)").disabled).toBe(true);
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
  });

  test("favorite browse loads only matching files from across server pages", async () => {
    const files = Array.from({ length: 60 }, (_, i) => ({
      id: "favorite-file-" + String(i).padStart(3, "0"), name: "f" + i + ".mp4",
      title: "Clip " + i, size: 1024, publishedAvailable: true,
    }));
    rows = [{ ...job, id: "favorites-deep", status: "completed", completedCount: 60, totalCount: 60, files }];
    organizationResponse = {
      revision: 4, favorites: ["favorites-deep:favorite-file-000", "favorites-deep:favorite-file-059"], collections: [],
    };
    await remount();
    await connect();
    await click(button("Vault"));
    await click(button("Favorites"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 320)); });
    const cards = container.querySelectorAll('[data-media-card]');
    expect(cards).toHaveLength(2);
    expect([...cards].map(card => card.getAttribute("aria-label")).sort()).toEqual(["Select Clip 0", "Select Clip 59"]);
    expect(requests.some(req => req.path === "/api/library/files" && req.url.includes("favorites=1"))).toBe(true);
  });

  test("prefers authenticated local thumbnails and retains remote artwork as fallback metadata", async () => {
    rows = [{ ...job, status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "file-thumb", name: "001-test.mp4", size: 1024, thumbnailUrl: "https://i.ytimg.com/vi/fixture/hqdefault.jpg", thumbnailLocalAvailable: true, thumbnailMimeType: "image/jpeg", managedAvailable: true, publishedAvailable: false },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
    expect(requests.some(item => item.path.endsWith("/thumbnail") && item.url.includes("fileId=file-thumb"))).toBe(true);
    expect(container.querySelector('img[data-local-thumbnail="preferred"]')).toBeTruthy();
  });

  test("defers local thumbnail API downloads until the card enters the viewport margin", async () => {
    const previousObserver = globalThis.IntersectionObserver;
    const observers = [];
    globalThis.IntersectionObserver = class {
      constructor(callback, options) {
        this.callback = callback;
        this.options = options;
        observers.push(this);
      }
      observe(target) { this.target = target; }
      disconnect() { this.disconnected = true; }
    };
    rows = [{ ...job, id: "lazy-thumbnails", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "lazy-file", name: "lazy.mp4", size: 1024, thumbnailUrl: "https://example.invalid/lazy.jpg",
        thumbnailLocalAvailable: true, managedAvailable: true, publishedAvailable: true },
    ] }];
    try {
      await remount();
      await connect();
      await click(button("Vault"));
      expect(observers).toHaveLength(1);
      expect(observers[0].options.rootMargin).toBe("400px 0px");
      expect(requests.filter(item => item.path.endsWith("/thumbnail"))).toHaveLength(0);
      await act(async () => {
        observers[0].callback([{ isIntersecting: true }]);
        await new Promise(resolve => setTimeout(resolve, 0));
      });
      expect(requests.filter(item => item.path.endsWith("/thumbnail"))).toHaveLength(1);
    } finally {
      if (previousObserver === undefined) delete globalThis.IntersectionObserver;
      else globalThis.IntersectionObserver = previousObserver;
    }
  });

  test("waits for native confirmation before forgetting history", async () => {
    rows = [{ ...job, kind: "video", status: "failed" }];
    await remount();
    await connect();
    let resolveConfirmation;
    const prompts = [];
    testWindow.confirm = () => { throw new Error("WebView dialog used"); };
    testWindow.go = { main: { DesktopApp: { Confirm: (title, message) => {
      prompts.push([title, message]);
      return new Promise(resolve => { resolveConfirmation = resolve; });
    } } } };
    await click(button("Forget history"));
    await click(button("Forget history"));
    expect(prompts).toHaveLength(1);
    expect(prompts[0][0]).toBe("YouTube Vault");
    expect(prompts[0][1]).toContain("Vault items and media files will remain available");
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
    await act(async () => { resolveConfirmation(false); });
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
    await click(button("Forget history"));
    await act(async () => { resolveConfirmation(true); });
    expect(requests.some(item => item.path.endsWith("/history") && item.method === "DELETE")).toBe(true);
  });

  test("shows a native confirmation failure without performing the action", async () => {
    rows = [{ ...job, kind: "video", status: "failed" }];
    await remount();
    await connect();
    testWindow.go = { main: { DesktopApp: { Confirm: async () => { throw new Error("Native dialog unavailable"); } } } };
    await click(button("Forget history"));
    expect(requests.some(item => item.method === "DELETE")).toBe(false);
    expect(container.textContent).toContain("Native dialog unavailable");
  });

  test("offers scoped selected-file and whole-download actions", async () => {
    rows = [{ ...job, status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "file-1", name: "001-test.mp4", size: 1024, outputRelativePath: "Fixture channel/test.mp4", managedAvailable: false, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(button("Remove")).toBeUndefined();
    expect(button("Remove file")).toBeUndefined();
    expect(button("Folder")).toBeUndefined();
    expect(button("Save")).toBeUndefined();
    expect(button("Copy path")).toBeTruthy();
    expect(button("Preview")).toBeTruthy();
    expect([...container.querySelectorAll("button")].filter(item => item.textContent.trim() === "Delete entire download")).toHaveLength(1);
    expect(button("Delete app copy")).toBeUndefined();
    expect(button("Delete output copy")).toBeUndefined();
    expect(button("Delete entire download")).toBeTruthy();
    expect(button("Delete selected file")).toBeTruthy();
    await click(button("Reveal"));
    const filesystemRequest = requests.find(item => item.path.endsWith("/filesystem") && item.method === "POST");
    expect(JSON.parse(filesystemRequest.body)).toEqual({ fileId: "file-1", action: "reveal" });
    const originalConfirm = testWindow.confirm;
    testWindow.confirm = () => true;
    try {
      await click(button("Delete entire download"));
      expect(requests.some(item => item.path.endsWith("/all") && item.method === "DELETE")).toBe(true);
      expect(container.textContent).toContain("Files and Vault history deleted");
    } finally { testWindow.confirm = originalConfirm; }
  });

  test("confirms and deletes only the selected file without deleting its playlist siblings", async () => {
    rows = [{ ...job, id: "playlist-safe-delete", kind: "playlist", status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "first-file", name: "first.mp4", title: "First video", size: 1024, mediaType: "video", outputRelativePath: "Videos/first.mp4", managedAvailable: false, publishedAvailable: true },
      { id: "second-file", name: "second.mp4", title: "Second video", size: 2048, mediaType: "video", outputRelativePath: "Videos/second.mp4", managedAvailable: false, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    await click(container.querySelector('[role="button"][aria-label="Select First video"]'));
    const originalConfirm = testWindow.confirm;
    const prompts = [];
    try {
      testWindow.confirm = message => { prompts.push(message); return false; };
      await click(button("Delete selected file"));
      expect(prompts).toHaveLength(1);
      expect(prompts[0]).toContain('ONLY "First video"');
      expect(prompts[0]).toContain("Other files");
      expect(requests.some(item => item.method === "DELETE")).toBe(false);
      testWindow.confirm = () => true;
      await click(button("Delete selected file"));
      const deletes = requests.filter(item => item.method === "DELETE");
      expect(deletes).toHaveLength(1);
      expect(deletes[0].path).toBe("/api/jobs/playlist-safe-delete/library-files/first-file");
      expect(container.textContent).toContain("Other media in this download");
      expect(requests.some(item => item.path.endsWith("/all") && item.method === "DELETE")).toBe(false);
    } finally { testWindow.confirm = originalConfirm; }
  });

  test("previews download-folder media through an inline scoped ticket without autoplay", async () => {
    rows = [{ ...job, status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "preview-file", name: "001-preview.mp4", title: "Preview clip", size: 1024, mimeType: "video/mp4", managedAvailable: false, publishedAvailable: true,
        chapters: [{ startMs: 0, endMs: 75000, title: "Opening" }, { startMs: 75000, endMs: 120000, title: "Second chapter" }] },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    const previewButton = button("Preview");
    previewButton.focus();
    await click(previewButton);
    const ticketRequest = requests.find(item => item.path.endsWith("/ticket") && item.method === "POST");
    expect(JSON.parse(ticketRequest.body)).toEqual({ fileId: "preview-file", inline: true });
    const dialog = container.querySelector('[role="dialog"]');
    expect(dialog).toBeTruthy();
    expect(document.activeElement.getAttribute("aria-label")).toBe("Close media preview");
    expect(document.body.style.overflow).toBe("hidden");
    expect(dialog.textContent).toContain("Preview clip");
    const video = dialog.querySelector("video");
    expect(video).toBeTruthy();
    expect(video.autoplay).toBe(false);
    expect(video.getAttribute("src")).toBe("http://127.0.0.1:8080/api/downloads/test-ticket");
    expect(dialog.textContent).toContain("Opening");
    const secondChapter = [...dialog.querySelectorAll("button")].find(item => item.textContent.includes("Second chapter"));
    await click(secondChapter);
    expect(video.currentTime).toBe(75);
    await click(button("Close"));
    expect(container.querySelector('[role="dialog"]')).toBeFalsy();
    expect(document.activeElement).toBe(previewButton);
    expect(document.body.style.overflow).toBe("");
    await click(previewButton);
    await act(async () => { document.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "Escape", bubbles: true })); });
    expect(container.querySelector('[role="dialog"]')).toBeFalsy();
    expect(document.activeElement).toBe(previewButton);
  });

  test("streams server-decoded WAV preview directly, supports seeking, and aborts on close", async () => {
    rows = [{ ...job, mediaType: "audio", status: "completed", files: [{ id: "mp3-file", name: "song.mp3", title: "Song", size: 22, mimeType: "audio/mpeg", publishedAvailable: true, managedAvailable: false, chapters: [{ title: "Verse", startMs: 30000, endMs: 60000 }] }] }];
    await remount();
    await click(button("Vault"));
    await click(button("Preview"));
    const audio = container.querySelector('[role="dialog"] audio');
    expect(audio).toBeTruthy();
    expect(audio.src).toBe("http://127.0.0.1:8080/api/downloads/test-ticket");
    expect(audio.autoplay).toBe(false);
    expect(container.textContent).toContain("Preparing audio preview");
    expect(requests.some(item => item.path === "/api/downloads/test-ticket")).toBe(false);
    let paused = false;
    let loaded = false;
    let removedSrc = false;
    const pause = audio.pause.bind(audio);
    const load = audio.load.bind(audio);
    const removeAttribute = audio.removeAttribute.bind(audio);
    audio.pause = () => { paused = true; pause(); };
    audio.load = () => { loaded = true; load(); };
    audio.removeAttribute = name => { if (name === "src") removedSrc = true; return removeAttribute(name); };
    await act(async () => { audio.dispatchEvent(new testWindow.Event("loadedmetadata")); });
    expect(container.textContent).not.toContain("Preparing audio preview");
    await click([...container.querySelectorAll("button")].find(item => item.textContent.includes("Verse")));
    expect(audio.currentTime).toBe(30);
    await click(button("Close"));
    expect(paused).toBe(true);
    expect(removedSrc).toBe(true);
    expect(loaded).toBe(true);
  });

  test("cancels a pending MP3 preview transfer when closed", async () => {
    rows = [{ ...job, mediaType: "audio", status: "completed", files: [{ id: "mp3-file", name: "song.mp3", size: 22, mimeType: "audio/mpeg", publishedAvailable: true, managedAvailable: false }] }];
    await remount();
    await click(button("Vault"));
    await click(button("Preview"));
    expect(container.textContent).toContain("Preparing audio preview");
    const audio = container.querySelector('[role="dialog"] audio');
    let loaded = false;
    audio.load = () => { loaded = true; };
    await click(button("Close"));
    expect(loaded).toBe(true);
    expect(container.querySelector('[role="dialog"]')).toBeNull();
  });

  test("offers a retry after an MP3 preview transfer fails", async () => {
    rows = [{ ...job, mediaType: "audio", status: "completed", files: [{ id: "mp3-file", name: "song.mp3", size: 9, mimeType: "audio/mpeg", publishedAvailable: true, managedAvailable: false }] }];
    await remount();
    await click(button("Vault"));
    await click(button("Preview"));
    const first = container.querySelector('[role="dialog"] audio');
    await act(async () => { first.dispatchEvent(new testWindow.Event("error")); });
    expect(container.textContent).toContain("Audio preview could not be loaded");
    await click(button("Retry audio preview"));
    const retried = container.querySelector('[role="dialog"] audio');
    expect(retried).toBeTruthy();
    expect(retried).not.toBe(first);
    expect(retried.src).toBe("http://127.0.0.1:8080/api/downloads/test-ticket");
    await click(button("Close"));
  });

  test("does not offer extra saves for a playlist already on disk", async () => {
    rows = [{ ...job, status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "file-1", name: "001-test.mp4", size: 1024, publishedAvailable: true },
      { id: "file-2", name: "002-test.mp4", size: 2048, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(button("Save all as ZIP")).toBeUndefined();
    expect(button("Save")).toBeUndefined();
    expect(button("Remove file")).toBeUndefined();
    expect([...container.querySelectorAll("button")].filter(item => item.textContent.trim() === "Delete entire download")).toHaveLength(1);
  });
  test("invalid link inspection preserves existing drafts and batch failures keep successful results", async () => {
    await remount();
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk");
    await click(button("View options"));
    expect(container.textContent).toContain("Test playlist");
    await setInput(container.querySelector("#video-url"), "not-a-youtube-link");
    await click(button("View options"));
    expect(container.textContent).toContain("Enter a complete YouTube link");
    expect(container.textContent).toContain("Test playlist");
    expect(container.textContent).toContain("Add 2 to queue");

    const mockedFetch = globalThis.fetch;
    globalThis.fetch = async (url, init = {}) => {
      if (new URL(url).pathname === "/api/inspect") {
        const body = JSON.parse(init.body);
        if (body.url.includes("lmnopqrstuv")) return Response.json({ error: "Video unavailable" }, { status: 422 });
      }
      return mockedFetch(url, init);
    };
    try {
      await click(button("Multiple links"));
      await setTextarea(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk\nhttps://www.youtube.com/watch?v=lmnopqrstuv");
      await click(button("View options"));
      expect(container.textContent).toContain("1 link could not be inspected");
      expect(container.textContent).toContain("Video unavailable");
      expect(container.textContent).toContain("lmnopqrstuv");
      expect(container.textContent).toContain("1 successful result is ready");
      expect(container.textContent).toContain("Test playlist");
    } finally { globalThis.fetch = mockedFetch; }
  });

  test("switching link entry modes preserves inspected drafts", async () => {
    await remount();
    await connect();
    await setInput(container.querySelector("#video-url"), "https://www.youtube.com/watch?v=abcdefghijk");
    await click(button("View options"));
    expect(container.textContent).toContain("Test playlist");
    await click(button("Multiple links"));
    expect(container.textContent).toContain("Test playlist");
    expect(container.textContent).toContain("Add 2 to queue");
    await click(button("Single link"));
    expect(container.textContent).toContain("Test playlist");
    expect(container.textContent).toContain("Add 2 to queue");
  });

  test("disables Vault organization controls after a write failure and surfaces collection confirmation errors", async () => {
    rows = [{ ...job, id: "org-job", status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "clip-a", name: "a.mp4", title: "Clip A", size: 1024, publishedAvailable: true },
      { id: "clip-b", name: "b.mp4", title: "Clip B", size: 2048, publishedAvailable: true },
    ] }];
    organizationResponse = { revision: 1, favorites: [], collections: [{ id: "c_a", name: "Travel", itemKeys: [] }] };
    await remount();
    await connect();
    await click(button("Vault"));
    const favorite = container.querySelector('button[aria-label="Add favorite: Clip A"]');
    expect(favorite.disabled).toBe(false);
    organizationResponse.revision = 99;
    await click(favorite);
    await act(async () => new Promise(resolve => setTimeout(resolve, 0)));
    expect(container.textContent).toContain("Could not load or save your media organization");
    const favoriteAfter = container.querySelector('button[aria-label^="Remove favorite"]') ?? container.querySelector('button[aria-label^="Add favorite"]');
    expect(favoriteAfter.disabled).toBe(true);
    expect(container.querySelector('button[aria-label="New collection"]').disabled).toBe(true);
    expect(container.querySelector('button[aria-label="Rename collection Travel"]').disabled).toBe(true);
    expect(container.querySelector('button[aria-label="Delete collection Travel"]').disabled).toBe(true);
    await contextMenu(container.querySelector('[data-media-card][aria-label="Select Clip A"]'));
    const favoriteMenu = [...document.querySelectorAll('[role="menuitem"]')].find(item => item.textContent === "Add favorite" || item.textContent === "Remove favorite");
    expect(favoriteMenu.disabled).toBe(true);

    const originalConfirm = testWindow.confirm;
    testWindow.confirm = () => { throw new Error("Native dialog unavailable"); };
    try {
      await act(async () => { document.body.dispatchEvent(new testWindow.Event("pointerdown", { bubbles: true })); });
      await click(button("Reload organization"));
      await act(async () => new Promise(resolve => setTimeout(resolve, 0)));
      await click(container.querySelector('button[aria-label="Delete collection Travel"]'));
      await act(async () => new Promise(resolve => setTimeout(resolve, 0)));
      expect(container.textContent).toContain("Native dialog unavailable");
      expect(container.querySelector('button[title="Travel"]')).toBeTruthy();
    } finally { testWindow.confirm = originalConfirm; }
  });

  test("Vault search matches chapter titles and NFKC text and caps queries at 200 characters", async () => {
    rows = [{ ...job, id: "chapter-job", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "chapter-file", name: "chapter.mp4", title: "Ｃａｆｅ lecture", size: 1024, publishedAvailable: true,
        chapterTitle: "Intro Straße", chapters: [{ startMs: 0, endMs: 1000, title: "Deep Ｔｕｎｅ" }] },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    const search = container.querySelector('input[aria-label="Search vault"]');
    expect(search.getAttribute("maxlength")).toBe("200");
    await setInput(search, "deep tune");
    expect(container.querySelectorAll('[data-media-card]')).toHaveLength(1);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.querySelectorAll('[data-media-card]')).toHaveLength(1);
    await setInput(search, "cafe");
    expect(container.querySelectorAll('[data-media-card]')).toHaveLength(1);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.querySelectorAll('[data-media-card]')).toHaveLength(1);
    await setInput(search, "a".repeat(250));
    expect(search.value).toHaveLength(200);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.textContent).not.toContain("q must be 200 characters or fewer");
    expect(requests.filter(item => item.path === "/api/library/files").every(item => {
      const value = new URL(item.url).searchParams.get("q") || "";
      return value.length <= 200;
    })).toBe(true);
  });

  test("keeps every playlist source button available while a source filter is active", async () => {
    rows = [
      { ...job, id: "pl-a", kind: "playlist", title: "Alpha playlist", status: "completed", completedCount: 1, totalCount: 1, files: [
        { id: "a1", name: "a1.mp4", title: "Alpha clip", size: 1024, publishedAvailable: true },
      ] },
      { ...job, id: "pl-b", kind: "playlist", title: "Beta playlist", status: "completed", completedCount: 1, totalCount: 1, files: [
        { id: "b1", name: "b1.mp4", title: "Beta clip", size: 1024, publishedAvailable: true },
      ] },
    ];
    await remount();
    await connect();
    await click(button("Vault"));
    await click(button("Playlists"));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    const sources = () => [...container.querySelectorAll('div[aria-label="Source playlists"] button')].map(item => item.textContent.trim()).sort();
    expect(sources()).toEqual(["All playlists", "Alpha playlist (1 loaded)", "Beta playlist (1 loaded)"].sort());
    await click([...container.querySelectorAll('div[aria-label="Source playlists"] button')].find(item => item.textContent.startsWith("Alpha playlist")));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(sources()).toEqual(["All playlists", "Alpha playlist (1 loaded)", "Beta playlist (1 loaded)"].sort());
    expect(container.textContent).toContain("Alpha clip");
    await click([...container.querySelectorAll('div[aria-label="Source playlists"] button')].find(item => item.textContent.startsWith("Beta playlist")));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.textContent).toContain("Beta clip");
    expect(requests.some(item => item.path === "/api/library/files" && item.url.includes("source=pl-b"))).toBe(true);
  });

  test("terminal library refresh is not discarded by load more during pagination", async () => {
    keepEventsOpen = true;
    rows = [{ ...job, id: "race-job", status: "completed", completedCount: 60, totalCount: 60, files: Array.from({ length: 60 }, (_, index) => ({
      id: "live-" + String(index).padStart(3, "0"), name: "live-" + String(index).padStart(3, "0") + ".mp4",
      title: "Clip " + String(index).padStart(3, "0"), size: 1024, publishedAvailable: true,
    })) }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.querySelectorAll("[data-media-card]")).toHaveLength(50);
    const mockedFetch = globalThis.fetch;
    let refreshRequests = 0;
    let cursorRequests = 0;
    let releaseRefresh;
    globalThis.fetch = async (url, init = {}) => {
      const parsed = new URL(url);
      if (parsed.pathname === "/api/library/files") {
        if (parsed.searchParams.get("cursor")) {
          cursorRequests++;
          return mockedFetch(url, init);
        }
        if (refreshRequests++ === 0) {
          return new Promise(resolve => { releaseRefresh = () => resolve(mockedFetch(url, init)); });
        }
      }
      return mockedFetch(url, init);
    };
    try {
      rows[0] = { ...rows[0], files: [...rows[0].files, { id: "new-live", name: "new.mp4", title: "New live", size: 2048, publishedAvailable: true }] };
      await act(async () => {
        emitLiveEvent({ type: "job-file-finalized", job: rows[0] });
        await new Promise(resolve => setTimeout(resolve, 0));
      });
      expect(releaseRefresh).toBeTruthy();
      await click(button("Load more"));
      expect(cursorRequests).toBe(0);
      await act(async () => { releaseRefresh(); await new Promise(resolve => setTimeout(resolve, 30)); });
      expect(container.querySelector('[data-media-card][aria-label="Select New live"]')).toBeTruthy();
      expect(cursorRequests).toBe(0);
    } finally { globalThis.fetch = mockedFetch; }
  });

  test("typing a download folder draft does not restart storage checks until saved", async () => {
    await remount();
    const before = requests.filter(item => item.path === "/api/storage").length;
    await click(button("Settings"));
    const input = container.querySelector("#download-location");
    await setInput(input, "C:\\Media\\A");
    await setInput(input, "C:\\Media\\AB");
    await setInput(input, "C:\\Media\\ABC");
    await act(async () => new Promise(resolve => setTimeout(resolve, 20)));
    expect(requests.filter(item => item.path === "/api/storage").length).toBe(before);
    await click(button("Save preferences"));
    await act(async () => new Promise(resolve => setTimeout(resolve, 20)));
    expect(requests.filter(item => item.path === "/api/storage").length).toBeGreaterThan(before);
  });

  test("disables queue bulk header actions while busy and ignores overlapping bulk calls", async () => {
    rows = [
      { ...job, id: "bulk-q1", kind: "video", title: "Queued clip", status: "queued", files: [] },
      { ...job, id: "bulk-q2", kind: "video", title: "Paused clip", status: "paused", files: [] },
      { ...job, id: "bulk-q3", kind: "video", title: "Completed clip", status: "completed", files: [] },
    ];
    await remount();
    await connect();
    const mockedFetch = globalThis.fetch;
    let bulkCalls = 0;
    let releaseBulk;
    globalThis.fetch = async (url, init = {}) => {
      if (new URL(url).pathname === "/api/jobs/bulk" && init.method === "POST") {
        bulkCalls++;
        return new Promise(resolve => { releaseBulk = () => resolve(mockedFetch(url, init)); });
      }
      return mockedFetch(url, init);
    };
    try {
      const pauseAll = button("Pause all");
      expect(pauseAll.disabled).toBe(false);
      expect(button("Resume all").disabled).toBe(false);
      expect(button("Clear completed").disabled).toBe(false);
      await act(async () => {
        pauseAll.click();
        pauseAll.click();
        await new Promise(resolve => setTimeout(resolve, 0));
      });
      expect(bulkCalls).toBe(1);
      expect(button("Pause all").disabled).toBe(true);
      expect(button("Resume all").disabled).toBe(true);
      expect(button("Clear completed").disabled).toBe(true);
      await act(async () => { releaseBulk(); await new Promise(resolve => setTimeout(resolve, 20)); });
      expect(bulkCalls).toBe(1);
      expect(button("Clear completed").disabled).toBe(false);
    } finally { globalThis.fetch = mockedFetch; }
  });

  test("preview modal makes the background inert and suppresses Vault shortcuts", async () => {
    rows = [{ ...job, id: "modal-job", status: "completed", completedCount: 2, totalCount: 2, files: [
      { id: "alpha", name: "alpha.mp4", title: "Alpha", size: 100, publishedAvailable: true, mimeType: "video/mp4", outputRelativePath: "alpha.mp4" },
      { id: "beta", name: "beta.mp4", title: "Beta", size: 100, publishedAvailable: true, mimeType: "video/mp4", outputRelativePath: "beta.mp4" },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    await click(container.querySelector('[data-media-card][aria-label="Select Alpha"]'));
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("1 loaded media item");
    await click(button("Preview"));
    expect(container.querySelector('[role="dialog"]')).toBeTruthy();
    const main = container.querySelector("main");
    expect(main.getAttribute("aria-hidden")).toBe("true");
    expect(main.hasAttribute("inert")).toBe(true);
    await act(async () => {
      testWindow.dispatchEvent(new testWindow.KeyboardEvent("keydown", { key: "a", ctrlKey: true, bubbles: true, cancelable: true }));
    });
    expect(container.querySelector('[role="group"][aria-label="Bulk media actions"]').textContent).toContain("1 loaded media item");
    await click(button("Close"));
    expect(main.getAttribute("aria-hidden")).toBeNull();
    expect(main.hasAttribute("inert")).toBe(false);
  });
  test("Vault search clamps non-ASCII and emoji queries by UTF-8 bytes without splitting code points", async () => {
    rows = [{ ...job, id: "unicode-job", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "unicode-file", name: "unicode.mp4", title: "日本語 😀 emoji", size: 1024, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    const search = container.querySelector('input[aria-label="Search vault"]');
    expect(search.getAttribute("maxlength")).toBe("200");
    await setInput(search, "😀".repeat(80));
    expect(search.value).toBe("😀".repeat(50));
    expect(new TextEncoder().encode(search.value).length).toBe(200);
    expect([...search.value].every(character => character === "😀")).toBe(true);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.textContent).not.toContain("q must be 200 characters or fewer");
    await setInput(search, "漢".repeat(100));
    expect(search.value).toBe("漢".repeat(66));
    expect(new TextEncoder().encode(search.value).length).toBe(198);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.textContent).not.toContain("q must be 200 characters or fewer");
    expect(requests.filter(item => item.path === "/api/library/files").every(item => {
      const value = new URL(item.url).searchParams.get("q") || "";
      return new TextEncoder().encode(value).length <= 200;
    })).toBe(true);
  });

  test("Vault search folds Greek final sigma like the server", async () => {
    rows = [{ ...job, id: "greek-job", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "greek-file", name: "greek.mp4", title: "Λόγος", size: 1024, publishedAvailable: true },
    ] }];
    await remount();
    await connect();
    await click(button("Vault"));
    const search = container.querySelector('input[aria-label="Search vault"]');
    await setInput(search, "λόγοσ");
    expect(container.querySelectorAll("[data-media-card]")).toHaveLength(1);
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.querySelectorAll("[data-media-card]")).toHaveLength(1);
    await setInput(search, "ΛΌΓΟΣ");
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(container.querySelectorAll("[data-media-card]")).toHaveLength(1);
  });

  test("keeps playlist source catalog across remounts, source clears, and filtered results", async () => {
    rows = [
      { ...job, id: "catalog-a", kind: "playlist", title: "Catalog Alpha", status: "completed", completedCount: 1, totalCount: 1, files: [
        { id: "ca1", name: "ca1.mp4", title: "Catalog Alpha clip", size: 1024, publishedAvailable: true },
      ] },
      { ...job, id: "catalog-b", kind: "playlist", title: "Catalog Beta", status: "completed", completedCount: 1, totalCount: 1, files: [
        { id: "cb1", name: "cb1.mp4", title: "Catalog Beta clip", size: 1024, publishedAvailable: true },
      ] },
    ];
    await remount();
    await connect();
    await click(button("Vault"));
    await click(button("Playlists"));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    const sources = () => [...container.querySelectorAll('div[aria-label="Source playlists"] button')].map(item => item.textContent.trim()).sort();
    const expected = ["All playlists", "Catalog Alpha (1 loaded)", "Catalog Beta (1 loaded)"].sort();
    expect(sources()).toEqual(expected);
    await click([...container.querySelectorAll('div[aria-label="Source playlists"] button')].find(item => item.textContent.startsWith("Catalog Alpha")));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(sources()).toEqual(expected);

    await click(button("Settings"));
    await click(button("Vault"));
    expect(sources()).toEqual(expected);
    const selectedSource = [...container.querySelectorAll('div[aria-label="Source playlists"] button')].find(item => item.textContent.startsWith("Catalog Alpha"));
    expect(selectedSource.getAttribute("aria-pressed")).toBe("true");
    expect(container.textContent).toContain("Catalog Alpha clip");

    await click([...container.querySelectorAll('div[aria-label="Source playlists"] button')].find(item => item.textContent === "All playlists"));
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(sources()).toEqual(expected);
    expect(container.textContent).toContain("Catalog Alpha clip");
    expect(container.textContent).toContain("Catalog Beta clip");

    await setInput(container.querySelector('input[aria-label="Search vault"]'), "Catalog Alpha");
    await act(async () => new Promise(resolve => setTimeout(resolve, 320)));
    expect(sources()).toEqual(expected);
    expect(container.textContent).toContain("Catalog Alpha clip");
    expect(container.textContent).not.toContain("Catalog Beta clip");
  });

  test("stops non-MP3 preview playback and clears the media source when closed", async () => {
    rows = [{ ...job, status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "video-file", name: "clip.mp4", title: "Preview clip", size: 1024, mimeType: "video/mp4", publishedAvailable: true, managedAvailable: false },
    ] }];
    await remount();
    await click(button("Vault"));
    await click(button("Preview"));
    const video = container.querySelector('[role="dialog"] video');
    expect(video).toBeTruthy();
    let paused = false, loaded = false, removedSrc = false;
    const pause = video.pause.bind(video);
    const load = video.load.bind(video);
    const removeAttribute = video.removeAttribute.bind(video);
    video.pause = () => { paused = true; pause(); };
    video.load = () => { loaded = true; load(); };
    video.removeAttribute = name => { if (name === "src") removedSrc = true; return removeAttribute(name); };
    await click(button("Close"));
    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(paused).toBe(true);
    expect(removedSrc).toBe(true);
    expect(loaded).toBe(true);
  });

  test("falls back to remote artwork after a local thumbnail decode failure", async () => {
    rows = [{ ...job, id: "thumb-fallback-job", status: "completed", completedCount: 1, totalCount: 1, files: [
      { id: "thumb-fallback", name: "clip.mp4", title: "Thumb fallback", size: 1024,
        thumbnailUrl: "https://i.ytimg.com/vi/fallback/hqdefault.jpg",
        thumbnailLocalAvailable: true, thumbnailMimeType: "image/jpeg", publishedAvailable: true, managedAvailable: true },
    ] }];
    await remount();
    await click(button("Vault"));
    await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
    const localImage = container.querySelector('img[data-local-thumbnail="preferred"]');
    expect(localImage).toBeTruthy();
    await act(async () => { localImage.dispatchEvent(new testWindow.Event("error")); });
    const fallback = container.querySelector('[data-media-card] img');
    expect(fallback).toBeTruthy();
    expect(fallback.getAttribute("src")).toBe("https://i.ytimg.com/vi/fallback/hqdefault.jpg");
    expect(fallback.getAttribute("data-local-thumbnail")).toBeNull();
  });

  test("surfaces Vault load-more failures while the service is ready", async () => {
    rows = [{ ...job, id: "load-more-fail", status: "completed", completedCount: 60, totalCount: 60, files: Array.from({ length: 60 }, (_, index) => ({
      id: "fail-" + String(index).padStart(3, "0"), name: "fail-" + index + ".mp4", title: "Fail " + index, size: 1024, publishedAvailable: true,
    })) }];
    await remount();
    await connect();
    await click(button("Vault"));
    const mockedFetch = globalThis.fetch;
    globalThis.fetch = async (url, init = {}) => {
      const parsed = new URL(url);
      if (parsed.pathname === "/api/library/files" && parsed.searchParams.get("cursor")) {
        return Response.json({ error: "Library page failed" }, { status: 500 });
      }
      return mockedFetch(url, init);
    };
    try {
      await click(button("Load more"));
      await act(async () => { await new Promise(resolve => setTimeout(resolve, 20)); });
      expect(container.textContent).toContain("Vault page failed");
    } finally { globalThis.fetch = mockedFetch; }
  });

  test("coalesces finalized-file Vault refreshes and disables load more while refreshing", async () => {
    keepEventsOpen = true;
    rows = [{ ...job, id: "coalesce-job", status: "downloading", files: Array.from({ length: 60 }, (_, index) => ({
      id: "co-" + String(index).padStart(3, "0"), name: "co-" + index + ".mp4", title: "Co " + index, size: 1024, publishedAvailable: true,
    })) }];
    await remount();
    await connect();
    await click(button("Vault"));
    expect(container.querySelectorAll("[data-media-card]")).toHaveLength(50);
    const mockedFetch = globalThis.fetch;
    const releases = [];
    let refreshRequests = 0;
    globalThis.fetch = async (url, init = {}) => {
      const parsed = new URL(url);
      if (parsed.pathname === "/api/library/files" && !parsed.searchParams.get("cursor")) {
        refreshRequests++;
        return new Promise(resolve => releases.push(() => resolve(mockedFetch(url, init))));
      }
      return mockedFetch(url, init);
    };
    try {
      await act(async () => {
        emitLiveEvent({ type: "job-file-finalized", job: rows[0] });
        await new Promise(resolve => setTimeout(resolve, 0));
      });
      expect(refreshRequests).toBe(1);
      expect(container.textContent).toContain("Refreshing…");
      expect(button("Load more").disabled).toBe(true);
      await act(async () => {
        for (let index = 0; index < 3; index++) emitLiveEvent({ type: "job-file-finalized", job: rows[0] });
        await new Promise(resolve => setTimeout(resolve, 0));
      });
      expect(refreshRequests).toBe(1);
      await act(async () => { releases[0](); await new Promise(resolve => setTimeout(resolve, 20)); });
      expect(refreshRequests).toBe(2);
      expect(button("Load more").disabled).toBe(true);
      await act(async () => { releases[1](); await new Promise(resolve => setTimeout(resolve, 20)); });
      expect(container.textContent).not.toContain("Refreshing…");
      expect(button("Load more").disabled).toBe(false);
    } finally { globalThis.fetch = mockedFetch; }
  });

  test("context menu triggers expose menu semantics and update expanded state", async () => {
    rows = [{ ...job, kind: "video", title: "Menu semantics", url: "https://www.youtube.com/watch?v=abcdefghijk", status: "downloading" }];
    await remount();
    const trigger = container.querySelector('article[aria-label="Menu semantics"]');
    expect(trigger.getAttribute("aria-haspopup")).toBe("menu");
    expect(trigger.getAttribute("aria-expanded")).toBe("false");
    await contextMenu(trigger);
    expect(trigger.getAttribute("aria-expanded")).toBe("true");
    await act(async () => { document.body.dispatchEvent(new testWindow.Event("pointerdown", { bubbles: true })); });
    expect(trigger.getAttribute("aria-expanded")).toBe("false");
  });
});
