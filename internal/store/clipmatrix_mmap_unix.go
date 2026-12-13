//go:build unix

package store

// A read-only mapping is how the resident matrix stays off the Go heap: the
// pages are the kernel's page cache, not GC-scanned memory, so a 121 MB matrix
// costs no GOMEMLIMIT pressure and the pages a query does not touch can be
// evicted instead of held. See clipmatrix.go for what the file holds.

import (
	"fmt"
	"math"
	"os"
	"syscall"
)

// clipMatrixFileCache reports whether this platform can serve the resident
// matrix out of a mapped cache file.
const clipMatrixFileCache = true

// mmapFile maps size bytes of f read-only. The slice aliases the mapping, so it
// must be released with munmapBytes and must never be written to.
func mmapFile(f *os.File, size int64) ([]byte, error) {
	if size <= 0 || size > int64(math.MaxInt) {
		return nil, fmt.Errorf("store: mmap %d bytes", size)
	}
	mapped, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("store: mmap: %w", err)
	}
	return mapped, nil
}

// munmapBytes releases a mapping returned by mmapFile.
func munmapBytes(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if err := syscall.Munmap(b); err != nil {
		return fmt.Errorf("store: munmap: %w", err)
	}
	return nil
}
