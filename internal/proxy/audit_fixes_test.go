// Regression tests for the eighth audit round (v3.0.8):
// Accept forwarding, encoding-bucketed cache, Docker retry fail-closed,
// /v2/auth timeouts and the Range spool abort path.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"xget/internal/cache"
)

// 1. The standard (non-protocol) profile must forward the client's Accept
// header — the official createFetchOptions does so explicitly, and npm/pip
// rely on it to select the abbreviated packument / PEP 691 index.
func TestStandardRequestForwardsAccept(t *testing.T) {
	var got string
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok")
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	const accept = "application/vnd.npm.install-v1+json"
	if rec := doGet(h, "/gist/x", map[string]string{"Accept": accept}); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got != accept {
		t.Fatalf("upstream Accept = %q, want %q", got, accept)
	}
}

// 2. A browser-shaped request (Accept-Encoding present, upstream compresses)
// must still hit the disk cache: compressed representations are stored in the
// "encoded" bucket instead of being dropped.
func TestBrowserAcceptEncodingHitsCache(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		body := gzipString("hello")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	browser := map[string]string{"Accept-Encoding": "gzip, deflate, br"}
	first := doGet(h, "/gist/browser.txt", browser)
	second := doGet(h, "/gist/browser.txt", browser)

	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("upstream hits = %d, want 1 (second browser request must hit the cache)", hits)
	}
	for i, rec := range []*httptest.ResponseRecorder{first, second} {
		if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
			t.Fatalf("response %d encoding = %q, want gzip", i, enc)
		}
	}
	if m := second.Header().Get("X-Performance-Metrics"); !strings.Contains(m, "cache_hit") {
		t.Fatalf("second request metrics = %q, want cache_hit", m)
	}
	// The cached bytes must still be a valid gzip stream.
	zr, err := gzip.NewReader(bytes.NewReader(second.Body.Bytes()))
	if err != nil {
		t.Fatalf("cached body is not gzip: %v", err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != "hello" {
		t.Fatalf("cached body decodes to %q", plain)
	}
}

// 3. A compressed entry must never be served to a client that did not accept
// that coding: the identity client refetches and lands in the identity bucket.
func TestCompressedEntryNotServedToIdentityClient(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			body := gzipString("compressed")
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		_, _ = io.WriteString(w, "plain")
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	if rec := doGet(h, "/gist/f.txt", map[string]string{"Accept-Encoding": "gzip"}); rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("prime encoding = %q", rec.Header().Get("Content-Encoding"))
	}
	identity := doGet(h, "/gist/f.txt", map[string]string{"Accept-Encoding": "identity"})
	if enc := identity.Header().Get("Content-Encoding"); enc != "" || identity.Body.String() != "plain" {
		t.Fatalf("identity client got encoding=%q body=%q", enc, identity.Body.String())
	}
	mu.Lock()
	if hits != 2 {
		mu.Unlock()
		t.Fatalf("upstream hits = %d, want 2 (identity client must not reuse the gzip entry)", hits)
	}
	mu.Unlock()

	// The gzip entry is still intact for gzip clients.
	gz := doGet(h, "/gist/f.txt", map[string]string{"Accept-Encoding": "gzip"})
	if enc := gz.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("gzip client encoding = %q, want the stored gzip entry", enc)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2 (gzip entry was overwritten by the identity fetch)", hits)
	}
}

// 4. Accept selects the representation, so it participates in the cache key:
// two different Accept values must not share one entry.
func TestCacheKeyVariesByAccept(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "accept="+r.Header.Get("Accept"))
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	a := doGet(h, "/gist/pkg", map[string]string{"Accept": "application/vnd.npm.install-v1+json"})
	b := doGet(h, "/gist/pkg", map[string]string{"Accept": "application/json"})
	if a.Body.String() == b.Body.String() {
		t.Fatalf("both Accept variants returned %q (one representation shared)", a.Body.String())
	}
	mu.Lock()
	if hits != 2 {
		mu.Unlock()
		t.Fatalf("upstream hits = %d, want 2", hits)
	}
	mu.Unlock()

	// Repeating a variant hits its own entry.
	again := doGet(h, "/gist/pkg", map[string]string{"Accept": "application/json"})
	if again.Body.String() != b.Body.String() {
		t.Fatalf("repeat body = %q, want %q", again.Body.String(), b.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 {
		t.Fatalf("upstream hits = %d, want 2 (repeat should be a cache hit)", hits)
	}
}

// 5. A Docker 401 challenge on a request whose body was streamed (over
// maxBodyBuffer) cannot be retried: the retry must fail closed with the
// synthesized challenge instead of sending a bodyless request.
func TestDockerRetryWithStreamedBodyFailsClosed(t *testing.T) {
	var mu sync.Mutex
	var bodySizes []int
	var srvURL string

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"token":"anon-token"}`)
			return
		}
		n, _ := io.Copy(io.Discard, r.Body)
		mu.Lock()
		bodySizes = append(bodySizes, int(n))
		mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+srvURL+`/token",service="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	srvURL = up.URL
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "cr-quay", up.URL)
	h.cfg.MaxRetries = 3

	payload := bytes.Repeat([]byte("A"), maxBodyBuffer+1024) // streamed, not buffered
	req := httptest.NewRequest("PUT", "/cr/quay/v2/lib/img/blobs/uploads/", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	mu.Lock()
	defer mu.Unlock()
	if len(bodySizes) != 1 {
		t.Fatalf("upstream attempts = %d (%v), want 1 (no bodyless retry)", len(bodySizes), bodySizes)
	}
	if bodySizes[0] != len(payload) {
		t.Fatalf("first attempt body = %d, want %d", bodySizes[0], len(payload))
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want the synthesized 401 challenge", rec.Code)
	}
	if realm := rec.Header().Get("WWW-Authenticate"); !strings.Contains(realm, "/cr/quay/v2/auth") {
		t.Fatalf("WWW-Authenticate = %q, want a realm pointing at this instance", realm)
	}
}

