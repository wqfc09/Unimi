package artifact

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"testing"
	"testing/synctest"
	"time"
)

func TestExpiryAndRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
			t.Fatal(err)
		}
		s := New()
		ctx, cancel := context.WithCancel(t.Context())
		old, err := s.Put(ctx, buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		reader, ok := s.Open(old)
		if !ok {
			t.Fatal("cannot open active screenshot")
		}
		var chunk [16]byte
		if n, err := reader.Read(chunk[:]); n != len(chunk) || err != nil {
			t.Fatalf("first chunk: %d, %v", n, err)
		}
		cancel()
		if n, err := reader.Read(chunk[:]); n != 0 || err != context.Canceled {
			t.Fatalf("chunk after cancellation: %d, %v", n, err)
		}
		if _, ok := s.Open(old); ok {
			t.Fatal("read after cancellation")
		}
		if _, err := s.Put(ctx, buf.Bytes()); err == nil {
			t.Fatal("issued after cancellation")
		}
		fresh, err := s.Put(t.Context(), buf.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5*time.Minute - time.Second)
		if _, ok := s.Open(old); ok {
			t.Fatal("old link revived")
		}
		if _, ok := s.Open(fresh); !ok {
			t.Fatal("expired early")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if _, ok := s.Open(fresh); ok || s.size != 0 || len(s.items) != 0 {
			t.Fatal("expired entry retained")
		}
	})
}

func TestLimits(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, maxImage+1)
	copy(data, buf.Bytes())
	s := New()
	if _, err := s.Put(t.Context(), data); err == nil {
		t.Fatal("oversize accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range maxBytes / maxImage {
		if _, err := s.Put(ctx, data[:maxImage]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Put(ctx, buf.Bytes()); err == nil {
		t.Fatal("capacity exceeded")
	}
	cancel()
	if _, err := s.Put(t.Context(), buf.Bytes()); err != nil {
		t.Fatal(err)
	}
}
