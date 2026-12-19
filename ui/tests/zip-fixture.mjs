// Minimal zip writer for tests: builds archives in memory, with knobs to forge headers.
import zlib from 'node:zlib';

const u16 = (n) => { const b = Buffer.alloc(2); b.writeUInt16LE(n); return b; };
const u32 = (n) => { const b = Buffer.alloc(4); b.writeUInt32LE(n >>> 0); return b; };

// entry: { name, data (Buffer|string), method (0 stored | 8 deflate, default 8), unix (st_mode, makes
// the entry a unix-created one), dosAttr, flags, uSize/cSize/crc (override what the central directory
// declares), rawData (Buffer: stored bytes exactly as they appear, bypassing compression) }
// opts: { comment, total (override the EOCD entry count), cdOffset, cdSize }
export function buildZip(entries, opts = {}) {
  const chunks = [];
  const central = [];
  let offset = 0;
  const push = (b) => { chunks.push(b); offset += b.length; };
  for (const e of entries) {
    const data = Buffer.isBuffer(e.data) ? e.data : Buffer.from(e.data || '');
    const method = e.method === undefined ? 8 : e.method;
    const name = Buffer.from(e.name, 'utf8');
    const body = e.rawData || (method === 8 ? zlib.deflateRawSync(data) : data);
    const crc = e.crc !== undefined ? e.crc : zlib.crc32(data);
    const cSize = e.cSize !== undefined ? e.cSize : body.length;
    const uSize = e.uSize !== undefined ? e.uSize : data.length;
    const flags = e.flags || 0;
    const localOffset = offset;
    push(Buffer.concat([u32(0x04034b50), u16(20), u16(flags), u16(method), u16(0), u16(0x21), u32(crc), u32(cSize), u32(uSize), u16(name.length), u16(0), name]));
    push(body);
    const madeBy = e.unix !== undefined ? (3 << 8) | 20 : 20;
    const extAttr = e.unix !== undefined ? ((e.unix << 16) >>> 0) : (e.dosAttr || 0);
    central.push(Buffer.concat([u32(0x02014b50), u16(madeBy), u16(20), u16(flags), u16(method), u16(0), u16(0x21), u32(crc), u32(cSize), u32(uSize),
      u16(name.length), u16(0), u16(0), u16(0), u16(0), u32(extAttr), u32(localOffset), name]));
  }
  const cdOffset = offset;
  const cd = Buffer.concat(central);
  push(cd);
  const comment = Buffer.from(opts.comment || '');
  push(Buffer.concat([u32(0x06054b50), u16(0), u16(0), u16(entries.length), u16(opts.total !== undefined ? opts.total : entries.length),
    u32(opts.cdSize !== undefined ? opts.cdSize : cd.length), u32(opts.cdOffset !== undefined ? opts.cdOffset : cdOffset), u16(comment.length), comment]));
  return Buffer.concat(chunks);
}

export const asFile = (buf, name = 'a.zip') => new File([buf], name);
