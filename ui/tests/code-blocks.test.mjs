import test from 'node:test';
import assert from 'node:assert/strict';
import { loadRegion } from './load-regions.mjs';

const { fenceCodeTexts } = loadRegion('CODE BLOCKS', {}, ['fenceCodeTexts']);

test('bare code options are all fenced once one of them is indented', () => {
  const out = fenceCodeTexts(['if a:\n    b()', 'x = 1\ny = 2', 'None of these']);
  assert.deepEqual(out, ['```\nif a:\n    b()\n```', '```\nx = 1\ny = 2\n```', 'None of these']);
});

test('prose, math and already fenced options are left alone', () => {
  for (const t of ['two\nlines', '$x$\n  and more', '```py\nif a:\n    b()\n```', '', undefined]) {
    assert.deepEqual(fenceCodeTexts([t, '17']), [String(t || ''), '17']);
  }
});
