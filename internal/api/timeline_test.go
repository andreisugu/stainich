package api

import "testing"

// TestBucketDurationKeepsTheDtoShape pins the two paths the timeline takes: the
// shared constant for a still, and the formatted string for a video.
func TestBucketDurationKeepsTheDtoShape(t *testing.T) {
	zero := int64(0)
	negative := int64(-5)
	for _, testCase := range []struct {
		name string
		ms   *int64
		want string
	}{
		{"nil", nil, "0:00:00.00000"},
		{"zero", &zero, "0:00:00.00000"},
		{"negative", &negative, "0:00:00.00000"},
	} {
		if got := bucketDuration(testCase.ms); got != testCase.want {
			t.Fatalf("bucketDuration(%s) = %q, want %q", testCase.name, got, testCase.want)
		}
		if got := bucketDuration(testCase.ms); got != w5ZeroDuration {
			t.Fatalf("bucketDuration(%s) = %q, want the shared constant", testCase.name, got)
		}
	}

	for _, testCase := range []struct {
		ms   int64
		want string
	}{
		{1500, "0:00:01.50000"},
		{65_000, "0:01:05.00000"},
		{3_723_456, "1:02:03.45600"},
	} {
		ms := testCase.ms
		if got := bucketDuration(&ms); got != testCase.want {
			t.Fatalf("bucketDuration(%d) = %q, want %q", testCase.ms, got, testCase.want)
		}
	}
}
