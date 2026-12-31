package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets/*
var rawAssets embed.FS

// Handler serves the embedded Basalt Companion frontend assets.
func Handler() http.Handler {
	sub, err := fs.Sub(rawAssets, "assets")
	if err != nil {
		panic(err)
	}
	return http.FileServerFS(sub)
}
