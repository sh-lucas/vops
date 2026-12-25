package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"

	"github.com/sh-lucas/vops/internal/ui"
)

func staticUI() http.Handler {
	sub, _ := fs.Sub(ui.Files, "static")
	files := http.FileServerFS(sub)
	h := sha256.New()
	fs.WalkDir(sub, ".", func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			b, _ := fs.ReadFile(sub, p)
			h.Write(b)
		}
		return err
	})
	tag := `"` + hex.EncodeToString(h.Sum(nil)[:8]) + `"`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// embedded files have no mtime: the browser asks every time (an upgrade never shows a stale dashboard)
		// and the ETag, one for all the files, answers 304
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", tag)
		files.ServeHTTP(w, r)
	})
}
