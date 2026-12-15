package code

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"os"

	"github.com/HugoSmits86/nativewebp"
	"golang.org/x/image/draw"
)

const (
	maxAppIconBytes     = 65535
	maxAppIconFileBytes = 5 * 1024 * 1024
	maxAppIconPixels    = 16_000_000
)

func isWebP(b []byte) bool {
	// The API also checks that the RIFF header states the file's own length.
	return len(b) >= 20 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP" && int(binary.LittleEndian.Uint32(b[4:8])) == len(b)-8
}

// readAppIcon returns the icon as the API stores it: a WebP of at most 65,535 bytes. A PNG or JPEG is cropped to a
// square and resized to 256 pixels, as the dashboard does, then made smaller until it fits.
func readAppIcon(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("icon: %w", err)
	}
	if info.Size() > maxAppIconFileBytes {
		return nil, fmt.Errorf("icon %s is larger than 5 MB", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("icon: %w", err)
	}
	if isWebP(raw) {
		if len(raw) > maxAppIconBytes {
			return nil, fmt.Errorf("icon %s is a WebP image of %d bytes; a WebP icon is sent as it is and can be at most %d bytes. Use a smaller WebP, or a PNG or JPEG, which is resized", path, len(raw), maxAppIconBytes)
		}
		return raw, nil
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("icon %s is not a PNG, JPEG or WebP image", path)
	}
	if int64(config.Width)*int64(config.Height) > maxAppIconPixels {
		return nil, fmt.Errorf("icon %s is %d by %d pixels; the largest icon is 16 million pixels", path, config.Width, config.Height)
	}
	source, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("icon %s could not be read as an image: %w", path, err)
	}
	// The centered square, as the dashboard's "cover" fit keeps.
	bounds := source.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	square := image.Rect(0, 0, side, side).Add(image.Pt(bounds.Min.X+(bounds.Dx()-side)/2, bounds.Min.Y+(bounds.Dy()-side)/2))
	for _, size := range []int{256, 192, 128, 96, 64} {
		size = min(size, side)
		resized := image.NewNRGBA(image.Rect(0, 0, size, size))
		draw.CatmullRom.Scale(resized, resized.Bounds(), source, square, draw.Src, nil)
		var encoded bytes.Buffer
		if err := nativewebp.Encode(&encoded, resized, nil); err != nil {
			return nil, fmt.Errorf("icon %s could not be converted to WebP: %w", path, err)
		}
		if encoded.Len() <= maxAppIconBytes {
			return encoded.Bytes(), nil
		}
	}
	return nil, fmt.Errorf("icon %s is too detailed to fit in %d bytes even at 64 pixels; use a simpler image", path, maxAppIconBytes)
}
