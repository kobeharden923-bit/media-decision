package ui

import (
	"embed"
	"io/fs"
)

//go:embed index.html styles.css app.js
var files embed.FS

// StaticFS returns the embedded standalone mobile UI filesystem.
func StaticFS() fs.FS {
	return files
}
