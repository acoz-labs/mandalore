package board

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif"  // DecodeConfig for GIF
	_ "image/jpeg" // and JPEG
	_ "image/png"  // and PNG

	_ "golang.org/x/image/webp" // and WebP
)

// File bounds: an image placed on a board.
const (
	MaxFileBytes  = 5 << 20
	MaxFileSide   = 8192
	MaxFilePixels = 16 << 20
)

// CheckFile checks an image placed on a board: PNG, JPEG, WebP or GIF by
// its own bytes, at most MaxFileBytes, and with dimensions, read from its
// header before anything decodes it, at most MaxFileSide a side and
// MaxFilePixels in all. It returns the image's media type.
func CheckFile(data []byte) (string, error) {
	if len(data) > MaxFileBytes {
		return "", fmt.Errorf("%w: a file is %d bytes; the limit is %d", ErrTooLarge, len(data), MaxFileBytes)
	}
	var typ string
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		typ = "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		typ = "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		typ = "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		typ = "image/webp"
	default:
		return "", fmt.Errorf("%w: a board file must be a PNG, JPEG, WebP or GIF image", ErrInvalid)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("%w: the image's header can't be read", ErrInvalid)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxFileSide || cfg.Height > MaxFileSide || cfg.Width*cfg.Height > MaxFilePixels {
		return "", fmt.Errorf("%w: an image is %d×%d; the limits are %d a side and %d pixels", ErrTooLarge, cfg.Width, cfg.Height, MaxFileSide, MaxFilePixels)
	}
	return typ, nil
}
