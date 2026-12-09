/**
 * Ephemeral OPFS (Origin Private File System) staging helpers + safe file download/picker export.
 * Writes inside OPFS always use FileSystemSyncAccessHandle in a Web Worker (Safari 15.2+ compatible;
 * FileSystemFileHandle.createWritable() is intentionally avoided because Safari does not support it).
 */

export const OPFS_TEMP_PREFIX = "edupdf-opfs-";
const OPFS_SESSION_LOCK_PREFIX = "edupdf-opfs-session-";
const OPFS_SESSION_KEY_RE = /^edupdf-opfs-([a-zA-Z0-9]+)-(?:in|out|sel|rast)-/;
const OPFS_LEGACY_KEY_RE = /^edupdf-opfs-(?:in|out|sel|rast)-/;
const OPFS_LEGACY_STALE_MS = 5 * 60 * 1000;

export function createOpfsSessionId(): string {
  try {
    if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
      return crypto.randomUUID().replace(/-/g, "").slice(0, 12);
    }
  } catch {
    // Fallback below when crypto.randomUUID is unavailable.
  }
  return `${Math.random().toString(36).slice(2, 10)}${Date.now().toString(36)}`;
}

const heldOpfsSessionLocks = new Set<string>();

/**
 * Session-scoped OPFS entries are safe only when another tab can tell whether
 * the owning session is still alive. Without Web Locks a closed tab's files
 * could never be distinguished from an open tab's, so callers must not stage.
 *
 * Requests this session's lock and keeps it for the page's lifetime. Staging
 * is safe only while the lock is actually held (see hasOpfsSessionLock): a
 * refused or still pending request leaves the files sweepable by other tabs.
 */
export function acquireOpfsSessionLock(sessionId: string): void {
  try {
    if (typeof navigator === "undefined" || typeof navigator.locks?.request !== "function") return;
    const name = `${OPFS_SESSION_LOCK_PREFIX}${sessionId}`;
    void Promise.resolve(
      navigator.locks.request(name, lock => {
        if (!lock || typeof lock !== "object") return undefined;
        heldOpfsSessionLocks.add(sessionId);
        return new Promise<void>(() => {});
      }),
    )
      .catch(() => {})
      // The held request settles only if the lock is lost (e.g. stolen).
      .finally(() => heldOpfsSessionLocks.delete(sessionId));
  } catch {
    heldOpfsSessionLocks.delete(sessionId);
  }
}

/** True only while acquireOpfsSessionLock's callback has received this session's Lock. */
export function hasOpfsSessionLock(sessionId: string): boolean {
  return heldOpfsSessionLocks.has(sessionId);
}

export interface OPFSSyncAccessHandle {
  read(buffer: ArrayBufferView, options?: { at?: number }): number;
  write(buffer: ArrayBufferView, options?: { at?: number }): number;
  truncate(newSize: number): void;
  getSize(): number;
  flush(): void;
  close(): void;
}

export interface OPFSFileHandle extends FileSystemFileHandle {
  createSyncAccessHandle?: () => Promise<OPFSSyncAccessHandle>;
}

interface SaveFilePickerWindow extends Window {
  showSaveFilePicker?: (options?: {
    suggestedName?: string;
    types?: Array<{ description?: string; accept: Record<string, string[]> }>;
  }) => Promise<FileSystemFileHandle>;
}

export async function getOPFSRoot(): Promise<FileSystemDirectoryHandle | null> {
  try {
    if (typeof navigator === "undefined" || !navigator.storage?.getDirectory) {
      return null;
    }
    return await navigator.storage.getDirectory();
  } catch {
    return null;
  }
}

export async function hasSufficientStorageQuota(expectedBytes: number): Promise<boolean> {
  try {
    if (typeof navigator === "undefined" || !navigator.storage?.estimate) {
      return true;
    }
    const est = await navigator.storage.estimate();
    if (typeof est.quota !== "number" || typeof est.usage !== "number") {
      return true;
    }
    return est.quota - est.usage > expectedBytes * 1.5;
  } catch {
    return true;
  }
}

export async function sweepStaleOPFSEntries(currentSessionId?: string): Promise<void> {
  const root = await getOPFSRoot();
  if (!root) return;
  try {
    const dir = root as FileSystemDirectoryHandle & {
      keys?: () => AsyncIterable<string>;
    };
    if (!dir.keys) return;
    const now = Date.now();
    for await (const name of dir.keys()) {
      if (!name.startsWith(OPFS_TEMP_PREFIX)) continue;

      const sessionMatch = OPFS_SESSION_KEY_RE.exec(name);
      if (sessionMatch) {
        const sid = sessionMatch[1];
        if (currentSessionId && sid === currentSessionId) continue;
        await navigator.locks?.request?.(OPFS_SESSION_LOCK_PREFIX + sid, { ifAvailable: true }, async lock => {
          if (lock) await root.removeEntry(name).catch(() => {});
        });
        continue;
      }

      if (OPFS_LEGACY_KEY_RE.test(name)) {
        const handle = await root.getFileHandle(name).catch(() => null);
        const file = handle ? await handle.getFile().catch(() => null) : null;
        if (file && now - file.lastModified > OPFS_LEGACY_STALE_MS) {
          await root.removeEntry(name).catch(() => {});
        }
      }
    }
  } catch {
    // Ignore OPFS iteration errors (e.g., private browsing edge cases).
  }
}

