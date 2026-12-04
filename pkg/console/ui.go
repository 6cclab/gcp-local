package console

import (
	"embed"
	"io/fs"
)

// dist is the built app (web/, `npm run build`), committed so `go build`
// needs no Node.
//
//go:embed all:dist
var dist embed.FS

func embeddedUI() fs.FS {
	ui, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // the directory is embedded, so this can't happen
	}
	return ui
}
