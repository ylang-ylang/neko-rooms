package server

import (
	_ "embed"
	"net/http"

	"github.com/go-chi/chi/v5"
)

//go:embed assets/room-ux.js
var roomUXJS []byte

//go:embed assets/room-ux.css
var roomUXCSS []byte

func mountRoomUXAssets(r chi.Router, stripOwner func(http.Handler) http.Handler) {
	serveAsset := func(contentType string, body []byte) http.Handler {
		h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet && req.Method != http.MethodHead {
				methodNotAllowed(w, "GET, HEAD")
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			if req.Method == http.MethodGet {
				_, _ = w.Write(body)
			}
		})
		if stripOwner != nil {
			return stripOwner(h)
		}
		return h
	}

	r.Handle("/.neko/room-ux.js", serveAsset("application/javascript; charset=utf-8", roomUXJS))
	r.Handle("/.neko/room-ux.css", serveAsset("text/css; charset=utf-8", roomUXCSS))
}
