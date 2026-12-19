import { test } from 'node:test';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { loadRegion } from './load-regions.mjs';
import { buildZip, asFile } from './zip-fixture.mjs';

const MiB = 1024 * 1024;
const sourceExt = (n) => { const i = String(n).lastIndexOf('.'); return i < 0 ? '' : String(n).slice(i).toLowerCase(); };
const accepted = new Set(['.pdf', '.pptx', '.docx', '.png', '.jpg', '.md', '.txt', '.csv', '.json', '.py', '.zip']);
const EXPORTS = ['readZipDirectory', 'classifyZipEntry', 'readZipEntryFile', 'deflateRawSupported', 'ZipReadError'];
const load = (deps = {}) => loadRegion('ZIPREADER', { sourceExt, File, DecompressionStream, ...deps }, EXPORTS);

// Reads every entry the way uploadSelectedSource does: skip directories, classify, then decompress
// lazily with one shared byte counter. Returns { name: {skip}|{err: kind}|{file} }.
async function readAll(api, buf, state = { total: 0 }) {
  const file = asFile(buf);
  const out = {};
  for (const e of await api.readZipDirectory(file)) {
    if (e.isDir) continue;
    const why = api.classifyZipEntry(e, accepted);
    if (why) { out[e.name] = { skip: why }; continue; }
    try {
      out[e.name] = { file: await api.readZipEntryFile(file, e, state) };
    } catch (err) {
      if (!(err instanceof api.ZipReadError)) throw err;
      out[e.name] = { err: err.kind };
    }
  }
  return out;
}

const kindOf = async (p) => { try { await p; return null; } catch (e) { return e.kind; } };

test('stored and deflate entries round-trip, names keep their folders and UTF-8', async () => {
  const api = load();
  const text = '# hello\n'.repeat(50);
  const png = crypto.randomBytes(5000);
  const r = await readAll(api, buildZip([
    { name: 'notes/a.md', data: text },
    { name: 'notes/b.txt', data: 'plain', method: 0 },
    { name: 'notes/img.png', data: png, method: 0 },
    { name: 'ünï/файл.md', data: '# u' }
  ]));
  assert.equal(await r['notes/a.md'].file.text(), text);
  assert.equal(r['notes/a.md'].file.name, 'a.md');
  assert.equal(r['notes/a.md'].file.__relPath, 'notes/a.md');
  assert.equal(await r['notes/b.txt'].file.text(), 'plain');
  assert.deepEqual(Buffer.from(await r['notes/img.png'].file.arrayBuffer()), png);
  assert.equal(r['ünï/файл.md'].file.name, 'файл.md');
  assert.equal(await r['ünï/файл.md'].file.text(), '# u');
});

test('archive comment, empty directory entries and backslash names', async () => {
  const api = load();
  const buf = buildZip([{ name: 'dir/', data: '', method: 0 }, { name: 'w\\x.md', data: '# w' }, { name: 'c.md', data: '# c' }], { comment: 'x'.repeat(5000) });
  const entries = await api.readZipDirectory(asFile(buf));
  assert.equal(entries.length, 3);
  assert.equal(entries[0].isDir, true);
  const r = await readAll(api, buf);
  assert.equal(r['w\\x.md'].file.name, 'x.md');
  assert.equal(r['w\\x.md'].file.__relPath, 'w/x.md');
  assert.equal(await r['c.md'].file.text(), '# c');
});

test('directories: trailing slash, DOS attribute and unix mode are all directories and never queued', async () => {
  const api = load();
  const entries = await api.readZipDirectory(asFile(buildZip([
    { name: 'a/', data: '', method: 0 },
    { name: 'b', data: '', method: 0, dosAttr: 0x10 },
    { name: 'c', data: '', method: 0, unix: 0o040755 },
    { name: 'd.md', data: 'x' }
  ])));
  assert.deepEqual(entries.map((e) => e.isDir), [true, true, true, false]);
});

