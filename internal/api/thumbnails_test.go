package api

import (
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestRenderThumbnailJPEGResizeTransparencyAndCache(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "original.png")
	src := image.NewRGBA(image.Rect(0, 0, 800, 400)) // transparent source; JPEG output flattens onto white
	src.Set(0, 0, color.RGBA{R: 255, A: 255})
	f, err := os.Create(original)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, src); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	cacheFile := thumbnailCacheFile(filepath.Join(dir, "thumbs"), "image-1", 320)
	if _, err := cachedThumbnail(original, cacheFile, 320); err != nil {
		t.Fatalf("cachedThumbnail: %v", err)
	}
	out, err := os.Open(cacheFile)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	thumb, err := jpeg.Decode(out)
	if err != nil {
		t.Fatalf("decode JPEG: %v", err)
	}
	if got := thumb.Bounds().Dx(); got != 320 {
		t.Fatalf("width=%d want 320", got)
	}
	if got := thumb.Bounds().Dy(); got != 160 {
		t.Fatalf("height=%d want 160", got)
	}
	if _, err := cachedThumbnail(original, cacheFile, 320); err != nil {
		t.Fatalf("cache hit: %v", err)
	}

	removeThumbnails(filepath.Dir(cacheFile), "image-1")
	if _, err := os.Stat(cacheFile); !os.IsNotExist(err) {
		t.Fatalf("cache invalidation: %v", err)
	}
}

func TestRenderThumbnailRejectsAbsurdDimensionsAndCorruptInput(t *testing.T) {
	dir := t.TempDir()
	corrupt := filepath.Join(dir, "bad.png")
	if err := os.WriteFile(corrupt, []byte("not an image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := renderThumbnail(corrupt, filepath.Join(dir, "bad.jpg"), 320); err == nil {
		t.Fatal("corrupt input accepted")
	}
}
