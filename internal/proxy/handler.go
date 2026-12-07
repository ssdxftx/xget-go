// HTTP handler: the main request flow, ported from src/app/handle-request.js,
// src/routing/resolve-target.js and src/response/finalize-response.js of the
// original project.
//
// Flow: health → protocol traits → CORS preflight → docker API probe →
// homepage redirect → validation → path normalization → platform routing →
// upstream fetch with retries → response finalization. Auth parity with the
// original: no instance-level token gate — Authorization (and every other
// credential header) is forwarded to the upstream untouched.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"xget/internal/cache"
	"xget/internal/config"
	"xget/internal/platform"
	"xget/internal/security"
)

// statusWriter remembers whether the response status has been written so the
// panic-recovery path knows if a 500 JSON contract can still be emitted.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (sw *statusWriter) WriteHeader(code int) {
	if !sw.wrote {
		sw.status = code
		sw.wrote = true
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(p []byte) (int, error) {
	if !sw.wrote {
		sw.status = http.StatusOK
		sw.wrote = true
	}
	return sw.ResponseWriter.Write(p)
}

// ReadFrom forwards to the underlying ResponseWriter so io.Copy can use its
// sendfile-friendly fast path for large proxied downloads instead of falling
// back to a 32 KiB userspace buffer.
func (sw *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if !sw.wrote {
		sw.status = http.StatusOK
		sw.wrote = true
	}
	if rf, ok := sw.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(sw.ResponseWriter, r)
}

// Flush forwards to the underlying writer so streaming responses (SSE/AI)
// reach the client as chunks arrive instead of sitting in net/http's buffer.
func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		if !sw.wrote {
			sw.status = http.StatusOK
			sw.wrote = true
		}
		f.Flush()
	}
}

// flushWriter flushes after every write. Used for streaming bodies so
// small SSE events are not delayed until the handler returns.
type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}

