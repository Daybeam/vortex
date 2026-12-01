package providers

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"os"
)

const (
	maxImageDimension = 1568 // reduces VLM token cost ~1.7x vs 2048
	minImageDimension = 512  // preserves text readability — don't shrink below this
	resizeThreshold   = 1 << 20 // 1MB — images larger than this are resized
)

// readAttachmentData reads an attachment file and, if it's a large image
// (png/jpeg > 1MB), resizes it to fit within 2048×2048 before returning.
// This caps the token cost per image at ~5500 tokens regardless of original
// resolution. Non-image files and small images are returned as-is.
//
// If decoding or resizing fails, the original data is returned unchanged
// (graceful degradation — never blocks the provider call).
//
// See docs/completed/2026-10-26/VLM_IMAGE_CONTEXT_OPTIMIZATION_DESIGN.md §Phase 2.
func readAttachmentData(path, mimeType string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) <= resizeThreshold {
		return data, nil // small enough — no resize needed
	}
	if mimeType != "image/png" && mimeType != "image/jpeg" && mimeType != "image/jpg" {
		return data, nil // not a resizable image format
	}
	return resizeImage(data, mimeType)
}

// resizeImage decodes, resizes to fit maxImageDimension×maxImageDimension
// preserving aspect ratio, and re-encodes. Returns original data on any
// decode/encode failure (graceful degradation).
func resizeImage(data []byte, mimeType string) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data, nil // decode failed — return original
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= maxImageDimension && h <= maxImageDimension {
		return data, nil
	}

	// Scale preserving aspect ratio to fit maxImageDimension.
	var newW, newH int
	if w > h {
		newW = maxImageDimension
		newH = h * maxImageDimension / w
	} else {
		newH = maxImageDimension
		newW = w * maxImageDimension / h
	}

	// Don't shrink below minImageDimension — would make text unreadable.
	if newW < minImageDimension || newH < minImageDimension {
		return data, nil
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}

	// Nearest-neighbor resize (stdlib-only, no x/image dependency).
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	srcW, srcH := bounds.Dx(), bounds.Dy()
	for y := 0; y < newH; y++ {
		for x := 0; x < newW; x++ {
			sx := bounds.Min.X + x*srcW/newW
			sy := bounds.Min.Y + y*srcH/newH
			dst.Set(x, y, img.At(sx, sy))
		}
	}

	var buf bytes.Buffer
	if mimeType == "image/png" {
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&buf, dst); err != nil {
			return data, nil
		}
	} else {
		if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
			return data, nil
		}
	}
	return buf.Bytes(), nil
}

// CompressImageFile reads an image file, resizes if it exceeds the threshold,
// and overwrites the file in-place with the compressed version. This is the
// entry-point preprocessor for image attachments arriving via chat or spawner.
// Non-image files and small images are left untouched. Returns nil if no
// compression was needed or if compression failed (graceful degradation).
func CompressImageFile(path, mimeType string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) <= resizeThreshold {
		return nil
	}
	if mimeType != "image/png" && mimeType != "image/jpeg" && mimeType != "image/jpg" {
		return nil
	}
	resized, err := resizeImage(data, mimeType)
	if err != nil || len(resized) >= len(data) {
		return nil
	}
	return os.WriteFile(path, resized, 0644)
}
