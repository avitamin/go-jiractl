// Package contracts embeds the versioned public schemas and command registry.
package contracts

import "embed"

// Files is the build-time contract snapshot; CLI discovery never reads the cwd.
//
//go:embed *.json
var Files embed.FS
