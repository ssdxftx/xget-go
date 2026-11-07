// Regression tests for the ninth verification round (v3.0.8): forwarding the
// client's Accept header (official #359) makes npm and PyPI answer with their
// negotiated representations, whose media types the rewrite gate did not
// recognise — every tarball/file URL then bypassed this instance.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// An abbreviated (corgi) packument — what `npm install` requests by default —
// must be rewritten like a full packument.
func TestNpmAbbreviatedPackumentIsRewritten(t *testing.T) {
	const upstreamBody = `{"name":"demo","dist-tags":{"latest":"1.0.0"},` +
		`"versions":{"1.0.0":{"dist":{"tarball":"https://registry.npmjs.org/demo/-/demo-1.0.0.tgz"}}}}`

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.npm.install-v1+json")
		_, _ = io.WriteString(w, upstreamBody)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "npm", up.URL)

	rec := doGet(h, "/npm/demo", map[string]string{
		"Accept": "application/vnd.npm.install-v1+json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "registry.npmjs.org") {
		t.Fatalf("abbreviated packument not rewritten: %s", body)
	}
	if !strings.Contains(body, "/npm/demo/-/demo-1.0.0.tgz") {
		t.Fatalf("tarball URL not rewritten through this instance: %s", body)
	}
	if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(len(body)); got != want {
		t.Fatalf("Content-Length = %q, want %q", got, want)
	}
}

// A PEP 691 JSON index (what pip requests by default) must be rewritten like
// the HTML index, and it stays origin-bound (no-store).
func TestPyPIJSONIndexIsRewritten(t *testing.T) {
	const upstreamBody = `{"meta":{"api-version":"1.0"},"files":[` +
		`{"filename":"demo-1.0.0.tar.gz","url":"https://files.pythonhosted.org/packages/aa/bb/demo-1.0.0.tar.gz"}]}`

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+json")
		_, _ = io.WriteString(w, upstreamBody)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "pypi", up.URL)

	rec := doGet(h, "/pypi/simple/demo/", map[string]string{
		"Accept": "application/vnd.pypi.simple.v1+json",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "files.pythonhosted.org") {
		t.Fatalf("PEP 691 index not rewritten: %s", body)
	}
	if !strings.Contains(body, "/pypi/files/packages/aa/bb/demo-1.0.0.tar.gz") {
		t.Fatalf("file URL not rewritten through this instance: %s", body)
	}
	// The rewritten body embeds this instance's origin, so it must not be
	// stored or shared (hasOriginBoundRewrite → bypass).
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

// The rewrite gate must recognise negotiated media types, including their
// parameters, and keep ignoring non-textual ones.
func TestShouldRewriteNegotiatedMediaTypes(t *testing.T) {
	cases := []struct {
		platform    string
		path        string
		contentType string
		want        bool
	}{
		{"npm", "/npm/express", "application/json", true},
		{"npm", "/npm/express", "application/vnd.npm.install-v1+json", true},
		{"npm", "/npm/express", "application/vnd.npm.install-v1+json; charset=utf-8", true},
		{"npm", "/npm/express", "application/octet-stream", false},
		{"npm", "/npm/express", "text/html", false},
		{"pypi", "/pypi/simple/demo/", "text/html", true},
		{"pypi", "/pypi/simple/demo/", "text/html; charset=utf-8", true},
		{"pypi", "/pypi/simple/demo/", "application/vnd.pypi.simple.v1+json", true},
		{"pypi", "/pypi/simple/demo/", "application/vnd.pypi.simple.v1+html", true},
		{"pypi", "/pypi/simple/demo/", "application/json", true},
		{"pypi", "/pypi/simple/demo/", "application/octet-stream", false},
		// The legacy JSON API must stay untouched (and cacheable), like the
		// official gate: only the simple index carries file URLs.
		{"pypi", "/pypi/pypi/requests/json", "application/json", false},
		{"pypi", "/pypi/pypi/requests/json", "application/vnd.pypi.simple.v1+json", false},
		{"flathub", "/flathub/repo/demo.flatpakrepo", "text/plain", true},
		{"crates", "/crates/demo", "application/json", false},
	}
	for _, tc := range cases {
		if got := shouldRewriteTextResponse(tc.platform, tc.path, tc.contentType); got != tc.want {
			t.Errorf("shouldRewriteTextResponse(%q, %q, %q) = %v, want %v",
				tc.platform, tc.path, tc.contentType, got, tc.want)
		}
	}
}

// The legacy PyPI JSON API (/pypi/pypi/<pkg>/json) answers with a plain
// application/json document that the official gate leaves untouched and
// cacheable for CACHE_DURATION. Widening the rewrite to it would both change
// the body and downgrade it to no-store (hasOriginBoundRewrite), so it must
// stay out of the negotiated-type widening.
func TestPyPIJSONAPIStaysUnrewrittenAndCacheable(t *testing.T) {
	const upstreamBody = `{"info":{"name":"demo"},"urls":[` +
		`{"url":"https://files.pythonhosted.org/packages/aa/demo-1.0.0.tar.gz"}]}`

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, upstreamBody)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "pypi", up.URL)

	rec := doGet(h, "/pypi/pypi/demo/json", map[string]string{"Accept": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "files.pythonhosted.org") {
		t.Fatalf("legacy JSON API must not be rewritten: %s", rec.Body.String())
	}
	const wantCC = "public, max-age=0, s-maxage=300, must-revalidate"
	if cc := rec.Header().Get("Cache-Control"); cc != wantCC {
		t.Fatalf("Cache-Control = %q, want %q", cc, wantCC)
	}

	// ...and it must still be served from the disk cache.
	rec2 := doGet(h, "/pypi/pypi/demo/json", map[string]string{"Accept": "application/json"})
	if m := rec2.Header().Get("X-Performance-Metrics"); !strings.Contains(m, "cache_hit") {
		t.Fatalf("second request not served from cache: %s", m)
	}
}
