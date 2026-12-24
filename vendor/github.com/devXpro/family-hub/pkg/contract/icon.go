package contract

import (
	"bytes"
	"errors"
	"fmt"
	"image/png"
)

// IconFile is a module's optional icon, next to ManifestFile: the hub shows it as the module's tile.
const IconFile = "icon.png"

// Bounds of a module's icon.
const (
	MaxIconBytes = 128 << 10 // the file's size
	MinIconSide  = 64        // pixels, per side
	MaxIconSide  = 512
)

// ValidateIcon checks a module's icon: a PNG that decodes in full, square, MinIconSide to MaxIconSide pixels per
// side, at most MaxIconBytes. The header's size is checked before the pixels are decoded, so a small file cannot make
// the decoder allocate a huge image.
func ValidateIcon(data []byte) error {
	if len(data) == 0 {
		return errors.New("icon: empty file")
	}
	if len(data) > MaxIconBytes {
		return fmt.Errorf("icon: larger than %d KiB", MaxIconBytes>>10)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("icon: not a PNG: %w", err)
	}
	if cfg.Width != cfg.Height {
		return fmt.Errorf("icon: %dx%d is not square", cfg.Width, cfg.Height)
	}
	if cfg.Width < MinIconSide || cfg.Width > MaxIconSide {
		return fmt.Errorf("icon: %dx%d is outside %d to %d pixels per side", cfg.Width, cfg.Height, MinIconSide,
			MaxIconSide)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("icon: the PNG does not decode: %w", err)
	}
	return nil
}
