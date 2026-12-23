import test from 'node:test';
import assert from 'node:assert/strict';
import { loadRegion } from './load-regions.mjs';

const { splitTables } = loadRegion('MARKDOWN TABLES', {}, ['splitTables']);

test('a table is split out with its alignment, and the text around it kept', () => {
  assert.deepEqual(splitTables('Groups:\n\n| Group | Size $n_i$ |\n|:-:|--:|\n| 1 | 4 |\n| 2 | 6 |\n\nWhat is $F$?'), [
    'Groups:',
    { head: ['Group', 'Size $n_i$'], align: ['center', 'right'], rows: [['1', '4'], ['2', '6']] },
    'What is $F$?'
  ]);
});

test('bars inside math, code and escapes do not split cells', () => {
  const [t] = splitTables('a | b\n--- | ---\n$P(A|B)$ | `x|y`\nl\\|r | $|z|$');
  assert.deepEqual(t.rows, [['$P(A|B)$', '`x|y`'], ['l|r', '$|z|$']]);
});

test('empty and missing cells keep their column', () => {
  const [t] = splitTables('| a | b | c |\n|---|---|---|\n| 1 | | 3 |\n| 4 |');
  assert.deepEqual(t.rows, [['1', '', '3'], ['4', '', '']]);
});

test('text without a real table is untouched', () => {
  for (const s of ['Find $P(A|B)$.\n\nThen $|x|$.', '```\na | b\n--- | ---\n1 | 2\n```', 'a | b\n---\nc', 'x || y\nz', 'one | two\n|---|---|---|\n1 | 2']) {
    assert.deepEqual(splitTables(s), [s]);
  }
});
