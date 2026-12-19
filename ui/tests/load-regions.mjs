// ui/app.js is one classic script inside an IIFE (it is also shipped unbundled by `lockin eject-ui`,
// so it cannot import modules). The tests load the self-contained regions between
// `// BEGIN <NAME>` and `// END <NAME>` markers and run them with injected dependencies.
import fs from 'node:fs';
import path from 'node:path';

const appPath = path.resolve(import.meta.dirname, '..', 'app.js');

export function loadRegion(name, deps, exportNames) {
  const src = fs.readFileSync(appPath, 'utf8');
  const begin = src.indexOf('// BEGIN ' + name);
  const end = src.indexOf('// END ' + name);
  if (begin < 0 || end < begin) throw new Error('region ' + name + ' not found in ui/app.js');
  const code = src.slice(begin, end);
  const keys = Object.keys(deps);
  const fn = new Function(...keys, code + '\nreturn { ' + exportNames.join(', ') + ' };');
  return fn(...keys.map((k) => deps[k]));
}
