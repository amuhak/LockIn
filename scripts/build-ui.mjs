import { build } from 'esbuild';
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { execFileSync } from 'node:child_process';

const rootDir = path.resolve(import.meta.dirname, '..');
const uiDir = path.join(rootDir, 'ui');
const distDir = path.join(uiDir, 'dist');
const distVendorDir = path.join(distDir, 'vendor');
const distVendorKatex = path.join(distVendorDir, 'katex');
const distVendorFonts = path.join(distVendorKatex, 'fonts');
const distVendorMermaid = path.join(distVendorDir, 'mermaid');
const distVendorPdfjs = path.join(distVendorDir, 'pdfjs');

fs.rmSync(distDir, { recursive: true, force: true });
fs.mkdirSync(distVendorFonts, { recursive: true });
fs.mkdirSync(distVendorMermaid, { recursive: true });
fs.mkdirSync(distVendorPdfjs, { recursive: true });

// 1. Treeshake, minify & compact app.js -> dist/app.min.js
await build({
  entryPoints: [path.join(uiDir, 'app.js')],
  outfile: path.join(distDir, 'app.min.js'),
  bundle: true,
  minify: true,
  treeShaking: true,
  legalComments: 'none',
  target: ['es2020'],
  charset: 'utf8'
});

// 2. Bundle & minify tokens.css + style.css -> dist/style.min.css
await build({
  stdin: {
    contents: '@import "./tokens.css";\n@import "./style.css";\n',
    resolveDir: uiDir,
    loader: 'css'
  },
  outfile: path.join(distDir, 'style.min.css'),
  bundle: true,
  minify: true,
  legalComments: 'none',
  charset: 'utf8'
});

// 3. Compact vendor katex.min.css (strip unbundled .woff/.ttf fallback src entries, keep .woff2)
const rawKatexCss = fs.readFileSync(path.join(uiDir, 'vendor', 'katex', 'katex.min.css'), 'utf8');
const prunedKatexCss = rawKatexCss
  .replace(/,?\s*url\(fonts\/[^)]+\.(?:woff|ttf)\)\s*format\(["'][^"']+["']\)/g, '')
  .replace(/src:\s*,/g, 'src:');

const katexCssMin = await build({
  stdin: {
    contents: prunedKatexCss,
    resolveDir: path.join(uiDir, 'vendor', 'katex'),
    loader: 'css'
  },
  write: false,
  bundle: false,
  minify: true,
  legalComments: 'none',
  charset: 'utf8'
});
fs.writeFileSync(path.join(distVendorKatex, 'katex.min.css'), katexCssMin.outputFiles[0].contents);

// Copy katex.min.js and .woff2 fonts cleanly
fs.copyFileSync(
  path.join(uiDir, 'vendor', 'katex', 'katex.min.js'),
  path.join(distVendorKatex, 'katex.min.js')
);
const srcFontsDir = path.join(uiDir, 'vendor', 'katex', 'fonts');
for (const name of fs.readdirSync(srcFontsDir)) {
  if (name.endsWith('.woff2')) {
    fs.copyFileSync(path.join(srcFontsDir, name), path.join(distVendorFonts, name));
  }
}

// 4. Copy lazy-loaded offline vendor assets (Mermaid strict + pdf.js + worker)
const lazyVendors = [
  {
    label: 'vendor/mermaid/mermaid.min.js',
    src: path.join(rootDir, 'node_modules', 'mermaid', 'dist', 'mermaid.min.js'),
    dest: path.join(distVendorMermaid, 'mermaid.min.js')
  },
  {
    label: 'vendor/pdfjs/pdf.min.mjs',
    src: path.join(rootDir, 'node_modules', 'pdfjs-dist', 'build', 'pdf.min.mjs'),
    dest: path.join(distVendorPdfjs, 'pdf.min.mjs')
  },
  {
    label: 'vendor/pdfjs/pdf.worker.min.mjs',
    src: path.join(rootDir, 'node_modules', 'pdfjs-dist', 'build', 'pdf.worker.min.mjs'),
    dest: path.join(distVendorPdfjs, 'pdf.worker.min.mjs')
  }
];

for (const asset of lazyVendors) {
  if (!fs.existsSync(asset.src)) {
    throw new Error(`Missing lazy vendor asset: ${asset.src}. Run npm install first.`);
  }
  fs.copyFileSync(asset.src, asset.dest);
}