export async function readOPFSFile(key: string): Promise<File | null> {
  const root = await getOPFSRoot();
  if (!root) return null;
  try {
    const handle = await root.getFileHandle(key);
    return await handle.getFile();
  } catch {
    return null;
  }
}

// Browsers report an entry held by an open access handle differently:
// Chromium uses NoModificationAllowedError, others may use InvalidStateError.
const OPFS_LOCK_ERROR_NAMES = new Set(["NoModificationAllowedError", "InvalidStateError"]);

function errorName(err: unknown): string | undefined {
  if (err && typeof err === "object" && "name" in err) {
    const name = (err as { name?: unknown }).name;
    return typeof name === "string" ? name : undefined;
  }
  return undefined;
}

/**
 * Removes an OPFS entry. Resolves true when the entry is gone (including when
 * it was already missing) and false when it still exists after the initial
 * lock backoff or the OPFS root could not be opened, so the caller can retry later.
 */
export async function removeOPFSFile(key: string): Promise<boolean> {
  const root = await getOPFSRoot();
  // The root may be unavailable only for now; report the entry as still
  // present so the caller keeps the key for a later retry. Keys are issued
  // only after the root opened once (canStageInOpfs), so a browser without
  // OPFS never queues retries here.
  if (!root) return false;
  for (let attempt = 0; ; attempt++) {
    try {
      await root.removeEntry(key);
      return true;
    } catch (err) {
      const name = errorName(err);
      if (name === "NotFoundError") return true;
      if (!name || !OPFS_LOCK_ERROR_NAMES.has(name) || attempt >= 4) return false;
      await new Promise(resolve => setTimeout(resolve, 25 * 2 ** attempt));
    }
  }
}

export async function writeOPFSBytesInWorker(key: string, data: Uint8Array): Promise<boolean> {
  const root = await getOPFSRoot();
  if (!root) return false;
  let access: OPFSSyncAccessHandle | undefined;
  let createdOrOpened = false;
  let succeeded = false;
  try {
    const handle = (await root.getFileHandle(key, { create: true })) as OPFSFileHandle;
    createdOrOpened = true;
    if (typeof handle.createSyncAccessHandle !== "function") {
      return false;
    }
    access = await handle.createSyncAccessHandle();
    access.truncate(0);
    let offset = 0;
    while (offset < data.byteLength) {
      const written = access.write(data.subarray(offset), { at: offset });
      if (written <= 0) {
        throw new Error("OPFS 쓰기 실패");
      }
      offset += written;
    }
    access.flush();
    succeeded = true;
    return true;
  } catch {
    return false;
  } finally {
    try {
      access?.close();
    } catch {
      // Ignore close error.
    }
    if (createdOrOpened && !succeeded) {
      await root.removeEntry(key).catch(() => {});
    }
  }
}

export async function readOPFSBytesInWorker(key: string): Promise<Uint8Array | null> {
  const root = await getOPFSRoot();
  if (!root) return null;
  let access: OPFSSyncAccessHandle | undefined;
  try {
    const handle = (await root.getFileHandle(key)) as OPFSFileHandle;
    if (typeof handle.createSyncAccessHandle === "function") {
      access = await handle.createSyncAccessHandle();
      const size = access.getSize();
      const out = new Uint8Array(size);
      let offset = 0;
      while (offset < size) {
        const read = access.read(out.subarray(offset), { at: offset });
        if (read <= 0) break;
        offset += read;
      }
      return out.subarray(0, offset);
    }
    const file = await handle.getFile();
    return new Uint8Array(await file.arrayBuffer());
  } catch {
    return null;
  } finally {
    try {
      access?.close();
    } catch {
      // Ignore close error.
    }
  }
}

export interface SaveFilePickerType {
  description?: string;
  accept: Record<string, string[]>;
}

const DEFAULT_PDF_FILE_TYPE: SaveFilePickerType = {
  description: "PDF 문서",
  accept: { "application/pdf": [".pdf"] },
};

export async function saveOutputBlob(
  blob: Blob,
  suggestedName: string,
  fileType: SaveFilePickerType = DEFAULT_PDF_FILE_TYPE,
): Promise<boolean> {
  const pickerWin = window as SaveFilePickerWindow;
  if (typeof pickerWin.showSaveFilePicker === "function") {
    try {
      const handle = await pickerWin.showSaveFilePicker({
        suggestedName,
        types: [fileType],
      });
      const writable = await handle.createWritable();
      await blob.stream().pipeTo(writable);
      return true;
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return false;
      }
      // Fall through to <a download> on unsupported/security errors.
    }
  }

  const url = URL.createObjectURL(blob);
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = suggestedName;
    a.style.display = "none";
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    return true;
  } finally {
    window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
  }
}
