export interface ZipStoreEntry {
  name: string;
  bytes: Uint8Array;
}

const CRC32_TABLE = (() => {
  const table = new Uint32Array(256);
  for (let i = 0; i < 256; i++) {
    let c = i;
    for (let k = 0; k < 8; k++) {
      c = (c & 1) !== 0 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    }
    table[i] = c >>> 0;
  }
  return table;
})();

const UTF8_FLAG = 0x0800;
const VERSION_NEEDED = 20;
const VERSION_MADE_BY = 20;
const LOCAL_HEADER_SIZE = 30;
const CENTRAL_HEADER_SIZE = 46;
const EOCD_SIZE = 22;

function crc32(bytes: Uint8Array): number {
  let crc = 0xffffffff;
  for (let i = 0; i < bytes.length; i++) {
    crc = CRC32_TABLE[(crc ^ bytes[i]) & 0xff] ^ (crc >>> 8);
  }
  return (crc ^ 0xffffffff) >>> 0;
}

function toDosDateTime(date: Date): { dosTime: number; dosDate: number } {
  const year = Math.min(2107, Math.max(1980, date.getFullYear()));
  const month = date.getMonth() + 1;
  const day = date.getDate();
  const hours = date.getHours();
  const minutes = date.getMinutes();
  const seconds = date.getSeconds();
  const dosTime = ((hours & 0x1f) << 11) | ((minutes & 0x3f) << 5) | ((seconds >> 1) & 0x1f);
  const dosDate = (((year - 1980) & 0x7f) << 9) | ((month & 0x0f) << 5) | (day & 0x1f);
  return { dosTime, dosDate };
}

export function buildStoreZip(entries: ReadonlyArray<ZipStoreEntry>): Uint8Array {
  if (entries.length > 0xffff) {
    throw new RangeError(`ZIP archive supports at most 65535 entries (got ${entries.length}).`);
  }

  const encoder = new TextEncoder();
  const { dosTime, dosDate } = toDosDateTime(new Date());

  const prepared = entries.map((entry) => {
    const nameBytes = encoder.encode(entry.name);
    if (nameBytes.length > 0xffff) {
      throw new RangeError(`ZIP entry name exceeds 65535 bytes: ${entry.name}`);
    }
    return {
      nameBytes,
      bytes: entry.bytes,
      crc: crc32(entry.bytes),
      localOffset: 0,
    };
  });

  let localSectionSize = 0;
  let centralSectionSize = 0;
  for (const item of prepared) {
    item.localOffset = localSectionSize;
    localSectionSize += LOCAL_HEADER_SIZE + item.nameBytes.length + item.bytes.length;
    centralSectionSize += CENTRAL_HEADER_SIZE + item.nameBytes.length;
  }

  const totalSize = localSectionSize + centralSectionSize + EOCD_SIZE;
  if (totalSize > 0xffffffff) {
    throw new RangeError("ZIP archive exceeds 4 GiB standard ZIP32 limit.");
  }

  const out = new Uint8Array(totalSize);
  const view = new DataView(out.buffer);
  let offset = 0;

  for (const item of prepared) {
    const size = item.bytes.length;
    view.setUint32(offset, 0x04034b50, true);
    view.setUint16(offset + 4, VERSION_NEEDED, true);
    view.setUint16(offset + 6, UTF8_FLAG, true);
    view.setUint16(offset + 8, 0, true);
    view.setUint16(offset + 10, dosTime, true);
    view.setUint16(offset + 12, dosDate, true);
    view.setUint32(offset + 14, item.crc, true);
    view.setUint32(offset + 18, size, true);
    view.setUint32(offset + 22, size, true);
    view.setUint16(offset + 26, item.nameBytes.length, true);
    view.setUint16(offset + 28, 0, true);
    offset += LOCAL_HEADER_SIZE;

    out.set(item.nameBytes, offset);
    offset += item.nameBytes.length;
    out.set(item.bytes, offset);
    offset += size;
  }

  const centralOffset = offset;
  for (const item of prepared) {
    const size = item.bytes.length;
    view.setUint32(offset, 0x02014b50, true);
    view.setUint16(offset + 4, VERSION_MADE_BY, true);
    view.setUint16(offset + 6, VERSION_NEEDED, true);
    view.setUint16(offset + 8, UTF8_FLAG, true);
    view.setUint16(offset + 10, 0, true);
    view.setUint16(offset + 12, dosTime, true);
    view.setUint16(offset + 14, dosDate, true);
    view.setUint32(offset + 16, item.crc, true);
    view.setUint32(offset + 20, size, true);
    view.setUint32(offset + 24, size, true);
    view.setUint16(offset + 28, item.nameBytes.length, true);
    view.setUint16(offset + 30, 0, true);
    view.setUint16(offset + 32, 0, true);
    view.setUint16(offset + 34, 0, true);
    view.setUint16(offset + 36, 0, true);
    view.setUint32(offset + 38, 0, true);
    view.setUint32(offset + 42, item.localOffset, true);
    offset += CENTRAL_HEADER_SIZE;

    out.set(item.nameBytes, offset);
    offset += item.nameBytes.length;
  }

  view.setUint32(offset, 0x06054b50, true);
  view.setUint16(offset + 4, 0, true);
  view.setUint16(offset + 6, 0, true);
  view.setUint16(offset + 8, prepared.length, true);
  view.setUint16(offset + 10, prepared.length, true);
  view.setUint32(offset + 12, centralSectionSize, true);
  view.setUint32(offset + 16, centralOffset, true);
  view.setUint16(offset + 20, 0, true);

  return out;
}