// 5. Compact index.html (preserving <pre> whitespace, rewriting asset links, checking CSP)
const rawHtml = fs.readFileSync(path.join(uiDir, 'index.html'), 'utf8');
const preBlocks = [];
let html = rawHtml.replace(/<pre\b[^>]*>[\s\S]*?<\/pre>/gi, (m) => {
  const token = `__LOCKIN_PRE_${preBlocks.length}__`;
  preBlocks.push(m);
  return token;
});

html = html
  .replace(/<!--[\s\S]*?-->/g, '')
  .replace(/<link\s+rel="stylesheet"\s+href="\.\/tokens\.css"\s*\/?>\s*/i, '')
  .replace(/href="\.\/style\.css"/i, 'href="./style.min.css"')
  .replace(/src="\.\/app\.js"/i, 'src="./app.min.js"')
  .replace(/>\s+</g, '><')
  .replace(/\s{2,}/g, ' ')
  .trim();

for (let i = 0; i < preBlocks.length; i++) {
  html = html.replace(`__LOCKIN_PRE_${i}__`, preBlocks[i]);
}
html += '\n';

const outHtmlPath = path.join(distDir, 'index.html');
fs.writeFileSync(outHtmlPath, html, 'utf8');

// 6. Verification audits on dist artifacts
execFileSync('node', ['--check', path.join(distDir, 'app.min.js')], { stdio: 'inherit' });

const inlineScriptMatch = html.match(/<script(?![^>]*\bsrc=)[^>]*>/i);
if (inlineScriptMatch) {
  throw new Error(`CSP audit failed: inline <script> found in dist/index.html: ${inlineScriptMatch[0]}`);
}
const inlineHandlerMatch = html.match(/\son[a-z]+\s*=/i);
if (inlineHandlerMatch) {
  throw new Error(`CSP audit failed: inline event handler found in dist/index.html: ${inlineHandlerMatch[0]}`);
}

const cssDist = fs.readFileSync(path.join(distDir, 'style.min.css'), 'utf8');
if (/border-radius\s*:\s*999|linear-gradient|radial-gradient|backdrop-filter/i.test(cssDist)) {
  throw new Error('Anti-slop audit failed on dist/style.min.css');
}

// 7. Report raw vs minified vs gzipped size savings (core shell vs lazy vendors)
const comparisons = [
  ['index.html', [path.join(uiDir, 'index.html')], path.join(distDir, 'index.html')],
  ['style.css (tokens+style)', [path.join(uiDir, 'tokens.css'), path.join(uiDir, 'style.css')], path.join(distDir, 'style.min.css')],
  ['app.js', [path.join(uiDir, 'app.js')], path.join(distDir, 'app.min.js')],
  ['vendor/katex/katex.min.css', [path.join(uiDir, 'vendor', 'katex', 'katex.min.css')], path.join(distVendorKatex, 'katex.min.css')]
];

let totalRaw = 0;
let totalMin = 0;
let totalGz = 0;
console.log('LockIn UI Build Summary (Core Shell):');
for (const [label, srcPaths, distPath] of comparisons) {
  const rawBytes = srcPaths.reduce((acc, p) => acc + fs.statSync(p).size, 0);
  const distBuf = fs.readFileSync(distPath);
  const minBytes = distBuf.length;
  const gzBytes = zlib.gzipSync(distBuf, { level: 9 }).length;
  totalRaw += rawBytes;
  totalMin += minBytes;
  totalGz += gzBytes;
  console.log(`  ${label.padEnd(30)} raw=${rawBytes} B  min=${minBytes} B  gzip=${gzBytes} B`);
}
const pctMin = (((totalRaw - totalMin) / totalRaw) * 100).toFixed(1);
const pctGz = (((totalRaw - totalGz) / totalRaw) * 100).toFixed(1);
console.log(`  TOTAL Core Shell+KaTeX CSS     raw=${totalRaw} B  min=${totalMin} B (-${pctMin}%)  gzip=${totalGz} B (-${pctGz}%)`);

console.log('Lazy Vendor Assets (fetched on demand):');
let lazyRaw = 0;
let lazyGz = 0;
for (const asset of lazyVendors) {
  const buf = fs.readFileSync(asset.dest);
  const rawB = buf.length;
  const gzB = zlib.gzipSync(buf, { level: 9 }).length;
  lazyRaw += rawB;
  lazyGz += gzB;
  console.log(`  ${asset.label.padEnd(30)} raw=${(rawB / 1024).toFixed(1)} KiB  gzip=${(gzB / 1024).toFixed(1)} KiB`);
}
console.log(`  TOTAL Lazy Vendors             raw=${(lazyRaw / 1024).toFixed(1)} KiB  gzip=${(lazyGz / 1024).toFixed(1)} KiB`);
