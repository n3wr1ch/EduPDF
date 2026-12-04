/**
 * Ephemeral OPFS (Origin Private File System) staging helpers + safe file download/picker export.
 * Writes inside OPFS always use FileSystemSyncAccessHandle in a Web Worker (Safari 15.2+ compatible;
 * FileSystemFileHandle.createWritable() is intentionally avoided because Safari does not support it).
 */

export const OPFS_TEMP_PREFIX = "edupdf-opfs-";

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

export async function sweepStaleOPFSEntries(): Promise<void> {
  const root = await getOPFSRoot();
  if (!root) return;
  try {
    const dir = root as FileSystemDirectoryHandle & {
      keys?: () => AsyncIterable<string>;
    };
    if (!dir.keys) return;
    for await (const name of dir.keys()) {
      if (name.startsWith(OPFS_TEMP_PREFIX)) {
        await root.removeEntry(name).catch(() => {});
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

export async function removeOPFSFile(key: string): Promise<void> {
  const root = await getOPFSRoot();
  if (!root) return;
  await root.removeEntry(key).catch(() => {});
}

export async function writeOPFSBytesInWorker(key: string, data: Uint8Array): Promise<boolean> {
  const root = await getOPFSRoot();
  if (!root) return false;
  let access: OPFSSyncAccessHandle | undefined;
  try {
    const handle = (await root.getFileHandle(key, { create: true })) as OPFSFileHandle;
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
    return true;
  } catch {
    return false;
  } finally {
    try {
      access?.close();
    } catch {
      // Ignore close error.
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

export async function saveOutputBlob(blob: Blob, suggestedName: string): Promise<boolean> {
  const pickerWin = window as SaveFilePickerWindow;
  if (typeof pickerWin.showSaveFilePicker === "function") {
    try {
      const handle = await pickerWin.showSaveFilePicker({
        suggestedName,
        types: [{ description: "PDF 문서", accept: { "application/pdf": [".pdf"] } }],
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
