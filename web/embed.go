// Package web embeds the static web panel so the binary is self-contained.
package web

import "embed"

// FS holds the files under static/.
//
//go:embed static
var FS embed.FS
