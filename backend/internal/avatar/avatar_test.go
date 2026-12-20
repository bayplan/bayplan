package avatar

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"
)

func solid(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 200, 255})
		}
	}
	return img
}

func checkOut(t *testing.T, out []byte, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || format != "png" || cfg.Width != Size || cfg.Height != Size {
		t.Fatalf("output %s %dx%d %v", format, cfg.Width, cfg.Height, err)
	}
}

func TestNormalizeFormats(t *testing.T) {
	var pngBuf, jpgBuf, gifBuf bytes.Buffer
	_ = png.Encode(&pngBuf, solid(300, 300))
	_ = jpeg.Encode(&jpgBuf, solid(640, 480), nil) // not square: cropped
	_ = gif.Encode(&gifBuf, solid(100, 200), nil)  // smaller than Size: scaled up
	for name, raw := range map[string][]byte{"png": pngBuf.Bytes(), "jpeg": jpgBuf.Bytes(), "gif": gifBuf.Bytes()} {
		t.Run(name, func(t *testing.T) {
			out, err := Normalize(raw)
			checkOut(t, out, err)
		})
	}
}

// A JPEG with an APP1/EXIF segment comes back without it: the output is a
// freshly encoded PNG.
func TestNormalizeDropsEXIF(t *testing.T) {
	var j bytes.Buffer
	_ = jpeg.Encode(&j, solid(64, 64), nil)
	exif := append([]byte("Exif\x00\x00"), []byte("GPS 40.4168,-3.7038")...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(exif)+2))
	raw := append(append(append([]byte{}, j.Bytes()[:2]...), append(seg, exif...)...), j.Bytes()[2:]...)
	out, err := Normalize(raw)
	checkOut(t, out, err)
	if bytes.Contains(out, []byte("GPS")) || bytes.Contains(out, []byte("Exif")) {
		t.Fatal("metadata survived")
	}
}

func TestNormalizeRejects(t *testing.T) {
	for name, raw := range map[string][]byte{
		"garbage": []byte("not an image at all"),
		"svg":     []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html":    []byte("<html><body><script>alert(1)</script></body></html>"),
		"empty":   nil,
	} {
		if _, err := Normalize(raw); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Normalize(make([]byte, MaxUpload+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversized file: %v", err)
	}
}

// A PNG header that declares 50000×50000 is refused from the header, before
// anything is decoded.
func TestNormalizeRejectsPixelBomb(t *testing.T) {
	var b bytes.Buffer
	b.Write([]byte("\x89PNG\r\n\x1a\n"))
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], 50000)
	binary.BigEndian.PutUint32(ihdr[4:], 50000)
	ihdr[8], ihdr[9] = 8, 2 // 8-bit RGB
	chunk := func(typ string, data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), data...)))
	}
	chunk("IHDR", ihdr)
	if _, err := Normalize(b.Bytes()); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestETag(t *testing.T) {
	if ETag([]byte("a")) == ETag([]byte("b")) || len(ETag([]byte("a"))) != 16 {
		t.Fatal("etag")
	}
}
