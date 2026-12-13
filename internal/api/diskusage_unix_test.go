//go:build unix

package api

import "testing"

// TestDiskUsageReportsFilesystem pins that the split behind build tags still
// reaches a real statfs on Unix: a temp dir always sits on a mounted filesystem
// with a positive size, and the three figures have to be internally consistent.
// Total > 0 is the assertion that would have caught a stub leaking onto Unix.
func TestDiskUsageReportsFilesystem(t *testing.T) {
	total, used, available := diskUsage(t.TempDir())
	if total == 0 {
		t.Fatalf("diskUsage() total = 0, want a mounted filesystem")
	}
	if used > total {
		t.Errorf("diskUsage() used = %d, want <= total %d", used, total)
	}
	if available > total {
		t.Errorf("diskUsage() available = %d, want <= total %d", available, total)
	}
	if got := formatDiskSize(total); got == "0 B" {
		t.Errorf("formatDiskSize(total) = %q, want a non-zero size", got)
	}
}

// TestDiskUsageMissingDir checks the error path: statfs on a path that does not
// exist must report zeros rather than garbage, since the handler renders the
// numbers straight into the DTO.
func TestDiskUsageMissingDir(t *testing.T) {
	total, used, available := diskUsage(t.TempDir() + "/does-not-exist")
	if total != 0 || used != 0 || available != 0 {
		t.Fatalf("diskUsage(missing) = (%d, %d, %d), want all zero", total, used, available)
	}
}
