package web

import "embed"

// Assets is produced by npm run build. Commit it so go build works without Node.
//
//go:embed dist
var Assets embed.FS
