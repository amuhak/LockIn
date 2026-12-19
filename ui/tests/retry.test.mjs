import { test } from 'node:test';
import assert from 'node:assert/strict';
import { loadRegion } from './load-regions.mjs';

// Fake clock: setTimeout never waits, it records the requested delay and advances Date.now().
function harness({ random = 0.5, apiRequest } = {}) {
  const h = { clock: 1_000_000, sleeps: [], api: [], rnd: random };
  h.apiRequest = apiRequest || (async (p) => { h.api.push(p); return { sources: [] }; });
  const { retryWhileBusy } = loadRegion('RETRY', {
    apiRequest: (...a) => h.apiRequest(...a),
    setTimeout: (fn, ms) => { h.sleeps.push(ms); h.clock += ms; fn(); },
    Date: { now: () => h.clock },
    Math: Object.assign(Object.create(Math), { random: () => h.rnd })
  }, ['retryWhileBusy']);
  h.retry = retryWhileBusy;
  return h;
}

function httpError(status, message, retryAfterSec) {
  const e = new Error(message || 'HTTP ' + status);
  e.status = status;
  e.retryAfterMs = (retryAfterSec || 0) * 1000;
  return e;
}

// fn that fails with the given errors in order, then resolves.
function flaky(errors, result = 'ok') {
  let calls = 0;
  const fn = async () => { calls++; if (errors.length) throw errors.shift(); return result; };
  fn.calls = () => calls;
  return fn;
}

const item = () => ({ note: '', changes: 0, onChange() { this.changes++; } });

test('429 waits for Retry-After (jitter midpoint = exact) then retries', async () => {
  const h = harness({ random: 0.5 });
  const fn = flaky([httpError(429, 'busy', 30)]);
  const it = item();
  assert.equal(await h.retry(it, fn), 'ok');
  assert.equal(fn.calls(), 2);
  assert.deepEqual(h.sleeps, [30000]);
  assert.match(it.note, /SERVER BUSY OR CONVERSION QUEUE FULL, WAITING TO RETRY/);
  assert.equal(it.changes, 1);
});

test('jitter stays within +-25% of the wait', async () => {
  for (const [rnd, expected] of [[0, 22500], [0.5, 30000], [0.999999, 37499.97], [1, 37500]]) {
    const h = harness({ random: rnd });
    await h.retry(item(), flaky([httpError(429, 'busy', 30)]));
    assert.ok(Math.abs(h.sleeps[0] - expected) < 0.1, `random=${rnd}: ${h.sleeps[0]}`);
  }
  // Sweep: many retries, every wait inside the bound of its own base.
  for (let i = 0; i < 200; i++) {
    const h = harness({ random: i / 200 });
    await h.retry(item(), flaky([httpError(429, 'busy', 10)]));
    assert.ok(h.sleeps[0] >= 7500 && h.sleeps[0] <= 12500, String(h.sleeps[0]));
  }
});

test('without Retry-After the backoff starts at 2s and grows 1.5x up to a 20s cap', async () => {
  const h = harness({ random: 0.5 });
  const errs = Array.from({ length: 12 }, () => httpError(429, 'busy'));
  await h.retry(item(), flaky(errs));
  assert.deepEqual(h.sleeps, [2000, 3000, 4500, 6750, 10125, 15188, 20000, 20000, 20000, 20000, 20000, 20000]);
});

test('the longer of backoff and Retry-After wins', async () => {
  let h = harness({ random: 0.5 });
  await h.retry(item(), flaky([httpError(429, 'busy', 1)]));
  assert.deepEqual(h.sleeps, [2000]); // 1s Retry-After is below the 2s backoff
  h = harness({ random: 0.5 });
  await h.retry(item(), flaky([httpError(429, 'busy', 90), httpError(429, 'busy', 0)]));
  assert.deepEqual(h.sleeps, [90000, 3000]); // Retry-After applies per response, backoff keeps growing
});

test('429 is retried even when quota waits are disabled (page batches)', async () => {
  const h = harness();
  const fn = flaky([httpError(429, 'busy', 5)]);
  assert.equal(await h.retry(item(), fn, { quota: false }), 'ok');
  assert.equal(fn.calls(), 2);
});

test('quota 413 with quota:false is rethrown at once, without polling or waiting', async () => {
  const h = harness();
  const err = httpError(413, 'room storage quota (100 MiB) exceeded');
  const fn = flaky([err]);
  await assert.rejects(h.retry(item(), fn, { quota: false }), (e) => e === err);
  assert.equal(fn.calls(), 1);
  assert.deepEqual(h.sleeps, []);
  assert.deepEqual(h.api, []);
});

