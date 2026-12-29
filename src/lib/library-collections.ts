/**
 * Immutable collection helpers and legacy-cache decoding for the Media Vault.
 * This is intentionally separate from download jobs: deleting a collection
 * cannot delete, move, rename, or forget any downloaded media.
 *
 * useLibraryOrganization owns persistence through the Go/SQLite API; the
 * localStorage reader remains for migration and compatibility caching.
 */
export const libraryCollectionsKey = "yt-dl-go:library-collections-v2";
export const maxCollectionNameLength = 80;
export const maxCollections = 200;
export const maxLibraryItemKeys = 10000;
export const maxOrganizationBytes = 512 * 1024;

export interface MediaCollection {
  id: string;
  name: string;
  itemKeys: string[];
}

const encoder = new TextEncoder();
const loneSurrogate = /^(?:[^\uD800-\uDFFF]|[\uD800-\uDBFF][\uDC00-\uDFFF])*$/;

function hasLineControl(value: string): boolean {
  return value.includes("\0") || value.includes("\r") || value.includes("\n");
}

/** Match the server's durable media-key validation (length in bytes, controls, UTF-8). */
export function isValidLibraryItemKey(value: unknown): value is string {
  if (typeof value !== "string" || value.length === 0 || value.length > 256) return false;
  if (hasLineControl(value)) return false;
  if (encoder.encode(value).length > 256) return false;
  return loneSurrogate.test(value);
}

/** Collection names must trim cleanly, stay within 80 characters, and contain no line/control separators. */
export function validCollectionName(value: string): boolean {
  if (value.length === 0 || value !== value.trim()) return false;
  if (hasLineControl(value)) return false;
  return Array.from(value).length <= maxCollectionNameLength;
}

function trimCollectionName(value: string): string {
  const trimmed = value.trim();
  if (hasLineControl(trimmed)) return "";
  return Array.from(trimmed).slice(0, maxCollectionNameLength).join("");
}

/** Salvage valid entries, trim names, discard duplicate IDs/names, and deduplicate keys. */
export function normalizeCollections(value: unknown): MediaCollection[] {
  if (!Array.isArray(value)) return [];
  const ids = new Set<string>();
  const names = new Set<string>();
  const collections: MediaCollection[] = [];
  for (const entry of value) {
    if (collections.length >= maxCollections) break;
    if (!entry || typeof entry !== "object") continue;
    const data = entry as Record<string, unknown>;
    if (typeof data.id !== "string" || !/^[a-zA-Z0-9_-]{1,100}$/.test(data.id)) continue;
    if (typeof data.name !== "string") continue;
    const name = trimCollectionName(data.name);
    if (!name || ids.has(data.id) || names.has(name.toLocaleLowerCase())) continue;
    if (!Array.isArray(data.itemKeys)) continue;
    const itemKeys = [...new Set(data.itemKeys.filter(isValidLibraryItemKey))].slice(0, maxLibraryItemKeys);
    collections.push({ id: data.id, name, itemKeys });
    ids.add(data.id);
    names.add(name.toLocaleLowerCase());
  }
  return collections;
}

export function readCollections(storage: Pick<Storage, "getItem"> | undefined = typeof window === "undefined" ? undefined : window.localStorage): MediaCollection[] {
  if (!storage) return [];
  try {
    return normalizeCollections(JSON.parse(storage.getItem(libraryCollectionsKey) || "[]"));
  } catch {
    return [];
  }
}

export function collectionNameIsAvailable(collections: MediaCollection[], name: string, exceptID?: string): boolean {
  const candidate = name.trim();
  if (!validCollectionName(candidate)) return false;
  return !collections.some(
    collection => collection.id !== exceptID && collection.name.toLocaleLowerCase() === candidate.toLocaleLowerCase(),
  );
}

export function addCollection(collections: MediaCollection[], id: string, name: string): MediaCollection[] {
  if (collections.length >= maxCollections) return collections;
  if (!/^[a-zA-Z0-9_-]{1,100}$/.test(id) || collections.some(collection => collection.id === id)) return collections;
  if (!collectionNameIsAvailable(collections, name)) return collections;
  return [...collections, { id, name: name.trim(), itemKeys: [] }];
}

export function renameCollection(collections: MediaCollection[], id: string, name: string): MediaCollection[] {
  if (!collectionNameIsAvailable(collections, name, id)) return collections;
  const trimmed = name.trim();
  const current = collections.find(collection => collection.id === id);
  if (!current || current.name === trimmed) return collections;
  return collections.map(collection => collection.id === id ? { ...collection, name: trimmed } : collection);
}

export function toggleCollectionItem(collections: MediaCollection[], id: string, itemKey: string, selected: boolean): MediaCollection[] {
  if (!isValidLibraryItemKey(itemKey)) return collections;
  return collections.map(collection => {
    if (collection.id !== id) return collection;
    const present = collection.itemKeys.includes(itemKey);
    if (selected === present) return collection;
    if (selected && collection.itemKeys.length >= maxLibraryItemKeys) return collection;
    return {
      ...collection,
      itemKeys: selected
        ? [...collection.itemKeys, itemKey]
        : collection.itemKeys.filter(key => key !== itemKey),
    };
  });
}

export function removeCollection(collections: MediaCollection[], id: string): MediaCollection[] {
  return collections.some(collection => collection.id === id)
    ? collections.filter(collection => collection.id !== id)
    : collections;
}

/** Reject organization payloads the server would reject instead of optimistically applying them. */
export function organizationPayloadError(favorites: string[], collections: MediaCollection[], revision: number): string {
  if (favorites.length > maxLibraryItemKeys) return `You can save up to ${maxLibraryItemKeys.toLocaleString()} favorites.`;
  if (favorites.some(key => !isValidLibraryItemKey(key))) return "A favorite media key is invalid. Reload the Vault and try again.";
  if (collections.length > maxCollections) return `You can save up to ${maxCollections} collections.`;
  for (const collection of collections) {
    if (!validCollectionName(collection.name)) return "Choose a unique collection name (up to 80 characters).";
    if (collection.itemKeys.length > maxLibraryItemKeys) return `Each collection can hold up to ${maxLibraryItemKeys.toLocaleString()} items.`;
    if (collection.itemKeys.some(key => !isValidLibraryItemKey(key))) return "A collection media key is invalid. Reload the Vault and try again.";
  }
  try {
    if (encoder.encode(JSON.stringify({ revision, favorites, collections })).length > maxOrganizationBytes) {
      return "Vault organization exceeds 512 KiB. Remove some favorites or collection items.";
    }
  } catch {
    return "Vault organization could not be encoded.";
  }
  return "";
}
