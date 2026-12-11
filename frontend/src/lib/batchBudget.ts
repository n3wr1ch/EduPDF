export type OutputMode = "merge" | "separate";

export interface BatchInputItem {
  id: string;
  path: string;
  name: string;
  size: number;
  pageCount: number;
  kind: "pdf" | "image";
}

export const MIN_FILE_FLOOR_BYTES = 64 * 1024;
export const SMALL_FILE_CAP_BYTES = 384 * 1024;

export function resolveMinFileFloorBytes(
  totalTargetBytes: number,
  fileCount: number,
  baseFloor: number = MIN_FILE_FLOOR_BYTES,
): number {
  const count = Math.floor(fileCount);
  const total = Math.floor(totalTargetBytes);
  if (count <= 0 || total <= 0) {
    return baseFloor;
  }
  if (baseFloor * count <= total) {
    return baseFloor;
  }
  return Math.max(1, Math.floor(total / count));
}

const OVERFLOW_NON_PENDING_MIN_BYTES = 256 * 1024;
const KNOWN_INPUT_EXT_RE = /\.(pdf|jpe?g|jfif|jp2|png|gif|bmp|webp|tiff?|heic|heif|avif|svg|ico)$/i;
const ILLEGAL_FILENAME_CHARS_RE = /[<>:"/\\|?*\x00-\x1f]/g;

function sanitizeBaseName(rawName: string): string {
  const trimmed = rawName.trim().replace(/\.+$/, "").trim();
  const stripped = trimmed.replace(KNOWN_INPUT_EXT_RE, "");
  const sanitized = stripped
    .replace(ILLEGAL_FILENAME_CHARS_RE, "_")
    .trim()
    .replace(/\.+$/, "")
    .trim();
  return sanitized || "문서";
}

export function planBatchOutputNames(items: ReadonlyArray<{ name: string }>): string[] {
  const bases = items.map((item) => sanitizeBaseName(item.name));
  const claimed = new Set<string>();
  const planned = new Array<string>(items.length);

  for (let i = 0; i < bases.length; i++) {
    const natural = `${bases[i]}.pdf`;
    const key = natural.toLowerCase();
    if (!claimed.has(key)) {
      claimed.add(key);
      planned[i] = natural;
    }
  }

  for (let i = 0; i < bases.length; i++) {
    if (planned[i] !== undefined) continue;
    let suffix = 2;
    while (true) {
      const candidate = `${bases[i]} (${suffix}).pdf`;
      const key = candidate.toLowerCase();
      if (!claimed.has(key)) {
        claimed.add(key);
        planned[i] = candidate;
        break;
      }
      suffix++;
    }
  }

  return planned;
}

export function orderIndicesForNativePass(items: ReadonlyArray<{ size: number }>): number[] {
  return items
    .map((item, index) => ({ index, size: item.size }))
    .sort((a, b) => a.size - b.size || a.index - b.index)
    .map((entry) => entry.index);
}

export interface AllocateNativeBudgetParams {
  itemSize: number;
  remainingBudget: number;
  remainingOriginalSum: number;
  remainingCount: number;
  minFileFloorBytes?: number;
  smallFileCapBytes?: number;
}

export function allocateNativeBudget(params: AllocateNativeBudgetParams): number {
  const minFloor = params.minFileFloorBytes ?? MIN_FILE_FLOOR_BYTES;
  const smallCap = params.smallFileCapBytes ?? SMALL_FILE_CAP_BYTES;
  const remainingBudget = Math.max(0, Math.floor(params.remainingBudget));
  const itemSize = Math.max(0, Math.floor(params.itemSize));
  const remainingOriginalSum = Math.max(0, Math.floor(params.remainingOriginalSum));
  const remainingCount = Math.floor(params.remainingCount);

  if (remainingCount <= 1) {
    return Math.max(minFloor, remainingBudget);
  }

  const maxAllowed = Math.max(minFloor, remainingBudget - minFloor * (remainingCount - 1));

  if (remainingOriginalSum <= remainingBudget) {
    const slack = Math.floor((remainingBudget - remainingOriginalSum) / remainingCount);
    return Math.max(minFloor, Math.min(maxAllowed, itemSize + slack));
  }

  const proportional =
    remainingOriginalSum > 0
      ? Math.floor(remainingBudget * (itemSize / remainingOriginalSum))
      : minFloor;
  const smallProtection = Math.min(
    itemSize,
    smallCap,
    Math.floor(remainingBudget / (remainingCount * 2)),
  );
  const target = Math.max(minFloor, proportional, smallProtection);
  return Math.min(maxAllowed, target);
}

export interface NativePassItemState {
  index: number;
  currentSize: number;
  originalSize: number;
  pageCount: number;
  pendingCandidate: boolean;
}

export function planOverflowRasterOrder(
  items: ReadonlyArray<NativePassItemState>,
  totalTargetBytes: number,
): number[] {
  let totalCurrent = 0;
  for (const item of items) totalCurrent += item.currentSize;
  if (totalCurrent <= totalTargetBytes) return [];

  const pending = items
    .filter((item) => item.pendingCandidate)
    .sort((a, b) => b.currentSize - a.currentSize || a.index - b.index);

  const nonPendingHeavy = items
    .filter((item) => !item.pendingCandidate && item.currentSize > OVERFLOW_NON_PENDING_MIN_BYTES)
    .sort((a, b) => b.currentSize - a.currentSize || a.index - b.index);

  return [...pending, ...nonPendingHeavy].map((item) => item.index);
}

export interface AllocateRasterBudgetParams {
  itemCurrentSize: number;
  remainingGroupCurrentSum: number;
  totalCurrentSize: number;
  totalTargetBytes: number;
  remainingGroupCount: number;
  rasterSafetyRatio?: number;
  minFileFloorBytes?: number;
}

export interface AllocatedRasterBudget {
  safeTargetBytes: number;
  rasterTargetBytes: number;
}

export function allocateRasterBudgetForItem(
  params: AllocateRasterBudgetParams,
): AllocatedRasterBudget {
  const minFloor = params.minFileFloorBytes ?? MIN_FILE_FLOOR_BYTES;
  const safetyRatio = params.rasterSafetyRatio ?? 0.92;
  const deficit = Math.max(0, params.totalCurrentSize - params.totalTargetBytes);

  let reductionShare = 0;
  if (deficit > 0) {
    if (params.remainingGroupCount <= 1 || params.remainingGroupCurrentSum <= 0) {
      reductionShare = deficit;
    } else {
      reductionShare = Math.ceil(deficit * (params.itemCurrentSize / params.remainingGroupCurrentSum));
    }
  }

  const safeTargetBytes = Math.max(
    minFloor,
    Math.floor(params.itemCurrentSize - reductionShare),
  );
  const rasterFloor = Math.max(1, Math.floor(minFloor * safetyRatio));
  const rasterTargetBytes = Math.max(
    rasterFloor,
    Math.floor(safeTargetBytes * safetyRatio),
  );
  return { safeTargetBytes, rasterTargetBytes };
}