test('quota 413 by default waits only while the room has sources converting', async () => {
  const quotaErr = () => httpError(413, 'room storage quota (100 MiB) exceeded');
  // Something is converting: wait and retry.
  let h = harness({ apiRequest: async (p) => { h.api.push(p); return { sources: [{ index_status: 'ready' }, { index_status: 'converting' }] }; } });
  const it = item();
  assert.equal(await h.retry(it, flaky([quotaErr()])), 'ok');
  assert.deepEqual(h.api, ['/sources']);
  assert.equal(h.sleeps.length, 1);
  assert.match(it.note, /ROOM STORAGE FULL, WAITING TO RETRY/);
  // Nothing converting: the quota error is real.
  h = harness({ apiRequest: async () => ({ sources: [{ index_status: 'ready' }, { index_status: 'failed' }] }) });
  const e2 = quotaErr();
  await assert.rejects(h.retry(item(), flaky([e2])), (e) => e === e2);
  assert.deepEqual(h.sleeps, []);
  // Cannot tell (listing fails): treat as real rather than wait blindly.
  h = harness({ apiRequest: async () => { throw new Error('network'); } });
  const e3 = quotaErr();
  await assert.rejects(h.retry(item(), flaky([e3])), (e) => e === e3);
  assert.deepEqual(h.sleeps, []);
});

test('a 413 that is not about quota is never retried', async () => {
  const h = harness({ apiRequest: async () => ({ sources: [{ index_status: 'converting' }] }) });
  const err = httpError(413, 'file size exceeds 25 MiB limit');
  const fn = flaky([err]);
  await assert.rejects(h.retry(item(), fn), (e) => e === err);
  assert.equal(fn.calls(), 1);
  assert.deepEqual(h.sleeps, []);
});

test('other errors surface immediately', async () => {
  for (const status of [400, 401, 403, 404, 409, 500, 503, undefined]) {
    const h = harness();
    const err = httpError(status, 'nope');
    const fn = flaky([err]);
    await assert.rejects(h.retry(item(), fn), (e) => e === err, 'status ' + status);
    assert.equal(fn.calls(), 1);
    assert.deepEqual(h.sleeps, []);
  }
  // Non-Error rejections are rethrown untouched too.
  const h = harness();
  await assert.rejects(h.retry(item(), async () => { throw null; }), (e) => e === null);
});

test('gives up after 45 minutes of waiting and surfaces the last error', async () => {
  const h = harness({ random: 0.5 });
  let calls = 0;
  const last = httpError(429, 'queue still full', 60);
  const fn = async () => { calls++; throw last; };
  await assert.rejects(h.retry(item(), fn), (e) => e === last);
  const waited = h.sleeps.reduce((a, b) => a + b, 0);
  assert.ok(waited > 45 * 60 * 1000 && waited < 47 * 60 * 1000, `waited ${waited} ms`);
  assert.equal(calls, h.sleeps.length + 1);
  assert.ok(calls < 100, `calls ${calls}`);
});

test('the 45 minute budget is per call, not shared', async () => {
  const h = harness();
  await h.retry(item(), flaky([httpError(429, 'busy', 60 * 40)]));
  const before = h.sleeps.length;
  await h.retry(item(), flaky([httpError(429, 'busy', 60 * 40)]));
  assert.equal(h.sleeps.length, before + 1);
});

test('works without an item.onChange callback', async () => {
  const h = harness();
  const it = { note: '' };
  assert.equal(await h.retry(it, flaky([httpError(429, 'busy')])), 'ok');
  assert.match(it.note, /WAITING TO RETRY/);
});

// Wiring guard: the two-big-PDFs quota stall (internal/server/pdf_quota_stall_test.go) is avoided
// only because page batches never wait on quota while source creation does.
test('app.js: page batches retry with quota:false, source creation with quota waits', async () => {
  const { readFileSync } = await import('node:fs');
  const src = readFileSync(new URL('../app.js', import.meta.url), 'utf8');
  assert.match(src, /uploadPdfPageImages\(pdfDoc, created\.id,[\s\S]{0,200}retryWhileBusy\(item, fn, \{ quota: false \}\)/);
  assert.match(src, /retryWhileBusy\(item, \(\) => apiRequest\('\/sources', \{ method: 'POST', body: fd \}\)\)/);
});
