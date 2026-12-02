package render

import (
	"bytes"
	"image"
	"image/png"
	"math"

	xdraw "golang.org/x/image/draw"
)

// Image bounds, the server's (internal/holotable/board): a render decodes
// an image only after its header passes them.
const (
	maxImageSide   = 8192
	maxImageArea   = 16 << 20
	maxJPEGScans   = 64   // progressive scans: each is a decode pass
	maxSVGImageDim = 1024 // an SVG render's embedded image, per side
)

// images decodes a render's board images one at a time, within the
// render's budget of decoded pixels.
type images struct {
	files  map[string][]byte
	budget int
	// done holds each file decoded (or refused, nil) once per render.
	done map[string]image.Image
	svg  map[string][]byte
}

func newImages(files map[string][]byte) *images {
	return &images{files: files, budget: MaxImagePixels, done: map[string]image.Image{}, svg: map[string][]byte{}}
}

// decode reads a file as a raster image, if it is one (PNG, JPEG, WebP or
// GIF by its own bytes, the first frame of a GIF) within the bounds, and
// the render's pixel budget allows it.
func (m *images) decode(fileID string) image.Image {
	if img, ok := m.done[fileID]; ok {
		return img
	}
	img := m.decodeOnce(fileID)
	m.done[fileID] = img
	return img
}

func (m *images) decodeOnce(fileID string) image.Image {
	data := m.files[fileID]
	if !raster(data) {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImageSide || cfg.Height > maxImageSide || cfg.Width*cfg.Height > maxImageArea {
		return nil
	}
	if format == "jpeg" && jpegScans(data) > maxJPEGScans {
		return nil
	}
	if cfg.Width*cfg.Height > m.budget {
		return nil
	}
	m.budget -= cfg.Width * cfg.Height
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return img
}

// svgPNG is an image decoded and written back as PNG for an SVG render,
// at most maxSVGImageDim a side, once per file.
func (m *images) svgPNG(fileID string) []byte {
	if data, ok := m.svg[fileID]; ok {
		return data
	}
	var out []byte
	if src := m.decode(fileID); src != nil {
		b := src.Bounds()
		k := math.Min(1, maxSVGImageDim/math.Max(float64(b.Dx()), float64(b.Dy())))
		dst := image.NewNRGBA(image.Rect(0, 0, max(1, int(float64(b.Dx())*k)), max(1, int(float64(b.Dy())*k))))
		xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
		var buf bytes.Buffer
		if png.Encode(&buf, dst) == nil {
			out = buf.Bytes()
		}
	}
	m.svg[fileID] = out
	return out
}

// raster reports whether bytes start as PNG, JPEG, WebP or GIF.
func raster(b []byte) bool {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")), bytes.HasPrefix(b, []byte("\xff\xd8\xff")),
		bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return true
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return true
	}
	return false
}

// jpegScans counts a JPEG's start-of-scan markers. Entropy-coded data
// stuffs every 0xFF with a zero byte, so 0xFF 0xDA is always a marker.
func jpegScans(b []byte) int {
	return bytes.Count(b, []byte{0xff, 0xda})
}
