import test from 'node:test';
import assert from 'node:assert/strict';
import { loadRegion } from './load-regions.mjs';

const { bareLatex } = loadRegion('LATEX FIGURE', {}, ['bareLatex']);

test('bareLatex strips one pair of math delimiters', () => {
  const m = 'P=\\begin{pmatrix} 0 & 1/3 \\\\ 1/2 & 0 \\end{pmatrix}';
  for (const wrapped of [m, `$$${m}$$`, `$$\n${m}\n$$`, `\\[${m}\\]`, `\\(${m}\\)`, `$${m}$`, `  $$${m}$$  `]) {
    assert.equal(bareLatex(wrapped), m);
  }
});

test('bareLatex leaves mixed content and escaped dollars alone', () => {
  assert.equal(bareLatex('$$a$$ and $$b$$'), '$$a$$ and $$b$$');
  assert.equal(bareLatex('$a$, $b$'), '$a$, $b$');
  assert.equal(bareLatex('$$\\$5 + x$$'), '\\$5 + x');
  assert.equal(bareLatex(''), '');
  assert.equal(bareLatex(null), '');
});
