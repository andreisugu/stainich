package api

import "testing"

// TestFormatDiskSize pins the unit labels: the VM's 95.8 GiB disk was being
// reported as "95.8 TiB" because the units index was off by one, which is what
// the Immich app showed as "26.4 TiB of 95.8 TiB used".
func TestFormatDiskSize(t *testing.T) {
	cases := []struct {
		in   uint64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{1024 * 1024, "1.0 MiB"},
		{28871184384, "26.9 GiB"},  // VM disk used
		{102888095744, "95.8 GiB"}, // VM disk total
		{5 * 1024 * 1024 * 1024 * 1024, "5.0 TiB"},
		{3 * 1024 * 1024 * 1024 * 1024 * 1024, "3.0 PiB"},
	}
	for _, c := range cases {
		if got := formatDiskSize(c.in); got != c.want {
			t.Errorf("formatDiskSize(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}