test('classification: skipped entries and their reasons', async () => {
  const api = load();
  const r = await readAll(api, buildZip([
    { name: '__MACOSX/._a.md', data: 'x' },
    { name: '__macosx/b.md', data: 'x' },
    { name: 'notes/._c.md', data: 'x' },
    { name: 'notes/.DS_Store', data: 'x' },
    { name: 'notes/Thumbs.db', data: 'x' },
    { name: '.git/x.md', data: 'x' },
    { name: 'vault/.obsidian/w.json', data: 'x' },
    { name: '.hidden.md', data: 'x' },
    { name: 'node_modules/p/readme.md', data: 'x' },
    { name: '../evil.md', data: 'x' },
    { name: 'a/../../evil.md', data: 'x' },
    { name: '..\\evil.md', data: 'x' },
    { name: '/abs.md', data: 'x' },
    { name: '\\abs.md', data: 'x' },
    { name: 'C:/win.md', data: 'x' },
    { name: 'nul\0.md', data: 'x' },
    { name: 'link.md', data: 'target', unix: 0o120777 },
    { name: 'nested.zip', data: 'PK\x03\x04junk' },
    { name: 'x.tar', data: 'x' }, { name: 'x.7z', data: 'x' }, { name: 'x.gz', data: 'x' },
    { name: 'x.exe', data: 'MZ' },
    { name: 'secret.md', data: '# s', flags: 1 },
    { name: 'strong.md', data: '# s', flags: 0x40 },
    { name: 'weird.md', data: 'x', method: 12 },
    { name: 'empty.md', data: '', method: 0 },
    { name: 'ok.md', data: '# fine' }
  ]));
  const why = (n) => r[n].skip;
  assert.equal(why('__MACOSX/._a.md'), 'OS METADATA FILE');
  assert.equal(why('__macosx/b.md'), 'OS METADATA FILE');
  assert.equal(why('notes/._c.md'), 'OS METADATA FILE');
  assert.equal(why('notes/.DS_Store'), 'OS METADATA FILE');
  assert.equal(why('notes/Thumbs.db'), 'OS METADATA FILE');
  for (const n of ['.git/x.md', 'vault/.obsidian/w.json', '.hidden.md']) assert.equal(why(n), 'HIDDEN FILE OR TOOL FOLDER', n);
  assert.equal(why('node_modules/p/readme.md'), 'DEPENDENCY FOLDER');
  for (const n of ['../evil.md', 'a/../../evil.md', '..\\evil.md', '/abs.md', '\\abs.md', 'C:/win.md', 'nul\0.md']) assert.equal(why(n), 'UNSAFE PATH', JSON.stringify(n));
  assert.equal(why('link.md'), 'SYMLINK');
  for (const n of ['nested.zip', 'x.tar', 'x.7z', 'x.gz']) assert.equal(why(n), 'NESTED ARCHIVE', n);
  assert.equal(why('x.exe'), 'UNSUPPORTED TYPE');
  assert.equal(why('secret.md'), 'ENCRYPTED');
  assert.equal(why('strong.md'), 'ENCRYPTED');
  assert.equal(why('weird.md'), 'UNSUPPORTED COMPRESSION');
  assert.equal(why('empty.md'), 'EMPTY FILE');
  assert.ok(r['ok.md'].file, 'the one good entry is read');
});

test('a ".." that is only part of a name is not traversal', async () => {
  const api = load();
  const r = await readAll(api, buildZip([{ name: 'notes/a..b.md', data: '# x' }, { name: 'v1..v2/c.md', data: '# y' }]));
  assert.ok(r['notes/a..b.md'].file);
  assert.ok(r['v1..v2/c.md'].file);
});

test('an entry declaring more than 25 MiB is skipped before any decompression', async () => {
  const api = load();
  const r = await readAll(api, buildZip([{ name: 'big.txt', data: 'a', uSize: 26 * MiB }, { name: 'ok.md', data: '# ok' }]));
  assert.equal(r['big.txt'].skip, 'TOO LARGE (> 25 MB)');
  assert.ok(r['ok.md'].file);
});

