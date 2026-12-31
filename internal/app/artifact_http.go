package app

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/wqfc09/unimi/core/core/artifact"
)

func artifactHTTP(s *artifact.Store) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		path, prefix := strings.CutPrefix(r.URL.Path, "/raw/")
		token, suffix := strings.CutSuffix(path, ".jpg")
		if !prefix || !suffix || r.URL.EscapedPath() != r.URL.Path || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		data, ok := s.Open(token)
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.Set("Content-Type", "image/jpeg")
		h.Set("Content-Length", strconv.Itoa(data.Len()))
		if r.Method == http.MethodGet {
			_, _ = io.Copy(w, data)
		}
	})
}
