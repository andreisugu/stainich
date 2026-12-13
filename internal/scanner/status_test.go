package scanner

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestStatusOmitsNeverScannedTimestamps: a server that has never scanned used to
// serialize lastStart and lastFinish as "0001-01-01T00:00:00Z", which the admin
// page rendered as "Jan 1, 1". The fields are pointers now, so a missing scan is
// a missing key.
func TestStatusOmitsNeverScannedTimestamps(t *testing.T) {
	var s Scanner
	st := s.Status()
	if st.Running {
		t.Fatal("a fresh scanner reports Running")
	}
	if st.LastStart != nil || st.LastFinish != nil {
		t.Fatalf("never-scanned status = %+v, want nil timestamps", st)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	for _, unwanted := range []string{"lastStart", "lastFinish", "0001-01-01"} {
		if strings.Contains(string(raw), unwanted) {
			t.Fatalf("never-scanned status contains %q: %s", unwanted, raw)
		}
	}

	// A scan that did happen reports both, so the omission is not just a missing
	// field.
	start := time.Date(2025, time.March, 4, 10, 0, 0, 0, time.UTC)
	finish := start.Add(90 * time.Second)
	s.lastStart = start
	s.lastFinish = finish
	st = s.Status()
	if st.LastStart == nil || !st.LastStart.Equal(start) {
		t.Fatalf("lastStart = %v, want %v", st.LastStart, start)
	}
	if st.LastFinish == nil || !st.LastFinish.Equal(finish) {
		t.Fatalf("lastFinish = %v, want %v", st.LastFinish, finish)
	}
	raw, err = json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if !strings.Contains(string(raw), `"lastStart":"2025-03-04T10:00:00Z"`) {
		t.Fatalf("scanned status does not report lastStart: %s", raw)
	}
}
