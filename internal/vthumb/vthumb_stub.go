//go:build !vthumb

package vthumb

import (
	"errors"
	"image"
	"io"
)

// ErrDisabled is returned when the binary was built without the vthumb tag.
var ErrDisabled = errors.New("vthumb: this build has no video decoder")

// Enabled reports whether this build can decode video frames.
func Enabled() bool { return false }

// Frame is the no-decoder build's stub: callers fall back to the placeholder.
func Frame(io.ReaderAt, int64) (image.Image, error) { return nil, ErrDisabled }
