package web

import "embed"

// Assets contains the static HTML, CSS, and vanilla JavaScript frontend files
// embedded directly into the single swarm-backup binary.
//
//go:embed index.html app.js app.css theme.js
var Assets embed.FS
