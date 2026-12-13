//go:build !unix

package store

// Without an OS mapping call the resident matrix has no file to live in and
// stays a heap allocation; clipMatrixFileCache keeps the build path from
// writing a cache file that nothing could map.

import (
	"errors"
	"os"
)

const clipMatrixFileCache = false

func mmapFile(f *os.File, size int64) ([]byte, error) {
	return nil, errors.New("store: mmap is unsupported on this platform")
}

func munmapBytes(b []byte) error { return nil }
