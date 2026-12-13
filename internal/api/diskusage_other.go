//go:build !unix

package api

// diskUsage has no portable equivalent on the remaining targets (Windows has
// no syscall.Statfs), and adding one would mean a dependency for a field the
// app only renders. Reporting zeros keeps the storage DTO well formed: the
// percentage stays 0 and the sizes render as "0 B".
func diskUsage(dir string) (total, used, available uint64) {
	return 0, 0, 0
}
