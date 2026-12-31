// Package cuaimage 校验桌面截图并在产出端按需转码。
package cuaimage

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const MaxBytes = 2 << 20

type Info struct {
	MIMEType  string `json:"mime_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	SizeBytes int    `json:"size_bytes"`
}

func Decode(data []byte, mime string) (image.Image, error) {
	if mime != "image/png" && mime != "image/jpeg" && mime != "image/webp" {
		return nil, errors.New("unsupported screenshot type")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || "image/"+format != mime || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 || cfg.Width*cfg.Height > 24<<20 {
		return nil, errors.New("invalid screenshot header or dimensions")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid screenshot data")
	}
	return img, nil
}

// JPEG 最长边限制为 1600 像素，透明区域按白色背景合成。
func JPEG(data []byte, mime string) ([]byte, error) {
	src, err := Decode(data, mime)
	if err != nil {
		return nil, err
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if mime == "image/jpeg" && max(w, h) <= 1600 && len(data) <= MaxBytes {
		return data, nil
	}
	if side := max(w, h); side > 1600 {
		w, h = max(1, (w*1600+side/2)/side), max(1, (h*1600+side/2)/side)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil, err
	}
	if buf.Len() > MaxBytes {
		return nil, errors.New("compressed screenshot exceeds 2 MiB")
	}
	return buf.Bytes(), nil
}
