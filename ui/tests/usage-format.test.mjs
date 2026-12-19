import test from 'node:test';
import assert from 'node:assert/strict';
import { loadRegion } from './load-regions.mjs';

const f = loadRegion('USAGE FORMAT', {}, ['purposeLabel', 'fmtCount', 'tokenSum', 'purposeSummary', 'fmtWhen']);

test('purposeLabel names known purposes and upper-cases unknown ones', () => {
  assert.equal(f.purposeLabel('generate'), 'QUESTION GENERATION');
  assert.equal(f.purposeLabel('mystery'), 'MYSTERY');
  assert.equal(f.purposeLabel(''), 'OTHER');
  assert.equal(f.purposeLabel(undefined), 'OTHER');
});

test('fmtCount groups digits and tolerates junk', () => {
  assert.equal(f.fmtCount(1234567), '1,234,567');
  assert.equal(f.fmtCount(0), '0');
  assert.equal(f.fmtCount(undefined), '0');
  assert.equal(f.fmtCount('abc'), '0');
});

test('purposeSummary sorts by tokens, drops zero rows, dashes when empty', () => {
  const s = f.purposeSummary([
    { purpose: 'verify', prompt_tokens: 100, completion_tokens: 20 },
    { purpose: 'generate', prompt_tokens: 1000, completion_tokens: 500 },
    { purpose: 'grade', prompt_tokens: 0, completion_tokens: 0 }
  ]);
  assert.equal(s, 'QUESTION GENERATION 1,500 \u00b7 ANSWER VERIFIER 120');
  assert.equal(f.purposeSummary([]), '--');
  assert.equal(f.purposeSummary(null), '--');
});

test('fmtWhen renders UTC minutes, dash for none', () => {
  assert.equal(f.fmtWhen(0), '--');
  assert.equal(f.fmtWhen(1700000000), '2023-11-14 22:13 UTC');
});
