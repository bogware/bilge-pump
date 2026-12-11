// Package web embeds the server-rendered console: html/template files and
// static assets (one CSS design system and one small vanilla-JS file). No
// Node toolchain, npm packages or external CDNs are used.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed templates/*.html
var templates embed.FS

//go:embed static/*
var static embed.FS

// Templates returns the template filesystem.
func Templates() fs.FS { return templates }

// StaticHandler serves embedded static assets with long-lived caching
// disabled (assets are small; avoids stale UI after upgrades).
func StaticHandler() http.Handler {
	sub, _ := fs.Sub(static, "static")
	fsrv := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=300")
		fsrv.ServeHTTP(w, r)
	})
}