// 6. The /v2/auth login proxy must respect TIMEOUT_SECONDS like every other
// outbound registry request.
func TestDockerAuthRespectsTimeout(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "cr-quay", up.URL)
	h.cfg.TimeoutSecond = 1

	start := time.Now()
	rec := doGet(h, "/cr/quay/v2/auth", nil)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("/v2/auth took %v with TIMEOUT_SECONDS=1 (status %d)", elapsed, rec.Code)
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (official top-level catch)", rec.Code)
	}
}

// 7. A Range request whose full body exceeds the spool cap and whose upstream
// stream breaks after the status line was committed must abort the connection
// rather than end the 200 cleanly short of its Content-Length.
func TestRangeOverCapBrokenStreamAborts(t *testing.T) {
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(2<<20))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("A"), 3<<19)) // 1.5 MiB, then drop
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)
	h.cfg.CacheMaxFileMB = 1 // spool cap 1 MiB → the streaming branch is taken
	h.store = cache.Open(t.TempDir(), 16, 1)

	req := httptest.NewRequest("GET", "/gist/big.bin", nil)
	req.Header.Set("Range", "bytes=0-4")
	rec := httptest.NewRecorder()

	var aborted bool
	func() {
		defer func() {
			if rec2 := recover(); rec2 != nil {
				if rec2 != http.ErrAbortHandler {
					t.Fatalf("panic value = %v, want http.ErrAbortHandler", rec2)
				}
				aborted = true
			}
		}()
		h.ServeHTTP(rec, req)
	}()
	if !aborted {
		t.Fatalf("handler returned normally: status=%d body=%d bytes, want an aborted connection",
			rec.Code, rec.Body.Len())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("committed status = %d, want 200", rec.Code)
	}
}

// 8. A cache body file whose size drifted from its sidecar is dropped by the
// startup audit instead of being served under the recorded Content-Length.
func TestAuditDropsTruncatedBody(t *testing.T) {
	dir := t.TempDir()
	store := cache.Open(dir, 16, 8)
	key := cache.Key("https://example.com/x")
	cw := store.Begin(key, http.StatusOK, http.Header{"Content-Type": {"text/plain"}}, 60)
	if cw == nil {
		t.Fatal("Begin returned nil")
	}
	_, _ = cw.Write([]byte("0123456789"))
	cw.Commit()

	entry := store.Get(key)
	if entry == nil {
		t.Fatal("entry not stored")
	}
	// Truncate the body behind the store's back, then reopen: the audit must
	// discard the entry.
	if err := os.Truncate(entry.Body, 3); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	reopened := cache.Open(dir, 16, 8)
	if got := reopened.Get(key); got != nil {
		t.Fatalf("truncated entry survived the audit (size %d)", got.Size)
	}
}

// 10. A streamed (oversized) passthrough body must keep the client's
// Content-Length instead of being silently downgraded to chunked encoding:
// Go's Transport ignores a copied Content-Length header when req.ContentLength
// is unset, which would break upstreams that require a fixed length (git push,
// registry blob uploads).
func TestStreamedPassthroughBodyKeepsContentLength(t *testing.T) {
	var gotLen int64
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		gotLen = r.ContentLength
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	payload := bytes.Repeat([]byte("A"), maxBodyBuffer+1024) // streamed, not buffered
	req := httptest.NewRequest("POST", "/gist/repo.git/git-receive-pack", bytes.NewReader(payload))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotLen != int64(len(payload)) {
		t.Fatalf("upstream ContentLength = %d, want %d (chunked upload?)", gotLen, len(payload))
	}
}

// 11. The preflight method whitelist is recomputed from the URL only, exactly
// like the official `new Request(request.url, {method})`: header-driven protocol
// traits must not widen it, while path-driven protocol traits still do.
func TestPreflightMethodWhitelistUsesPathOnlyTraits(t *testing.T) {
	h := testHandler(t, http.NewServeMux())

	// A git-looking User-Agent must NOT make /gist: POST stays disallowed.
	req := httptest.NewRequest("OPTIONS", "/gist/x", nil)
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("User-Agent", "git/2.34.1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("header-driven git trait widened the preflight: status = %d, want 405", rec.Code)
	}

	// A path-driven protocol prefix (/ip/) still widens POST.
	req = httptest.NewRequest("OPTIONS", "/ip/openai/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("path-driven AI trait did not widen the preflight: status = %d, want 204", rec.Code)
	}
	if am := rec.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(am, "POST") {
		t.Fatalf("Access-Control-Allow-Methods = %q, want POST", am)
	}
}

// 12. The upstream error body is embedded in full, like the official
// finalizeErrorResponse's response.text(); it must not be truncated.
func TestErrorBodyIsNotTruncated(t *testing.T) {
	tail := "TAIL-MARKER-END"
	body := strings.Repeat("x", 96<<10) + tail
	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, body)
	})
	h := testHandler(t, http.NewServeMux())
	overridePlatform(t, "gist", up.URL)

	rec := doGet(h, "/gist/boom", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), tail) {
		t.Fatalf("error body was truncated at %d bytes (tail marker missing)", rec.Body.Len())
	}
}