// streamingResponse reports whether the body is consumed incrementally by
// the client and should therefore be flushed on every write.
func streamingResponse(resp *http.Response, traits Traits) bool {
	if traits.AI || traits.HF {
		return true
	}
	return strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

// Handler serves the accelerated proxy.
type Handler struct {
	cfg          *config.Config
	client       *http.Client // follows redirects (default fetch semantics)
	dockerClient *http.Client // does NOT follow redirects (manual auth-safe follow)
	store        *cache.Store // disk cache replacing the edge cache
}

// New wires up clients with a shared tuned transport.
func New(cfg *config.Config) *Handler {
	tr := &http.Transport{
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Handler{
		cfg:          cfg,
		client:       &http.Client{Transport: tr},
		dockerClient: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		store:        cache.Open(cfg.CacheDir, cfg.CacheMaxMB, cfg.CacheMaxFileMB),
	}
}

var reV2CRStrip = regexp.MustCompile(`^/cr/([^/]+)/`)

// normalizeDockerPath ports normalizeEffectivePath: accepts /cr/<reg>/... and
// /v2/cr/<reg>/... spellings, collapsing the latter into the former with the
// /v2 segment moved after the registry name.
func normalizeDockerPath(path string) (string, int, string) {
	if !strings.HasPrefix(path, "/cr/") && !strings.HasPrefix(path, "/v2/cr/") && path != "/v2/auth" {
		return "", http.StatusBadRequest, "container registry requests must use /cr/ prefix"
	}
	effective := strings.TrimPrefix(path, "/v2")
	if strings.HasPrefix(path, "/v2/cr/") {
		effective = reV2CRStrip.ReplaceAllString(effective, `/cr/${1}/v2/`)
	}
	return effective, 0, ""
}

// methodAllowed lists the effective methods for this request shape.
func (h *Handler) methodAllowed(traits Traits) []string {
	if traits.IsProtocol() {
		return protocolMethods
	}
	return h.cfg.AllowedMethods
}

// ServeHTTP implements the full request pipeline.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mon := newPerformanceMonitor()
	start := mon.start

	// Track write state so a recovered panic can still emit the same
	// plain-text 500 the original produces via its top-level try/catch.
	sw := &statusWriter{ResponseWriter: w}
	var detected Traits // captured so the panic path mirrors the official
	// performance-header gate (protocol requests get no perf header).
	defer func() {
		if rec := recover(); rec != nil {
			// http.ErrAbortHandler is the documented way to abort a response
			// whose status line is already committed: net/http then closes the
			// connection without logging, so the client sees a reset instead of
			// a silently short body. It must not be swallowed here.
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			log.Printf("panic recovered: %v\n%s", rec, debug.Stack())
			if !sw.wrote {
				// The official top-level catch emits
				// createErrorResponse('Internal Server Error', 500)
				// WITHOUT the JSON-details flag: a plain-text body.
				security.AddCorsHeaders(sw.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
				h.emitMetrics(sw, r, detected, mon)
				security.WriteError(sw, r, "Internal Server Error", http.StatusInternalServerError, false)
			}
		}
	}()

	// Liveness probe is always open.
	if r.URL.Path == "/healthz" {
		sw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = sw.Write([]byte("ok"))
		return
	}

	v := newView(r)
	detected = Detect(v)
	traits := detected
	path := v.Path

	// Locally generated responses all carry the header set the original
	// project applies globally in handleRequest: security headers, CORS
	// (when an Origin is present, advertising the CONFIGURED method list —
	// only the preflight handler widens it) and, for non-protocol requests,
	// the performance header.
	localError := func(tr Traits, msg string, status int) {
		security.AddSecurityHeaders(sw.Header())
		security.AddCorsHeaders(sw.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
		h.emitMetrics(sw, r, tr, mon)
		security.WriteError(sw, r, msg, status, false)
	}
	// Homepage redirect mirrors Response.redirect: Location + 302, empty body.
	localRedirect := func(tr Traits, target string) {
		// Security headers reach non-protocol redirects through the
		// performance-header path upstream; protocol redirects carry CORS only.
		if !tr.IsProtocol() {
			security.AddSecurityHeaders(sw.Header())
		}
		security.AddCorsHeaders(sw.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
		h.emitMetrics(sw, r, tr, mon)
		sw.Header().Set("Location", target)
		sw.WriteHeader(http.StatusFound)
	}

	// CORS preflight.
	if r.Method == http.MethodOptions && r.Header.Get("Origin") != "" &&
		r.Header.Get("Access-Control-Request-Method") != "" {
		requested := r.Header.Get("Access-Control-Request-Method")
		// The official preflight recomputes the method whitelist from a
		// synthetic Request built from the URL only (no headers), so header-
		// driven protocol detection (Git User-Agent, Docker Accept, ...) must
		// not widen the list. Path/query-only detection is reproduced here;
		// the real traits still gate the performance header below.
		preflightTraits := Detect(&view{Path: v.Path, Query: v.Query})
		allowed := h.methodAllowed(preflightTraits)
		if !methodAllowed(requested, allowed) {
			localError(traits, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		hdr := http.Header{}
		if !security.AddCorsHeaders(hdr, r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods) {
			localError(traits, "Origin not allowed", http.StatusForbidden)
			return
		}
		// The preflight handler is the ONLY place the widened protocol
		// method list is advertised (mirrors the official override).
		hdr.Set("Access-Control-Allow-Methods", joinMethods(allowed))
		hdr.Set("Access-Control-Max-Age", "86400")
		security.AddSecurityHeaders(hdr)
		for k, vv := range hdr {
			for _, val := range vv {
				sw.Header().Add(k, val)
			}
		}
		h.emitMetrics(sw, r, traits, mon)
		sw.WriteHeader(http.StatusNoContent)
		return
	}

	// Docker registry API version probe.
	if traits.Docker && (path == "/v2" || path == "/v2/") {
		sw.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
		sw.Header().Set("Content-Type", "application/json")
		security.AddSecurityHeaders(sw.Header())
		security.AddCorsHeaders(sw.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
		sw.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = sw.Write([]byte("{}"))
		}
		return
	}

	// Bare root → homepage.
	if path == "/" || path == "" {
		localRedirect(traits, h.cfg.HomepageURL)
		return
	}

	// Validation.
	if status, msg := Validate(r, v, traits, h.cfg); status != 0 {
		localError(traits, msg, status)
		return
	}

	// Docker path normalization.
	effectivePath := path
	if traits.Docker {
		normalized, status, msg := normalizeDockerPath(path)
		if status != 0 {
			localError(traits, msg, status)
			return
		}
		effectivePath = normalized

		// The /v2/auth login proxy negotiates registry credentials
		// for private repositories (full docker login chain).
		if path == "/v2/auth" || reCRAuthPath.MatchString(path) {
			h.handleDockerAuth(sw, r, path, traits, localError)
			log.Printf("%s %s%s → docker-auth", clientIP(r), r.Method, r.URL.RequestURI())
			return
		}
	}

	// Platform routing.
	key, ok := platform.Resolve(effectivePath)
	if !ok {
		localRedirect(traits, h.cfg.HomepageURL)
		return
	}
	platformPath := platform.PlatformPath(key)
	if effectivePath == platformPath || effectivePath == platformPath+"/" {
		localRedirect(traits, h.cfg.HomepageURL)
		return
	}

	transformed := platform.TransformPath(effectivePath, key)
	if platform.IsContainer(key) {
		transformed = platform.NormalizeRegistryApiPath(key, transformed)
	}

	targetURL := platform.Catalog[key] + transformed
	if q := r.URL.RawQuery; q != "" {
		targetURL += "?" + q
	}

	// Authorization is forwarded to the upstream as-is (parity with the
	// original createFetchOptions): it carries UPSTREAM credentials (GitHub
	// PAT, HF token, registry basic auth), never an instance token — this
	// proxy has none.

	// Protocol requests (git/LFS/docker/AI/HF) and non-GET/HEAD pass headers raw.
	passthrough := traits.IsProtocol() || (r.Method != http.MethodGet && r.Method != http.MethodHead)

	// Cache policy and lookup (port of tryReadCachedResponse: protocol
	// requests, sensitive headers and non-GET/HEAD never touch the cache).
	sensitive := r.Header.Get("Authorization") != "" ||
		r.Header.Get("Cookie") != "" ||
		r.Header.Get("Proxy-Authorization") != ""
	canUseCache := r.Method == http.MethodGet || r.Method == http.MethodHead
	policy := resolveCachePolicy(canUseCache, sensitive, traits, key, effectivePath, targetURL, h.cfg.CacheTTL)

	// Origin-bound rewrites (npm metadata, flathub .flatpakref) embed the
	// requesting origin into the cached body, so the cache key is derived
	// from cacheTargetUrl with a __xget_origin marker (port of
	// shouldVaryCacheByOrigin + cacheTargetUrl). The upstream URL itself
	// stays clean.
	cacheBase := targetURL
	if !traits.IsProtocol() && shouldVaryCacheByOrigin(key, effectivePath) {
		sep := "?"
		if strings.Contains(cacheBase, "?") {
			sep = "&"
		}
		cacheBase += sep + "__xget_origin=" + url.QueryEscape(requestOrigin(r))
	}
	// Accept selects the representation for npm (abbreviated vs full
	// packument) and PyPI (PEP 691 JSON vs HTML), so it participates in the
	// cache key exactly like __xget_origin does.
	if !traits.IsProtocol() {
		if accept := joinedHeader(r, "Accept"); accept != "" {
			cacheBase += "\x00accept=" + accept
		}
	}
	slot := newCacheSlot(cacheBase)
	// The coding class the request asks upstream for decides which bucket the
	// cached representation lives in (see cacheSlot).
	encoding := negotiateEncoding(r, key, targetURL)

	// Cache lookup: GET only — the original's allowCacheApi is GET-only,
	// so HEAD always fetches fresh from the upstream (port of
	// tryReadCachedResponse: protocol requests, sensitive headers and
	// non-GET/HEAD never touch the cache).
	if policy.Cacheable && r.Method == http.MethodGet && h.serveCacheHit(sw, r, slot, encoding, key, traits, mon) {
		return
	}
	cacheStatus := string(policy.Mode) // edge→edge / bypass / private

	up := h.fetchUpstream(r, v, targetURL, traits, passthrough, key, effectivePath, mon)
	h.finalize(sw, r, up, v, traits, passthrough, key, effectivePath, targetURL, slot, policy, cacheStatus, start, mon)

	log.Printf("%s %s%s → %s [%s] status=%d attempts=%d fetch_ms=%.1f total_ms=%.1f cache=%s",
		clientIP(r), r.Method, r.URL.RequestURI(), targetURL, keyOrDash(key),
		up.resp.StatusCode, up.attempts, up.fetchMs,
		float64(time.Since(start).Microseconds())/1000.0, cacheStatus)
}

// cacheSlot holds the two encoding-bucketed cache keys of one request. A
// response stored with a Content-Encoding lands in the "encoded" bucket and is
// only ever served to a client that accepts that coding
// (cacheEntryEncodingAcceptable); identity representations live in the
// "identity" bucket and are acceptable to every client. Bucketing keeps a
// compressed entry from being overwritten by an identity fetch of the same URL
// (and vice versa) while still allowing both populations to hit the cache.
type cacheSlot struct {
	idKey  string
	encKey string
}

func newCacheSlot(base string) cacheSlot {
	return cacheSlot{
		idKey:  cache.Key(base + "\x00ae=identity"),
		encKey: cache.Key(base + "\x00ae=encoded"),
	}
}

// keyFor returns the bucket a response with the given Content-Encoding belongs
// to.
func (s cacheSlot) keyFor(contentEncoding string) string {
	if isIdentityEncoding(contentEncoding) {
		return s.idKey
	}
	return s.encKey
}

// readKeys lists the buckets to probe for this request, most specific first.
func (s cacheSlot) readKeys(negotiatedEncoding string) []string {
	if isIdentityEncoding(negotiatedEncoding) {
		return []string{s.idKey}
	}
	return []string{s.encKey, s.idKey}
}

// serveCacheHit answers the request from the disk cache when a usable entry
// exists and reports whether the response was written.
func (h *Handler) serveCacheHit(w http.ResponseWriter, r *http.Request, slot cacheSlot, encoding, key string, traits Traits, mon *performanceMonitor) bool {
	for _, cacheKey := range slot.readKeys(encoding) {
		entry := h.store.Get(cacheKey)
		if entry == nil || responseVaryBypassesCache(entry.Header) ||
			!cacheEntryEncodingAcceptable(entry, r) {
			continue
		}
		// Byte-range slicing is only valid for identity-encoded bodies. A
		// compressed entry must not be sliced, so fall through to the next
		// bucket (or a fresh upstream fetch).
		if r.Header.Get("Range") != "" && !cacheEntrySliceable(entry) {
			continue
		}
		hitMark := "cache_hit"
		if r.Header.Get("Range") != "" {
			// A Range request served from a full cached entry mirrors the
			// official cache_hit_full_content mark.
			hitMark = "cache_hit_full_content"
		}
		if h.serveFromCache(w, r, entry, mon, hitMark, false, traits) {
			log.Printf("%s %s%s ← cache [%s] status=%d size=%d",
				clientIP(r), r.Method, r.URL.RequestURI(), keyOrDash(key), entry.Status, entry.Size)
			return true
		}
		// The entry vanished between Get and open: try the next bucket, then
		// fall through to a fresh upstream fetch instead of surfacing a 502.
		// The official flow logs this as "Cache API unavailable".
		log.Printf("%s %s%s: cached body unreadable, refetching upstream [%s]",
			clientIP(r), r.Method, r.URL.RequestURI(), keyOrDash(key))
	}
	return false
}

// finalize writes the upstream (or locally generated) response to the client,
// port of finalizeResponse: error wrapping (with the private-repository hint
// for bare docker 401s), text rewriting (pypi/npm/flathub), hop-by-hop
// stripping, cache-policy Cache-Control headers, disk-cache tee, security +
// CORS + performance headers and streaming.
func (h *Handler) finalize(w http.ResponseWriter, r *http.Request, up *upstreamResult, v *view, traits Traits, passthrough bool, key, effectivePath, targetURL string, slot cacheSlot, policy CachePolicy, cacheStatus string, start time.Time, mon *performanceMonitor) {
	resp := up.resp
	defer func() {
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
	}()

	// Error wrapping: port of finalizeErrorResponse. The official gate is
	// "not ok" (anything outside 2xx — the extra 206 check there is
	// redundant because 206 is already ok). Docker 401s get the
	// private-repository hint unless the registry already answered with
	// its own JSON UNAUTHORIZED error (official isCustomError branch);
	// 401s WITH a WWW-Authenticate challenge (our synthesized
	// responseUnauthorized) pass through untouched. Git/LFS/AI/HF errors
	// pass through untouched. Everything else — standard platforms AND
	// docker non-401 errors (404/429/5xx/...) alike — gets the JSON
	// error contract with the status preserved.
	// 304 has no body and cannot carry the JSON contract, so it passes through
	// untouched (the official Fetch Response constructor rejects a 304 body).
	if !up.local && resp.StatusCode != http.StatusNotModified &&
		!(resp.StatusCode >= 200 && resp.StatusCode < 300) {
		switch {
		case traits.Docker && resp.StatusCode == http.StatusUnauthorized:
			if resp.Header.Get("WWW-Authenticate") == "" {
				text, decoded := readErrorBody(resp)
				resp.Body.Close() // fully consumed to EOF
				if resp.Header.Get("Content-Type") == "application/json" &&
					strings.Contains(text, "UNAUTHORIZED") {
					// Registry's own JSON error: relay a valid (decoded) body.
					resp.Body = io.NopCloser(strings.NewReader(text))
					if decoded {
						resp.Header.Del("Content-Encoding")
					}
					resp.Header.Set("Content-Length", strconv.Itoa(len(text)))
				} else {
					resp = security.BuildErrorResponse(
						fmt.Sprintf("Authentication required for this container registry resource. This may be a private repository. Original error: %s", text),
						resp.StatusCode, true)
					up.local = true
				}
			}
		case traits.Git || traits.GitLFS || traits.AI || traits.HF:
			// Protocol errors relay raw (official early return).
		default:
			text, _ := readErrorBody(resp)
			resp.Body.Close()
			resp = security.BuildErrorResponse(
				fmt.Sprintf("Upstream server error (%d): %s", resp.StatusCode, text),
				resp.StatusCode, true)
			up.local = true
		}
	}

	hdr := w.Header()
	if up.local {
		for k, vv := range resp.Header {
			for _, val := range vv {
				hdr.Add(k, val)
			}
		}
	} else {
		for k, vv := range resp.Header {
			if hopResponseHeaders[strings.ToLower(k)] {
				continue
			}
			for _, val := range vv {
				hdr.Add(k, val)
			}
		}
		if resp.Uncompressed {
			hdr.Del("Content-Encoding")
			hdr.Del("Content-Length")
		}
	}

	// HEAD responses without Content-Length get a Range probe backfill
	// (port of the HEAD fallback in executeFetch). The probe targets the exact
	// upstream URL the main request used, so dot-segment normalization and
	// registry path rewriting cannot make it drift onto a different resource.
	if r.Method == http.MethodHead && !up.local && resp.StatusCode >= 200 &&
		resp.StatusCode < 300 && resp.Header.Get("Content-Length") == "" {
		probeClient := h.client
		if traits.Docker {
			// Registries use manual redirect handling upstream; the HEAD probe
			// inherits the same redirect mode as the original Docker fetch.
			probeClient = h.dockerClient
		}
		hdr.Del("Content-Length")
		if cl := h.probeHEADContentLength(r.Context(), probeClient, targetURL, buildHeaders(r, v, passthrough, targetURL, traits, key), up.deadline); cl != "" {
			hdr.Set("Content-Length", cl)
		}
	}

	// Text rewriting keeps follow-up requests flowing through this
	// instance (port of the finalizeSuccessfulResponse rewriters, which
	// run for every ok (2xx) response).
	var bodySrc io.Reader = resp.Body
	originBoundRewrite := false
	rewriteCandidate := !traits.IsProtocol() &&
		resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		shouldRewriteTextResponse(key, effectivePath, resp.Header.Get("Content-Type"))
	if rewriteCandidate && r.Method == http.MethodGet {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, rewriteMaxBytes+1))
		if readErr != nil {
			// The upstream stream broke mid-body. Returning the partial
			// content would silently truncate a metadata/index response, so
			// mirror the official top-level catch with a plain-text 500.
			resp.Body.Close()
			clear(hdr)
			security.AddSecurityHeaders(hdr)
			security.AddCorsHeaders(hdr, r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
			h.emitMetrics(w, r, traits, mon)
			security.WriteError(w, r, "Internal Server Error", http.StatusInternalServerError, false)
			return
		}
		if len(raw) <= rewriteMaxBytes {
			rewritten := rewriteTextResponse(key, effectivePath, string(raw), requestOrigin(r))
			bodySrc = strings.NewReader(rewritten)
			hdr.Set("Content-Length", strconv.Itoa(len(rewritten)))
			hdr.Del("Content-Encoding") // identity was requested upstream
			originBoundRewrite = key == "pypi"
		} else {
			bodySrc = io.MultiReader(bytes.NewReader(raw), resp.Body)
		}
	} else if rewriteCandidate && key == "pypi" {
		// HEAD on a rewritable PyPI index: the official flow still runs the
		// rewrite (the empty HEAD body becomes ""), which marks the response
		// host-bound and downgrades it to no-store. Mirror that policy
		// decision while keeping the real Content-Length from the probe.
		originBoundRewrite = true
	}

	// Cache-policy headers + disk-cache write (port of finalizeSuccessfulResponse:
	// the whole block only runs for ok responses). A pypi rewrite binds the
	// body to this instance's origin, so the policy downgrades to bypass
	// (hasOriginBoundRewrite upstream).
	var cacheWriter *cache.Writer
	var cacheEntryKey string
	if !traits.IsProtocol() && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		// A sensitive request keeps its private policy even when the PyPI
		// body is origin-bound; only downgrade a cacheable policy to bypass.
		if originBoundRewrite && policy.Mode != CachePrivate {
			policy = CachePolicy{Mode: CacheBypass, NoStore: true}
			cacheStatus = string(policy.Mode)
		}
		respPolicy := resolveResponseCachePolicy(policy, resp.Header)
		hdr.Set("Cache-Control", respPolicy.CacheControlValue())
		if respPolicy.PrivateOnly {
			if vary := hdr.Get("Vary"); vary != "" {
				hdr.Set("Vary", vary+", Authorization, Cookie")
			} else {
				hdr.Set("Vary", "Authorization, Cookie")
			}
		}
		if resp.StatusCode == http.StatusOK && r.Method == http.MethodGet && respPolicy.Cacheable {
			// The entry is filed under the bucket matching the representation
			// actually stored, so a gzip/br body is only ever served to a
			// client that accepts that coding (see cacheSlot).
			cacheEntryKey = slot.keyFor(hdr.Get("Content-Encoding"))
			cacheWriter = h.store.Begin(cacheEntryKey, resp.StatusCode, hdr, respPolicy.EdgeTTL)
		}
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Accept-Ranges", "bytes")
		security.AddSecurityHeaders(hdr)
	}

	// 304 has no body and skips the 2xx cache-policy block; upstream still
	// applies the security header set to non-protocol responses.
	if !traits.IsProtocol() && resp.StatusCode == http.StatusNotModified {
		security.AddSecurityHeaders(hdr)
	}

	// Range request answered with a full 200: the official implementation
	// caches the complete body and re-matches with the Range header so the
	// edge returns 206. Port that by spooling the body while teeing it into
	// the cache, then serving the slice from the stored entry. When the entry
	// could not be stored (per-file cap or IO error), replay the spooled full
	// body as the original 200.
	if r.Header.Get("Range") != "" && resp.StatusCode == http.StatusOK && cacheWriter != nil {
		if h.serveRangeAfterFullCache(w, r, bodySrc, cacheWriter, cacheEntryKey, traits, mon) {
			return
		}
	}

	security.AddCorsHeaders(hdr, r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
	h.emitMetrics(w, r, traits, mon)

	w.WriteHeader(resp.StatusCode)
	var copyErr error
	if r.Method != http.MethodHead && bodySrc != nil {
		dst := io.Writer(w)
		if cacheWriter != nil {
			dst = io.MultiWriter(w, cacheWriter)
		}
		// Streaming bodies (SSE / AI inference) must be flushed as they
		// arrive; otherwise net/http buffers small events until the whole
		// response completes.
		if f, ok := w.(http.Flusher); ok && streamingResponse(resp, traits) {
			if cacheWriter != nil {
				dst = io.MultiWriter(&flushWriter{w: w, f: f}, cacheWriter)
			} else {
				dst = &flushWriter{w: w, f: f}
			}
		}
		_, copyErr = io.Copy(dst, bodySrc)
	}
	if copyErr != nil {
		cacheWriter.Abort() // client vanished: don't keep a partial file
	} else {
		cacheWriter.Commit()
	}
}

// serveRangeAfterFullCache ports the range_cache_hit_after_full_cache branch
// of finalizeSuccessfulResponse: a Range request whose upstream answered 200
// stores the full body and re-reads it through the Range header. The body is
// spooled to a temp file so an over-cap cache entry can still be replayed in
// full. Returns false only when spooling could not start (body untouched).
func (h *Handler) serveRangeAfterFullCache(w http.ResponseWriter, r *http.Request, body io.Reader, cw *cache.Writer, cacheKey string, traits Traits, mon *performanceMonitor) bool {
	// Bound the spool: a Range request against an upstream that ignores Range
	// must not be able to fill the temp filesystem with the whole resource.
	spoolCap := int64(h.cfg.CacheMaxFileMB) << 20
	if spoolCap <= 0 || spoolCap > 64<<20 {
		spoolCap = 64 << 20
	}

	tmp, err := os.CreateTemp("", "xget-range-*")
	if err != nil {
		return false
	}
	name := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}()

	limited := &io.LimitedReader{R: body, N: spoolCap + 1}
	n, copyErr := io.Copy(io.MultiWriter(tmp, cw), limited)
	overCap := n > spoolCap
	if overCap || copyErr != nil {
		cw.Abort()
	} else {
		cw.Commit()
	}

	// A broken upstream stream is unrecoverable whether or not the spool also
	// ran past its cap: only a prefix of the body was read, so the complete
	// 200 the client was promised can never be produced. Mirror the rewrite
	// path's plain-text 500 instead of replaying a truncated body under the
	// upstream's full Content-Length.
	if copyErr != nil {
		clear(w.Header())
		security.AddSecurityHeaders(w.Header())
		security.AddCorsHeaders(w.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
		h.emitMetrics(w, r, traits, mon)
		security.WriteError(w, r, "Internal Server Error", http.StatusInternalServerError, false)
		return true
	}

	if !overCap {
		if entry := h.store.Get(cacheKey); entry != nil && cacheEntrySliceable(entry) {
			if h.serveFromCache(w, r, entry, mon, "range_cache_hit_after_full_cache", true, traits) {
				return true
			}
			// Entry vanished between Get and open: replay the spool below.
		}
	}

	if overCap {
		// Only the prefix was spooled: replay it and stream the remainder so
		// the client still receives the complete 200 without unbounded disk.
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return true
		}
		security.AddCorsHeaders(w.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
		h.emitMetrics(w, r, traits, mon)
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, tmp); err != nil {
			panic(http.ErrAbortHandler)
		}
		if _, err := io.Copy(w, body); err != nil {
			// The status line and the upstream's full Content-Length are
			// already on the wire, so the promised 200 can no longer be
			// completed. Abort the connection instead of ending the response
			// cleanly short of its Content-Length.
			log.Printf("range spool: upstream stream broke after commit: %v", err)
			panic(http.ErrAbortHandler)
		}
		return true
	}

	// Entry not stored (cap/IO): replay the spooled full body unchanged.
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return true
	}
	security.AddCorsHeaders(w.Header(), r, h.cfg.AllowedOrigins, h.cfg.AllowedMethods)
	h.emitMetrics(w, r, traits, mon)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, tmp)
	return true
}

// emitMetrics records the terminal "complete" mark and sets the
// X-Performance-Metrics header (must run before the status is written).
// Protocol requests still record marks upstream but omit the header.
func (h *Handler) emitMetrics(w http.ResponseWriter, r *http.Request, traits Traits, mon *performanceMonitor) {
	mon.mark("complete")
	if traits.IsProtocol() {
		return
	}
	w.Header().Set("X-Performance-Metrics", mon.json())
}

func clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}

func keyOrDash(k string) string {
	if k == "" {
		return "-"
	}
	return k
}

func joinMethods(list []string) string {
	return strings.Join(list, ", ")
}
