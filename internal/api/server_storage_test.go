package api

import (
	"net/http"
	"testing"
)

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

// TestServerStorageReportsDisk drives the route the app's admin page reads.
// The payload shape is asserted on every platform, because windows/amd64 now
// compiles with the stub diskUsage; the actual statfs numbers are covered by
// TestDiskUsageReportsFilesystem in diskusage_unix_test.go.
func TestServerStorageReportsDisk(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/server/storage", token, nil, nil)
	w5RequireStatus(t, "server storage", resp, http.StatusOK)
	payload := w5DecodeMap(t, body)

	for _, field := range []string{"diskSize", "diskUse", "diskAvailable"} {
		text, ok := payload[field].(string)
		if !ok || text == "" {
			t.Errorf("storage payload %q = %#v, want a non-empty string", field, payload[field])
		}
	}
	for _, field := range []string{"diskSizeRaw", "diskUseRaw", "diskAvailableRaw"} {
		if _, ok := payload[field].(float64); !ok {
			t.Errorf("storage payload %q = %#v, want a number", field, payload[field])
		}
	}
	percentage, ok := payload["diskUsagePercentage"].(float64)
	if !ok {
		t.Fatalf("diskUsagePercentage = %#v, want a number", payload["diskUsagePercentage"])
	}
	if percentage < 0 || percentage > 100 {
		t.Errorf("diskUsagePercentage = %v, want 0..100", percentage)
	}
	if total, _ := payload["diskSizeRaw"].(float64); total < 0 {
		t.Errorf("diskSizeRaw = %v, want >= 0", total)
	}
}