test('an archive pretending to be a document is rejected by magic bytes; real docx/pptx are not', async () => {
  const api = load();
  const r = await readAll(api, buildZip([
    { name: 'disguised.md', data: 'PK\x03\x04blah' },
    { name: 'gz.txt', data: Buffer.from([0x1f, 0x8b, 8, 0, 0, 0]) },
    { name: 'real.docx', data: 'PK\x03\x04blah' },
    { name: 'real.pptx', data: 'PK\x03\x04blah' }
  ]));
  assert.equal(r['disguised.md'].err, 'nested');
  assert.equal(r['gz.txt'].err, 'nested');
  assert.ok(r['real.docx'].file);
  assert.ok(r['real.pptx'].file);
});

test('zip bomb: a high-ratio entry is aborted as "ratio" and the next entry still reads', async () => {
  const api = load();
  const r = await readAll(api, buildZip([
    { name: 'zeros.txt', data: Buffer.alloc(3 * MiB) }, // ~3 KB compressed, 1 MiB cap
    { name: 'after.md', data: '# after' }
  ]));
  assert.equal(r['zeros.txt'].err, 'ratio');
  assert.equal((await r['after.md'].file.text()), '# after');
});

test('zip bomb whose headers lie about the size is still caught on the bytes produced', async () => {
  const api = load();
  const r = await readAll(api, buildZip([{ name: 'zeros.txt', data: Buffer.alloc(3 * MiB), uSize: 100 }]));
  assert.equal(r['zeros.txt'].err, 'ratio');
});

test('ratio guard: up to 1 MiB is free, beyond that 100 x the compressed size', async () => {
  const api = load();
  // 1 MiB of zeros expands 300:1 but is under the 1 MiB floor.
  let r = await readAll(api, buildZip([{ name: 'z.txt', data: Buffer.alloc(1 * MiB) }]));
  assert.ok(r['z.txt'].file);
  // 1 MiB + 1 byte of zeros crosses the floor and the 100:1 cap.
  r = await readAll(api, buildZip([{ name: 'z.txt', data: Buffer.alloc(1 * MiB + 1) }]));
  assert.equal(r['z.txt'].err, 'ratio');
  // Ordinary data far above 1 MiB is fine while it stays under 100:1 (base64 compresses ~1.3:1).
  r = await readAll(api, buildZip([{ name: 'b64.txt', data: crypto.randomBytes(3 * MiB).toString('base64') }]));
  assert.equal(r['b64.txt'].file.size, 4 * MiB);
});

test('per-entry limit: exactly 25 MiB reads, one byte more is "entry_too_large"', async () => {
  const api = load();
  const exact = crypto.randomBytes(25 * MiB);
  let r = await readAll(api, buildZip([{ name: 'a.txt', data: exact, method: 0 }]));
  assert.equal(r['a.txt'].file.size, 25 * MiB);
  // Declared small so classification lets it through; the stream is what is measured.
  const over = crypto.randomBytes(25 * MiB + 1);
  r = await readAll(api, buildZip([{ name: 'b.txt', data: over, uSize: 10 }]));
  assert.equal(r['b.txt'].err, 'entry_too_large');
});

test('whole-archive limit: the shared counter aborts the entry that crosses 100 MiB', async () => {
  const api = load();
  // Five 22 MiB stored entries: the fifth would be the 100 MiB+ one.
  const block = crypto.randomBytes(22 * MiB);
  const buf = buildZip(Array.from({ length: 5 }, (_, i) => ({ name: `f${i}.txt`, data: block, method: 0 })));
  const r = await readAll(api, buf);
  for (let i = 0; i < 4; i++) assert.ok(r[`f${i}.txt`].file, `f${i}`);
  assert.equal(r['f4.txt'].err, 'too_large');
});

test('whole-archive limit also applies to a counter that is already near the ceiling', async () => {
  const api = load();
  const file = asFile(buildZip([{ name: 'a.md', data: '# ten bytes+' }]));
  const [e] = await api.readZipDirectory(file);
  assert.equal(await kindOf(api.readZipEntryFile(file, e, { total: 100 * MiB - 5 })), 'too_large');
  const state = { total: 100 * MiB - e.uSize };
  assert.ok(await api.readZipEntryFile(file, e, state), 'exactly reaching 100 MiB is allowed');
  assert.equal(state.total, 100 * MiB);
});

