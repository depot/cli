package code

import (
	"encoding/binary"
	"fmt"
	"os"
)

const maxAppIconBytes = 65535

func isWebP(b []byte) bool {
	// The API also checks that the RIFF header states the file's own length.
	return len(b) >= 20 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP" && int(binary.LittleEndian.Uint32(b[4:8])) == len(b)-8
}

// readAppIcon returns the icon as the API stores it: a WebP file of at most 65,535 bytes, sent as it is.
func readAppIcon(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("icon: %w", err)
	}
	const rules = "an icon must be a WebP image of at most 65,535 bytes; convert and shrink it first"
	if info.Size() > maxAppIconBytes {
		return nil, fmt.Errorf("icon %s is %d bytes: %s", path, info.Size(), rules)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("icon: %w", err)
	}
	if !isWebP(raw) {
		return nil, fmt.Errorf("icon %s is not a WebP image: %s", path, rules)
	}
	return raw, nil
}
