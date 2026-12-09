package api

import (
	"fmt"
	"image"
	"image/jpeg"  // JPEG output + source JPEG decoding
	_ "image/png" // source PNG decoding
	"os"
	"path/filepath"
	"sync"

	_ "golang.org/x/image/bmp"      // source BMP decoding
	xdraw "golang.org/x/image/draw" // scaler
	_ "golang.org/x/image/tiff"     // source TIFF decoding
	_ "golang.org/x/image/webp"     // source WebP decoding
)

const (
	thumbnailRendererVersion = 1
	thumbnailQuality         = 80
	maxThumbnailPixels       = 200_000_000
)

var thumbnailSizes = map[int]bool{320: true, 640: true}

type thumbnailFlight struct {
	done chan struct{}
	err  error
}

var thumbnailFlights sync.Map // key -> *thumbnailFlight; per size/case/image single-flight

// renderThumbnail creates a cached max-width JPEG thumbnail, preserving aspect ratio. Originals
// are immutable UUID-named files; cache output is generated to a temporary file + atomic rename.
func renderThumbnail(original, cacheFile string, width int) error {
	if st, err := os.Stat(cacheFile); err == nil && st.Size() > 0 {
		return nil
	}

	src, err := os.Open(original)
	if err != nil {
		return err
	}
	cfg, _, err := image.DecodeConfig(src)
	src.Close()
	if err != nil {
		return fmt.Errorf("decode image header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxThumbnailPixels {
		return fmt.Errorf("image dimensions exceed thumbnail safety limit")
	}

	src, err = os.Open(original)
	if err != nil {
		return err
	}
	img, _, err := image.Decode(src)
	src.Close()
	if err != nil {
		return fmt.Errorf("decode image: %w", err)
	}

	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return fmt.Errorf("empty image")
	}
	dstW := width
	if srcW <= width {
		dstW = srcW
	} // don't upscale tiny originals
	srcW64, srcH64 := int64(srcW), int64(srcH)
	dstW64 := int64(dstW)
	dstH64 := (srcH64 * dstW64) / srcW64
	if dstH64 < 1 {
		dstH64 = 1
	}
	if dstW64*dstH64 > 32_000_000 {
		return fmt.Errorf("thumbnail output dimensions exceed safety limit")
	}
	dstH := int(dstH64)

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	// JPEG has no alpha. Composite transparency onto white rather than letting it become black.
	xdraw.Draw(dst, dst.Bounds(), image.White, image.Point{}, xdraw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)

	if err := os.MkdirAll(filepath.Dir(cacheFile), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(cacheFile), ".thumbnail-*.jpg")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := jpeg.Encode(tmp, dst, &jpeg.Options{Quality: thumbnailQuality}); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := os.Stat(cacheFile); err == nil {
		return nil
	} // another writer won; cached output is complete
	if err := os.Rename(tmpName, cacheFile); err != nil {
		return err
	}
	return nil
}

// cachedThumbnail returns a generated cache path. Concurrent requests for the same key share work.
func cachedThumbnail(original, cacheFile string, width int) (string, error) {
	if st, err := os.Stat(cacheFile); err == nil && st.Size() > 0 {
		return cacheFile, nil
	}
	if !thumbnailSizes[width] {
		return "", fmt.Errorf("unsupported thumbnail size %d", width)
	}

	key := cacheFile + "\x00" + fmt.Sprint(width) + "\x00" + fmt.Sprint(thumbnailRendererVersion)
	candidate := &thumbnailFlight{done: make(chan struct{})}
	actual, loaded := thumbnailFlights.LoadOrStore(key, candidate)
	if loaded {
		flight := actual.(*thumbnailFlight)
		<-flight.done
		if flight.err != nil {
			return "", flight.err
		}
		return cacheFile, nil
	}
	flight := candidate
	flight.err = renderThumbnail(original, cacheFile, width)
	if flight.err == nil {
		if st, err := os.Stat(cacheFile); err != nil || st.Size() == 0 {
			if err == nil {
				err = fmt.Errorf("empty thumbnail cache")
			}
			flight.err = err
		}
	}
	close(flight.done)
	thumbnailFlights.Delete(key)
	if flight.err != nil {
		return "", flight.err
	}
	return cacheFile, nil
}

func thumbnailCacheFile(cacheDir, imageID string, width int) string {
	return filepath.Join(cacheDir, fmt.Sprintf("%s-%d-v%d.jpg", imageID, width, thumbnailRendererVersion))
}

func removeThumbnails(cacheDir, imageID string) {
	for width := range thumbnailSizes {
		_ = os.Remove(thumbnailCacheFile(cacheDir, imageID, width))
	}
}
