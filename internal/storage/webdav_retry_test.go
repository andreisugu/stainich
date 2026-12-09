package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptedTransport answers every request from fn, recording how many attempts
// reached the wire. It is the fake transport the retry policy is proved on.
type scriptedTransport struct {
	mu       sync.Mutex
	attempts int
	fn       func(attempt int, req *http.Request) (*http.Response, error)
}

func (s *scriptedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	s.attempts++
	attempt := s.attempts
	s.mu.Unlock()
	return s.fn(attempt, req)
}

func (s *scriptedTransport) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func newScriptedClient(t *testing.T, tr *scriptedTransport) *Client {
	t.Helper()
	c, err := NewClient("http://webdav.test", "user", "pass", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.http = &http.Client{Transport: tr}
	c.SetRetryPolicy(RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: 4 * time.Millisecond})
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func response(status int, body string, headers map[string]string) *http.Response {
	h := http.Header{}
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

const multistatusBody = `<?xml version="1.0" encoding="utf-8"?>` +
	`<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dir/a.jpg</d:href></d:response></d:multistatus>`

func TestListDirRetriesServerErrors(t *testing.T) {
	tr := &scriptedTransport{fn: func(attempt int, _ *http.Request) (*http.Response, error) {
		switch attempt {
		case 1:
			return response(http.StatusServiceUnavailable, "busy", nil), nil
		case 2:
			return response(http.StatusBadGateway, "bad gateway", nil), nil
		default:
			return response(http.StatusMultiStatus, multistatusBody, nil), nil
		}
	}}
	c := newScriptedClient(t, tr)

	entries, err := c.ListDir(context.Background(), "dir")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if len(entries) != 1 || entries[0].RelPath != "dir/a.jpg" {
		t.Fatalf("entries = %+v", entries)
	}
	if got := tr.count(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

// TestListDirNeverRetriesClientErrors pins the "never on 401/403/404" rule:
// retrying an auth failure only multiplies load on the host.
func TestListDirNeverRetriesClientErrors(t *testing.T) {
	cases := []struct {
		status int
		notFnd bool
	}{
		{status: http.StatusUnauthorized},
		{status: http.StatusForbidden},
		{status: http.StatusNotFound, notFnd: true},
		{status: http.StatusGone, notFnd: true},
		{status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			tr := &scriptedTransport{fn: func(int, *http.Request) (*http.Response, error) {
				return response(tc.status, "denied", nil), nil
			}}
			c := newScriptedClient(t, tr)

			_, err := c.ListDir(context.Background(), "dir")
			if err == nil {
				t.Fatalf("ListDir status %d returned no error", tc.status)
			}
			if got := tr.count(); got != 1 {
				t.Fatalf("attempts = %d, want 1 (must not retry %d)", got, tc.status)
			}
			if tc.notFnd && !errors.Is(err, ErrNotFound) {
				t.Fatalf("error = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestListDirHonoursRetryAfter(t *testing.T) {
	tr := &scriptedTransport{fn: func(attempt int, _ *http.Request) (*http.Response, error) {
		if attempt == 1 {
			return response(http.StatusTooManyRequests, "slow down", map[string]string{"Retry-After": "0"}), nil
		}
		return response(http.StatusMultiStatus, multistatusBody, nil), nil
	}}
	c := newScriptedClient(t, tr)

	if _, err := c.ListDir(context.Background(), "dir"); err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if got := tr.count(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (429 must be retried)", got)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		value string
		want  time.Duration
	}{
		{value: "", want: 0},
		{value: "2", want: 2 * time.Second},
		{value: "0", want: 0},
		{value: "-5", want: 0},
		{value: "120", want: 120 * time.Second},
		{value: now.Add(3 * time.Second).Format(http.TimeFormat), want: 3 * time.Second},
		{value: now.Add(-3 * time.Second).Format(http.TimeFormat), want: 0},
		{value: "not-a-number", want: 0},
	}
	for _, tc := range cases {
		if got := parseRetryAfter(tc.value, now); got != tc.want {
			t.Fatalf("parseRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

var errTransportBoom = errors.New("connection reset by peer")

func TestReadRangeRetriesTransportErrors(t *testing.T) {
	tr := &scriptedTransport{fn: func(attempt int, req *http.Request) (*http.Response, error) {
		if attempt == 1 {
			return nil, errTransportBoom
		}
		if got := req.Header.Get("Range"); got != "bytes=0-65535" {
			t.Errorf("attempt %d Range = %q, want the original range", attempt, got)
		}
		return response(http.StatusPartialContent, "payload", map[string]string{"Content-Range": "bytes 0-6/7"}), nil
	}}
	c := newScriptedClient(t, tr)

	body, total, err := c.ReadRange(context.Background(), "dir/a.jpg", 0, headProbeBytesForTest)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if string(body) != "payload" || total != 7 {
		t.Fatalf("ReadRange = (%q, %d)", body, total)
	}
	if got := tr.count(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
}

// headProbeBytesForTest mirrors the scanner's head probe size.
const headProbeBytesForTest = 65536

func TestReadRangeGivesUpAfterMaxAttempts(t *testing.T) {
	tr := &scriptedTransport{fn: func(int, *http.Request) (*http.Response, error) {
		return response(http.StatusInternalServerError, "kaboom", nil), nil
	}}
	c := newScriptedClient(t, tr)

	_, _, err := c.ReadRange(context.Background(), "dir/a.jpg", 0, 1024)
	if err == nil {
		t.Fatal("ReadRange returned no error for a permanent 500")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v, want the 500 status", err)
	}
	if got := tr.count(); got != 3 {
		t.Fatalf("attempts = %d, want 3 (the configured cap)", got)
	}
}

func TestRetryStopsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tr := &scriptedTransport{fn: func(int, *http.Request) (*http.Response, error) {
		cancel()
		return response(http.StatusServiceUnavailable, "busy", nil), nil
	}}
	c := newScriptedClient(t, tr)

	start := time.Now()
	_, err := c.ListDir(ctx, "dir")
	if err == nil {
		t.Fatal("ListDir returned no error after cancellation")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled retry took %v", elapsed)
	}
	if got := tr.count(); got > 3 {
		t.Fatalf("attempts = %d, want <= 3", got)
	}
}

// TestWritesAreNotRetried guards the non-idempotent half of the client: a PUT
// body cannot be replayed, so a 5xx must surface immediately.
func TestWritesAreNotRetried(t *testing.T) {
	tr := &scriptedTransport{fn: func(int, *http.Request) (*http.Response, error) {
		return response(http.StatusInternalServerError, "disk full", nil), nil
	}}
	c := newScriptedClient(t, tr)

	if err := c.PutStream(context.Background(), "dir/a.jpg", strings.NewReader("x"), 1, "image/jpeg"); err == nil {
		t.Fatal("PutStream returned no error")
	}
	if got := tr.count(); got != 1 {
		t.Fatalf("PUT attempts = %d, want 1", got)
	}

	tr2 := &scriptedTransport{fn: func(int, *http.Request) (*http.Response, error) {
		return response(http.StatusServiceUnavailable, "busy", nil), nil
	}}
	c2 := newScriptedClient(t, tr2)
	if err := c2.DeleteFile(context.Background(), "dir/a.jpg"); err == nil {
		t.Fatal("DeleteFile returned no error")
	}
	if got := tr2.count(); got != 1 {
		t.Fatalf("DELETE attempts = %d, want 1", got)
	}
}

// TestRetryPolicyClamps keeps a misconfigured policy from hammering the host.
func TestRetryPolicyClamps(t *testing.T) {
	c, err := NewClient("http://webdav.test", "", "", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if got := c.RetryPolicy().MaxAttempts; got != defaultRetryMaxAttempts {
		t.Fatalf("default MaxAttempts = %d, want %d", got, defaultRetryMaxAttempts)
	}

	c.SetRetryPolicy(RetryPolicy{MaxAttempts: 0})
	if got := c.RetryPolicy().MaxAttempts; got != 1 {
		t.Fatalf("MaxAttempts(0) = %d, want 1", got)
	}
	c.SetRetryPolicy(RetryPolicy{MaxAttempts: 99})
	if got := c.RetryPolicy().MaxAttempts; got != maxRetryMaxAttempts {
		t.Fatalf("MaxAttempts(99) = %d, want %d", got, maxRetryMaxAttempts)
	}
	c.SetRetryPolicy(RetryPolicy{MaxAttempts: 3, BaseDelay: -1, MaxDelay: -1})
	if pol := c.RetryPolicy(); pol.BaseDelay != defaultRetryBaseDelay || pol.MaxDelay != defaultRetryMaxDelay {
		t.Fatalf("negative delays = %+v, want defaults", pol)
	}
}
