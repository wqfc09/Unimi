package cuaimage

import (
	"encoding/base64"
	"testing"
)

func TestWebPToJPEG(t *testing.T) {
	// 3×4 纯红色无损 WebP。
	src, err := base64.StdEncoding.DecodeString("UklGRhwAAABXRUJQVlA4TA8AAAAvAsAAAAcQ/Y/+ByKi/wEA")
	if err != nil {
		t.Fatal(err)
	}
	data, err := JPEG(src, "image/webp")
	if err != nil {
		t.Fatal(err)
	}
	img, err := Decode(data, "image/jpeg")
	if err != nil || img.Bounds().Dx() != 3 || img.Bounds().Dy() != 4 {
		t.Fatal("incorrect JPEG dimensions", err)
	}
	r, g, b, _ := img.At(1, 1).RGBA()
	if r < 60000 || g > 2000 || b > 2000 {
		t.Fatal("incorrect JPEG color")
	}
	if _, err := JPEG(src[:25], "image/webp"); err == nil {
		t.Fatal("truncated WebP accepted")
	}
}
