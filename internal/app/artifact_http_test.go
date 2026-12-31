package app

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/wqfc09/unimi/core/core/artifact"
)

func TestArtifactHTTP(t *testing.T) {
	s := artifact.New()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	token, err := s.Put(t.Context(), buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	path := "/raw/" + token + ".jpg"
	handler := artifactHTTP(s)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"HEAD", path, 200}, {"GET", path, 200}, {"GET", path, 200}, {"POST", path, 405},
		{"GET", "/raw/", 404}, {"GET", path + "?", 404}, {"GET", path + "?q=1", 404},
		{"GET", path + "/", 404}, {"GET", "/raw/.." + path, 404}, {"GET", "/%72aw/" + token + ".jpg", 404},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || !strings.Contains(w.Header().Get("X-Robots-Tag"), "noindex") {
			t.Fatalf("%s got %d want %d or missing headers", tc.method, w.Code, tc.status)
		}
		if tc.status == 200 {
			if w.Header().Get("Content-Type") != "image/jpeg" || w.Header().Get("Content-Length") != strconv.Itoa(buf.Len()) {
				t.Fatal("incorrect JPEG headers")
			}
			if tc.method == "HEAD" && w.Body.Len() != 0 || tc.method == "GET" && !bytes.Equal(w.Body.Bytes(), buf.Bytes()) {
				t.Fatal("unexpected body")
			}
		}
	}
}
