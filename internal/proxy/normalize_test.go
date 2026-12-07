// Tests for request-path normalization: the Workers runtime removes single-dot
// segments before the official handler runs, while ".." stays a validation
// failure (documented safer deviation).
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"io"
	"net/http"
	"testing"
)

func TestDotSegmentsAreNormalizedBeforeRouting(t *testing.T) {
	var gotPath string
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	rec := doGet(h, "/gist/./x", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotPath != "/x" {
		t.Fatalf("upstream path = %q, want %q", gotPath, "/x")
	}
}

// A dot segment must not be able to shift the platform prefix resolution, and
// traversal attempts are still rejected outright.
func TestDotSegmentNormalizationKeepsSafety(t *testing.T) {
	cases := []struct {
		target string
		want   int
	}{
		{"/gist/./../etc/passwd", http.StatusBadRequest},
		{"/gist/../etc/passwd", http.StatusBadRequest},
		{"/gist/a/../b", http.StatusBadRequest},
	}
	h := testHandler(t, http.NewServeMux())
	for _, tc := range cases {
		if rec := doGet(h, tc.target, nil); rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.target, rec.Code, tc.want)
		}
	}
}

func TestDropDotSegments(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/", "/"},
		{"/.", "/"},
		{"/./", "/"},
		{"/a/./b", "/a/b"},
		{"/a/b/.", "/a/b/"}, // trailing single-dot keeps the slash (WHATWG)
		{"/a/b/.//", "/a/b//"},
		{"/a/././b", "/a/b"},
		{"/a/%2e/b", "/a/b"},    // percent-encoded single dot
		{"/a/%2E/b", "/a/b"},    // ... case-insensitive
		{"/a/%2e", "/a/"},       // trailing encoded single dot
		{"/gh/a\\b", "/gh/a/b"}, // literal backslash is a separator
		{"/gh\\a\\b", "/gh/a/b"},
		{"/a/b", "/a/b"},
		{"/a//b", "/a//b"},   // empty segments are preserved (WHATWG keeps them)
		{"/a/..b", "/a/..b"}, // not a dot segment
		{"/a/../b", "/a/../b"},
		{"/a/%2e%2e/b", "/a/%2e%2e/b"}, // double dot kept for 400 rejection
	}
	for _, tc := range cases {
		if got := dropDotSegments(tc.in); got != tc.want {
			t.Errorf("dropDotSegments(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
