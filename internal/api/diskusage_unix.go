//go:build unix

package api

import "syscall"

// diskUsage reports total, used and available bytes of the filesystem holding
// dir. The field types differ across Unices: Linux has unsigned Bfree/Bavail,
// FreeBSD has a signed Bavail, Darwin a narrower Bsize. Narrowing every value
// through a positive-checked uint64 conversion is what keeps the three
// platforms compiling and stops a negative Bavail from wrapping into a huge
// "available" figure.
func diskUsage(dir string) (total, used, available uint64) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, 0, 0
	}
	if stat.Bsize <= 0 {
		return 0, 0, 0
	}
	bsize := uint64(stat.Bsize)
	total = uint64(stat.Blocks) * bsize
	free := uint64(stat.Bfree) * bsize
	if stat.Bavail > 0 {
		available = uint64(stat.Bavail) * bsize
	}
	if free <= total {
		used = total - free
	}
	return total, used, available
}
