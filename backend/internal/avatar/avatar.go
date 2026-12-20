// Package avatar turns an uploaded or directory picture into the profile
// photo Bayplan serves. Every image is decoded and encoded again as a small
// PNG: what goes back to browsers is never the bytes a user sent, so EXIF
// metadata (often a GPS position) is dropped, and a file that is also valid
// HTML or script (a polyglot) cannot be served as such.
package avatar

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // registered decoders: the formats a browser uploads
	_ "image/jpeg"
	"image/png"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// MaxUpload bounds the request body: a phone photo is a few MB; the
	// browser already crops and shrinks it before sending.
	MaxUpload = 5 << 20
	// Size is the side of the stored square image.
	Size = 256
	// maxPixels rejects decompression bombs from the header alone: a tiny
	// file can declare a 50000×50000 image that would take gigabytes. 16 Mpx
	// covers a phone photo sent as is (the UI sends 512 px) at ~64 MB decoded.
	maxPixels = 16_000_000
)

var (
	// ErrUnsupported is anything that is not a PNG, JPEG, GIF or WebP image.
	ErrUnsupported = errors.New("avatar: not a PNG, JPEG, GIF or WebP image")
	// ErrTooLarge is a file or an image over the limits.
	ErrTooLarge = errors.New("avatar: image too large")
)

// decodeSlots bounds how many images are decoded at once: each may hold tens
// of MB while decoding, and parallel uploads must not exhaust the memory.
var decodeSlots = make(chan struct{}, 2)

// Normalize decodes raw, crops the centred square and scales it to
// Size×Size, and returns it as PNG.
func Normalize(raw []byte) ([]byte, error) {
	return NormalizeContext(context.Background(), raw)
}

// NormalizeContext is Normalize that stops waiting for a decode slot when
// ctx ends (a request gone, a sign-in's picture fetch past its deadline).
func NormalizeContext(ctx context.Context, raw []byte) ([]byte, error) {
	if len(raw) > MaxUpload {
		return nil, ErrTooLarge
	}
	select {
	case decodeSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-decodeSlots }()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, ErrUnsupported
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxPixels {
		return nil, ErrTooLarge
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, ErrUnsupported
	}

	b := src.Bounds()
	side := min(b.Dx(), b.Dy())
	crop := image.Rect(0, 0, side, side).Add(image.Pt(b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2))
	dst := image.NewRGBA(image.Rect(0, 0, Size, Size))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, crop, draw.Over, nil)

	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&out, dst); err != nil {
		return nil, fmt.Errorf("avatar: encode: %w", err)
	}
	return out.Bytes(), nil
}

// ETag is the short content hash used for caching and in the image URL.
func ETag(img []byte) string {
	sum := sha256.Sum256(img)
	return hex.EncodeToString(sum[:8])
}
