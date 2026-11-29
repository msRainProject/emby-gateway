package web

import (
	"embed"
	"io/fs"
)

//go:embed all:build
var embeddedFS embed.FS

func DistFS() (fs.FS, error) {
	return fs.Sub(embeddedFS, "build")
}
