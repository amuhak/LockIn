// Package ui embeds both the compacted production UI assets (DistFS) and
// the readable source files (SourceFS) for `lockin eject-ui` live customization.
package ui

import "embed"

//go:generate node ../scripts/build-ui.mjs

// DistFS contains the compacted, minified, tree-shaken production web assets
// under dist/ served by default when no external --ui-dir override is active.
//
//go:embed all:dist
var DistFS embed.FS

// SourceFS contains the unminified, human-readable UI source files extracted
// alongside dist/vendor by `lockin eject-ui`.
//
//go:embed index.html tokens.css style.css app.js
var SourceFS embed.FS
