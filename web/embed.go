package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var Files embed.FS

// StaticFS returns the embedded static site rooted at the static directory.
func StaticFS() fs.FS {
	sub, err := fs.Sub(Files, "static")
	if err != nil {
		panic(err)
	}
	return sub
}