test('entry count: 500 is fine, 501 is "too_many" before anything is parsed', async () => {
  const api = load();
  const mk = (n) => buildZip(Array.from({ length: n }, (_, i) => ({ name: `f${i}.md`, data: 'x' + i, method: 0 })));
  assert.equal((await api.readZipDirectory(asFile(mk(500)))).length, 500);
  assert.equal(await kindOf(api.readZipDirectory(asFile(mk(501)))), 'too_many');
});

test('malformed archives are "corrupt" or "zip64", never a crash', async () => {
  const api = load();
  const good = buildZip([{ name: 'a.md', data: '# a' }]);
  assert.equal(await kindOf(api.readZipDirectory(asFile(Buffer.from('hello world, definitely not a zip file')))), 'corrupt');
  assert.equal(await kindOf(api.readZipDirectory(asFile(Buffer.alloc(10)))), 'corrupt');
  assert.equal(await kindOf(api.readZipDirectory(asFile(good.subarray(0, good.length - 5)))), 'corrupt');
  assert.equal(await kindOf(api.readZipDirectory(asFile(buildZip([{ name: 'a.md', data: 'x' }], { cdOffset: 0x7fffffff })))), 'corrupt');
  assert.equal(await kindOf(api.readZipDirectory(asFile(buildZip([{ name: 'a.md', data: 'x' }], { cdSize: 17 * MiB })))), 'corrupt');
  assert.equal(await kindOf(api.readZipDirectory(asFile(buildZip([{ name: 'a.md', data: 'x' }], { total: 3 })))), 'corrupt'); // directory shorter than announced
  assert.equal(await kindOf(api.readZipDirectory(asFile(buildZip([{ name: 'a.md', data: 'x' }], { total: 0xFFFF })))), 'zip64');
  assert.equal(await kindOf(api.readZipDirectory(asFile(buildZip([{ name: 'a.md', data: 'x', cSize: 0xFFFFFFFF }])))), 'zip64');
});

test('corrupt entry data: checksum mismatch, truncated deflate stream, size mismatch, bad local header', async () => {
  const api = load();
  let r = await readAll(api, buildZip([{ name: 'c.md', data: '# data', crc: 123 }]));
  assert.equal(r['c.md'].err, 'corrupt');
  r = await readAll(api, buildZip([{ name: 'c.md', data: '# data', uSize: 99 }]));
  assert.equal(r['c.md'].err, 'corrupt');
  const full = (await import('node:zlib')).deflateRawSync(Buffer.from('some reasonably long text. '.repeat(100)));
  r = await readAll(api, buildZip([{ name: 'c.md', data: 'some reasonably long text. '.repeat(100), rawData: full.subarray(0, full.length >> 1) }]));
  assert.equal(r['c.md'].err, 'corrupt');
  r = await readAll(api, buildZip([{ name: 'c.md', data: 'abc', method: 0, cSize: 2 }]));
  assert.equal(r['c.md'].err, 'corrupt'); // stored: cSize != uSize
  const buf = buildZip([{ name: 'c.md', data: '# data' }]);
  buf.writeUInt32LE(0, 0); // wreck the local header signature
  r = await readAll(api, buf);
  assert.equal(r['c.md'].err, 'corrupt');
});

test('deflate-raw unsupported: the probe is false, deflated entries fail "unsupported", stored ones still read', async () => {
  const buf = buildZip([{ name: 'd.md', data: '# deflated' }, { name: 's.md', data: '# stored', method: 0 }]);
  const throwing = class { constructor(fmt) { throw new TypeError('Unsupported compression format: ' + fmt); } };
  for (const DS of [throwing, undefined, null]) {
    const api = load({ DecompressionStream: DS });
    assert.equal(api.deflateRawSupported(), false);
    const r = await readAll(api, buf);
    assert.equal(r['d.md'].err, 'unsupported');
    assert.equal(await r['s.md'].file.text(), '# stored');
  }
  assert.equal(load().deflateRawSupported(), true);
});

test('deflate-raw support probe is evaluated once', async () => {
  let constructed = 0;
  const counting = class { constructor() { constructed++; return new DecompressionStream('deflate-raw'); } };
  const api = load({ DecompressionStream: counting });
  assert.equal(api.deflateRawSupported(), true);
  assert.equal(api.deflateRawSupported(), true);
  assert.equal(constructed, 1);
});
