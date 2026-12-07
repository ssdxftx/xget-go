// Upstream fetch pipeline, ported from src/upstream/fetch-upstream.js of the
// original project: request header construction, retry with linear backoff,
// per-attempt timeout (headers only — body streaming is unbounded so large
// downloads are never killed), HEAD content-length probing, Docker registry
// redirect handling and anonymous-token retry.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xget/internal/platform"
	"xget/internal/security"
)

// mediaFilePattern matches URLs whose extension suggests binary content;
// those requests must not be compressed upstream so Range works cleanly.
var mediaFilePattern = regexp.MustCompile(
	`(?i)\.(mp4|avi|mkv|mov|wmv|flv|webm|mp3|wav|flac|aac|ogg|jpg|jpeg|png|gif|bmp|svg|pdf|zip|rar|7z|tar|gz|bz2|xz)$`)

// request hop-by-hop headers that are never forwarded upstream.
var hopRequestHeaders = map[string]bool{
	"host":              true,
	"connection":        true,
	"upgrade":           true,
	"proxy-connection":  true,
	"keep-alive":        true,
	"transfer-encoding": true,
	"te":                true,
	"trailer":           true,
}

// response hop-by-hop headers that are never copied back to the client.
var hopResponseHeaders = map[string]bool{
	"connection":         true,
	"keep-alive":         true,
	"proxy-authenticate": true,
	"proxy-connection":   true,
	"te":                 true,
	"trailer":            true,
	"transfer-encoding":  true,
	"upgrade":            true,
}

// maxBodyBuffer caps how much of an incoming request body is buffered so
// that retries can replay it. Bodies above the cap stream through without
// retry, which keeps the per-request memory footprint bounded (a 32 MiB
// buffer multiplied by concurrent uploads was a memory-exhaustion vector).
const maxBodyBuffer = 1 << 20 // 1 MiB

// upstreamResult carries the final upstream response plus metrics.
type upstreamResult struct {
	resp     *http.Response
	local    bool // response was generated locally (timeout/failure)
	attempts int
	fetchMs  float64
	deadline time.Time // headers deadline of the final attempt (HEAD probe)
}

// cancelBody couples the response body with the attempt context cancel func
// so streaming stays alive after headers arrive but resources are released
// deterministically once the body is closed.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	once   sync.Once
}

func (c *cancelBody) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(c.cancel)
	return err
}

// bodyProvider replays a buffered request body across attempts.
type bodyProvider struct {
	buf      []byte        // nil when bodyless
	stream   io.ReadCloser // single-shot body (oversized), first attempt only
	length   int64         // total body length, or -1 when the client used chunked
	replayOK bool
}

// contentLength returns the body length to advertise upstream, or 0 when it is
// unknown. A streamed (oversized) body still has a known length when the client
// sent Content-Length; forwarding it keeps the original framing instead of
// silently switching the request to chunked encoding.
func (b *bodyProvider) contentLength() int64 {
	if b == nil || b.length <= 0 {
		return 0
	}
	return b.length
}

func (b *bodyProvider) get() (io.ReadCloser, bool) {
	if b == nil {
		return nil, true
	}
	if b.buf != nil {
		return io.NopCloser(bytes.NewReader(b.buf)), true
	}
	if b.stream != nil {
		s := b.stream
		b.stream = nil
		return s, true
	}
	return nil, true
}

// replayable reports whether the body can be attached to MORE than one
// attempt. A streamed (oversized) body cannot.
func (b *bodyProvider) replayable() bool { return b == nil || b.buf != nil || b.stream == nil }

// hasBody reports whether a body can still be produced for one more request.
// Unlike replayable it stays false after a streamed body has been consumed,
// which is what a retry/replay path must check: get() would silently return
// an empty body and corrupt the request (see dockerAnonymousRetry).
func (b *bodyProvider) hasBody() bool { return b == nil || b.buf != nil || b.stream != nil }

// captureBody buffers small incoming bodies for replay, or switches to
// single-shot streaming for oversized ones (re-aggregating the probe bytes
// so the stream is not truncated). GET/HEAD never carry an upstream body,
// mirroring createFetchOptions (body attached only when !canUseCache).
func captureBody(r *http.Request) (*bodyProvider, error) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil, nil
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBuffer+1))
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}
	if len(buf) > maxBodyBuffer {
		// Oversized: single-shot. Re-attach the already-read prefix plus the
		// remainder of the original stream. Keep the client's Content-Length
		// (when it sent one): Go's Transport ignores a copied Content-Length
		// header unless req.ContentLength is set, and would otherwise downgrade
		// the upload to chunked encoding.
		once := io.NopCloser(io.MultiReader(bytes.NewReader(buf), r.Body))
		return &bodyProvider{stream: once, length: r.ContentLength}, nil
	}
	return &bodyProvider{buf: buf, length: int64(len(buf))}, nil
}

// configureGitDefaults ports configureGitHeaders: fills in protocol-required
// defaults for clients that omit them (rare, but keeps curl/H2 clients
// interoperable with git HTTP endpoints).
func configureGitDefaults(h http.Header, in *http.Request, v *view, traits Traits) {
	if !traits.GitLFS {
		if h.Get("User-Agent") == "" {
			h.Set("User-Agent", "git/2.34.1")
		}
		if in.Method == http.MethodPost && strings.HasSuffix(v.Path, "/git-upload-pack") &&
			h.Get("Content-Type") == "" {
			h.Set("Content-Type", "application/x-git-upload-pack-request")
		}
		if in.Method == http.MethodPost && strings.HasSuffix(v.Path, "/git-receive-pack") &&
			h.Get("Content-Type") == "" {
			h.Set("Content-Type", "application/x-git-receive-pack-request")
		}
		return
	}
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", "git-lfs/3.0.0 (GitHub; darwin amd64; go 1.17.2)")
	}
	if strings.Contains(v.Path, "/objects/batch") {
		if h.Get("Accept") == "" {
			h.Set("Accept", "application/vnd.git-lfs+json")
		}
		if in.Method == http.MethodPost && h.Get("Content-Type") == "" {
			h.Set("Content-Type", "application/vnd.git-lfs+json")
		}
	}
	if reSHA256Object.MatchString(v.Path) && h.Get("Accept") == "" {
		h.Set("Accept", "application/octet-stream")
	}
}

// joinedHeader renders a (possibly repeated) request header as the single
// comma-separated value the upstream should receive, preserving every field
// value instead of only the first one Header.Get would return.
func joinedHeader(in *http.Request, name string) string {
	values := in.Header.Values(name)
	switch len(values) {
	case 0:
		return ""
	case 1:
		return strings.TrimSpace(values[0])
	}
	parts := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ", ")
}

// negotiateEncoding resolves the Accept-Encoding value sent upstream for the
// standard acceleration profile. It is shared with the cache-key logic so a
// cached representation is always stored and looked up under the same coding
// class the request asked for.
func negotiateEncoding(in *http.Request, plat, targetURL string) string {
	enc := joinedHeader(in, "Accept-Encoding")
	if enc == "" {
		enc = "identity"
	}
	// Range slicing and media downloads need a byte-addressable body.
	if in.Header.Get("Range") != "" || mediaFilePattern.MatchString(targetURL) {
		enc = "identity"
	}
	if mayRewritePlatform(plat) {
		// Rewritable metadata must arrive plain-text: the stdlib has no
		// brotli decoder and rewrites run on the raw body.
		enc = "identity"
	}
	return enc
}

// buildHeaders constructs upstream request headers for one attempt.
// in supplies the incoming request; v its pre-parsed view; traits the
// detected protocol traits used to pick defaults.
func buildHeaders(in *http.Request, v *view, passthrough bool, targetURL string, traits Traits, plat string) http.Header {
	h := http.Header{}

	if passthrough {
		for k, vv := range in.Header {
			if hopRequestHeaders[strings.ToLower(k)] {
				continue
			}
			for _, v := range vv {
				h.Add(k, v)
			}
		}
		// Protocol header defaults (ports of configureGitHeaders,
		// configureAIHeaders and configureHuggingFaceHeaders).
		if traits.Git || traits.GitLFS {
			configureGitDefaults(h, in, v, traits)
		}
		if traits.AI || traits.HF {
			if in.Method == http.MethodPost && h.Get("Content-Type") == "" {
				h.Set("Content-Type", "application/json")
			}
			if traits.AI && h.Get("User-Agent") == "" {
				h.Set("User-Agent", "Xget-AI-Proxy/1.0")
			}
		}
		return h
	}

	// Standard acceleration profile (mirrors createFetchOptions). The client's
	// Accept-Encoding is honoured: a client that only accepts identity must
	// never receive a gzip/br body. The disk cache buckets entries by coding
	// class, so a compressed representation is only ever served to a client
	// that accepts it (see cacheSlot).
	h.Set("User-Agent", "Wget/1.21.3")
	h.Set("Accept-Encoding", negotiateEncoding(in, plat, targetURL))
	// Registries such as ghcr.io reject manifest requests without content-type
	// negotiation, and npm/pip rely on Accept to pick the representation
	// (abbreviated packument / PEP 691 JSON index), so the client's Accept must
	// reach the upstream — same as the official createFetchOptions.
	if accept := joinedHeader(in, "Accept"); accept != "" {
		h.Set("Accept", accept)
	}
	if origin := in.Header.Get("Origin"); origin != "" {
		h.Set("Origin", origin)
	}
	if auth := in.Header.Get("Authorization"); auth != "" {
		h.Set("Authorization", auth)
	}
	if rangeHeader := in.Header.Get("Range"); rangeHeader != "" {
		h.Set("Range", rangeHeader)
	}
	return h
}

// fetchUpstream executes the upstream request with the retry pipeline.
// key/effectivePath come pre-resolved from the caller (docker paths are
// normalized before routing, so resolving them here from the raw path
// would yield no platform).
func (h *Handler) fetchUpstream(in *http.Request, v *view, targetURL string, traits Traits, passthrough bool, key, effectivePath string, mon *performanceMonitor) *upstreamResult {
	start := time.Now()

	body, err := captureBody(in)
	if err != nil {
		return localTextResult("Invalid request body", http.StatusBadRequest)
	}

	client := h.client
	if traits.Docker {
		client = h.dockerClient
	}

	maxAttempts := h.cfg.MaxRetries
	if body != nil && !body.replayable() {
		maxAttempts = 1 // cannot replay a huge streamed body
	}

	baseHeaders := buildHeaders(in, v, passthrough, targetURL, traits, key)
	var resp *http.Response
	var respDeadline time.Time
	var actualAttempts int
	var timerFired atomic.Bool
	transportFailed := false

	for attempt := 0; attempt < maxAttempts; attempt++ {
		actualAttempts = attempt + 1
		mon.mark("attempt_" + strconv.Itoa(attempt))
		bodyRc, _ := body.get()
		req, err := http.NewRequestWithContext(in.Context(), in.Method, targetURL, bodyRc)
		if err != nil {
			return localTextResult("Invalid upstream request", http.StatusBadRequest)
		}
		if bodyRc != nil {
			req.ContentLength = body.contentLength()
		}
		req.Header = buildHeaders(in, v, passthrough, targetURL, traits, key).Clone()

		// Timeout bounds time-to-headers only; once headers arrive the
		// timer is stopped so multi-GB downloads stream without cutoff.
		timerFired.Store(false)
		attemptCtx, cancel := context.WithCancel(in.Context())
		attemptDeadline := time.Now().Add(time.Duration(h.cfg.TimeoutSecond) * time.Second)
		timer := time.AfterFunc(time.Until(attemptDeadline), func() {
			timerFired.Store(true)
			cancel()
		})
		req = req.WithContext(attemptCtx)

		r, err := client.Do(req)
		if err != nil {
			timer.Stop()
			cancel()
			if timerFired.Load() {
				return localTextResult("Request timeout", http.StatusRequestTimeout)
			}
			if in.Context().Err() != nil {
				return localTextResult("Client disconnected", http.StatusBadGateway)
			}
			// Transport-level failure → backoff and retry; a failure on
			// the FINAL attempt collapses to the same 502 the original
			// produces when its fetch throws after the last retry.
			transportFailed = true
			if attempt < maxAttempts-1 {
				time.Sleep(time.Duration(h.cfg.RetryDelayMs*(attempt+1)) * time.Millisecond)
				continue
			}
			return localTextResult("Upstream request failed", http.StatusBadGateway)
		}

		// Headers arrived in time; detach streaming from the timer.
		timer.Stop()
		if attemptCtx.Err() != nil { // timer fired in the race window
			r.Body.Close()
			cancel()
			return localTextResult("Request timeout", http.StatusRequestTimeout)
		}
		r.Body = &cancelBody{ReadCloser: r.Body, cancel: cancel}

		if traits.Docker && redirectStatus(r.StatusCode) && r.Header.Get("Location") != "" {
			var redirFailed, redirTimedOut bool
			// Use the parent request context: closing the 3xx body cancels
			// the per-attempt context (cancelBody), so resp.Request.Context()
			// is already dead by the time the redirect request is built. The
			// attempt deadline keeps the redirect within the same
			// TIMEOUT_SECONDS budget as the original fetch.
			r, redirFailed, redirTimedOut = h.followDockerRedirectTimed(in.Context(), attemptDeadline, r, baseHeaders, body)
			if redirTimedOut {
				return localTextResult("Request timeout", http.StatusRequestTimeout)
			}
			if redirFailed {
				// Same contract as a fetch exception while chasing a
				// registry redirect: retry, then 502 on the final try.
				if attempt < maxAttempts-1 {
					time.Sleep(time.Duration(h.cfg.RetryDelayMs*(attempt+1)) * time.Millisecond)
					continue
				}
				return localTextResult("Upstream request failed", http.StatusBadGateway)
			}
		}

		if (r.StatusCode >= 200 && r.StatusCode < 300) || r.StatusCode == http.StatusPartialContent {
			mon.mark("success")
			resp = r
			respDeadline = attemptDeadline
			break
		}

		if traits.Docker && r.StatusCode == http.StatusUnauthorized {
			mon.mark("docker_auth_challenge")
			resp = h.dockerAnonymousRetry(in.Context(), attemptDeadline, targetURL, key, effectivePath, baseHeaders, body, r, in)
			respDeadline = attemptDeadline
			if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				mon.mark("success")
			}
			break
		}

		if r.StatusCode >= 400 && r.StatusCode < 500 {
			mon.mark("client_error")
			resp = r // client error: retrying will not help
			respDeadline = attemptDeadline
			break
		}

		// Retryable status (3xx, 5xx, unexpected): keep the last
		// response — the original returns the final upstream response
		// once retries are exhausted (a 304 must still reach
		// conditional clients; a 5xx feeds the error-wrap contract).
		// On non-final attempts the body is drained and closed before
		// the next try; on the final attempt it stays intact for
		// finalize.
		if attempt < maxAttempts-1 {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 64<<10))
			r.Body.Close()
			resp = r
			respDeadline = attemptDeadline
			time.Sleep(time.Duration(h.cfg.RetryDelayMs*(attempt+1)) * time.Millisecond)
		} else {
			resp = r
			respDeadline = attemptDeadline
		}
	}

	if resp == nil {
		if transportFailed {
			// Mirror the original 502 for exhausted transport-level retries.
			return localTextResult("Upstream request failed", http.StatusBadGateway)
		}
		return localTextResult("No response received after all retry attempts", http.StatusInternalServerError)
	}

	return &upstreamResult{
		resp:     resp,
		attempts: actualAttempts,
		fetchMs:  float64(time.Since(start).Microseconds()) / 1000.0,
		deadline: respDeadline,
	}
}

func localTextResult(msg string, status int) *upstreamResult {
	return &upstreamResult{
		resp:     security.BuildErrorResponse(msg, status, false),
		local:    true,
		attempts: 1,
	}
}

// redirectStatus reports 3xx codes that registries use for blob redirects.
func redirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// followDockerRedirect re-issues a registry redirect without forwarding
// credentials (port of followDockerRedirectIfNeeded). Chained redirects are
// resolved by the standard client; only GET/HEAD are re-issued bodyless,
// which covers every registry blob/manifest flow. The second return value
// reports a transport-level failure while chasing the redirect so the retry
// loop can classify exhaustion as a 502 — the contract the original gets
// via fetch exceptions.
func (h *Handler) followDockerRedirect(ctx context.Context, resp *http.Response, headers http.Header, body *bodyProvider) (*http.Response, bool) {
	if !redirectStatus(resp.StatusCode) {
		return resp, false
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return resp, false
	}
	base := resp.Request.URL
	next, err := base.Parse(loc)
	if err != nil {
		return resp, false
	}
	// A streamed (oversized) body has already been consumed by the original
	// attempt; re-issuing the redirect without it would silently corrupt the
	// upload. Fail the follow instead, so the caller retries or reports a 502
	// — the contract the official implementation gets when fetch() throws on
	// an already-used ReadableStream.
	if body != nil && !body.hasBody() {
		resp.Body.Close()
		return nil, true
	}
	resp.Body.Close()

	hdr := headers.Clone()
	hdr.Del("Authorization")
	bodyRc, _ := body.get()
	req, err := http.NewRequestWithContext(ctx, resp.Request.Method, next.String(), bodyRc)
	if err != nil {
		return nil, true
	}
	if bodyRc != nil {
		req.ContentLength = body.contentLength()
	}
	req.Header = hdr

	followed, err := h.client.Do(req) // default client: follows chains
	if err != nil {
		return nil, true
	}
	return followed, false
}

// followDockerRedirectTimed wraps followDockerRedirect with the attempt's
// headers-only deadline. The timer is stopped once headers arrive; the cancel
// func is tied to the returned body so streaming stays unbounded. The third
// return value reports a timeout (the original surfaces it as a 408 from the
// top-level AbortError catch).
func (h *Handler) followDockerRedirectTimed(parent context.Context, deadline time.Time, resp *http.Response, headers http.Header, body *bodyProvider) (*http.Response, bool, bool) {
	remaining := time.Until(deadline)
	if deadline.IsZero() {
		remaining = time.Duration(h.cfg.TimeoutSecond) * time.Second
	}
	if remaining <= 0 {
		// The attempt budget is exhausted before the redirect can be followed;
		// the 3xx body still belongs to this attempt and must be released.
		resp.Body.Close()
		return nil, true, true
	}
	ctx, cancel := context.WithCancel(parent)
	var fired atomic.Bool
	timer := time.AfterFunc(remaining, func() {
		fired.Store(true)
		cancel()
	})
	followed, failed := h.followDockerRedirect(ctx, resp, headers, body)
	timer.Stop()
	if fired.Load() || (ctx.Err() != nil && !failed) {
		if followed != nil && followed.Body != nil {
			followed.Body.Close()
		}
		cancel()
		return nil, true, true
	}
	if failed {
		cancel()
		return nil, true, false
	}
	followed.Body = &cancelBody{ReadCloser: followed.Body, cancel: cancel}
	return followed, false, false
}

// dockerAnonymousRetry answers a registry 401 challenge by fetching an
// anonymous pull token and retrying once (port of retryDockerWithAnonymousToken).
// On failure a synthesized 401 is returned whose realm points at this
// instance's /cr/<reg>/v2/auth, so docker clients run their credential
// flow through the login proxy (port of responseUnauthorized).
func (h *Handler) dockerAnonymousRetry(ctx context.Context, deadline time.Time, targetURL, key, effectivePath string,
	headers http.Header, body *bodyProvider, challenge *http.Response, r *http.Request) *http.Response {

	// deny abandons the anonymous retry: it records why (the official flow
	// warns with "Token fetch failed") and answers with the synthesized 401
	// challenge that routes the client through /cr/<reg>/v2/auth.
	deny := func(reason string) *http.Response {
		log.Printf("docker auth: anonymous retry for %s abandoned: %s", keyOrDash(key), reason)
		challenge.Body.Close()
		return responseUnauthorized(r, key)
	}

	authStr := challenge.Header.Get("WWW-Authenticate")
	if authStr == "" {
		return deny("no WWW-Authenticate challenge")
	}
	// A body that was streamed (over maxBodyBuffer) has already been consumed
	// by the challenged attempt: body.get() would hand back an empty reader and
	// the registry would receive a bodyless retry (silent data corruption on
	// docker push). Fail closed with the synthesized 401 challenge, which is
	// exactly what the official implementation does when the reused
	// ReadableStream throws.
	if body != nil && !body.hasBody() {
		return deny("request body already streamed, cannot replay")
	}
	ch, err := platform.ParseAuthenticate(authStr)
	if err != nil {
		return deny(fmt.Sprintf("malformed challenge: %v", err))
	}
	scope := platform.ScopeFromPath(key, effectivePath)

	// The token negotiation shares the attempt deadline: the official retry
	// runs inside the same AbortSignal as the original fetch.
	tokenCtx, tokenCancel := ctx, context.CancelFunc(func() {})
	if !deadline.IsZero() {
		tokenCtx, tokenCancel = context.WithDeadline(ctx, deadline)
	}
	defer tokenCancel()
	treq, err := http.NewRequestWithContext(tokenCtx, http.MethodGet, ch.TokenURL(scope), nil)
	if err != nil {
		return deny(fmt.Sprintf("invalid token URL: %v", err))
	}
	tres, err := h.client.Do(treq)
	if err != nil {
		return deny(fmt.Sprintf("token fetch failed: %v", err))
	}
	defer tres.Body.Close()
	if tres.StatusCode < 200 || tres.StatusCode >= 300 {
		return deny(fmt.Sprintf("token service returned %d", tres.StatusCode)) // official: tokenResponse.ok — any 2xx
	}
	token := readRegistryToken(tres.Body)
	if token == "" {
		return deny("token response carried no usable token")
	}

	hdr := headers.Clone()
	hdr.Set("Authorization", "Bearer "+token)
	bodyRc, _ := body.get()
	// Keep the ORIGINAL method and any buffered body (official spreads
	// the original fetch options into the retry).
	req, err := http.NewRequestWithContext(ctx, r.Method, targetURL, bodyRc)
	if err != nil {
		return deny(fmt.Sprintf("invalid retry request: %v", err))
	}
	if bodyRc != nil {
		req.ContentLength = body.contentLength()
	}
	req.Header = hdr

	// The retry fetch keeps the remaining attempt budget (the official reuses
	// the attempt's AbortSignal). A timeout falls back to the 401 challenge,
	// matching the inner try/catch of retryDockerWithAnonymousToken.
	remaining := time.Until(deadline)
	if deadline.IsZero() {
		remaining = time.Duration(h.cfg.TimeoutSecond) * time.Second
	}
	if remaining <= 0 {
		return deny("attempt deadline exhausted before the retry")
	}
	retryCtx, retryCancel := context.WithCancel(ctx)
	var retryFired atomic.Bool
	retryTimer := time.AfterFunc(remaining, func() {
		retryFired.Store(true)
		retryCancel()
	})
	retryResp, err := h.dockerClient.Do(req.WithContext(retryCtx))
	retryTimer.Stop()
	if err != nil {
		retryCancel()
		return deny(fmt.Sprintf("retry fetch failed: %v", err))
	}
	if retryFired.Load() || retryCtx.Err() != nil {
		retryResp.Body.Close()
		retryCancel()
		return deny("retry fetch timed out")
	}
	retryResp.Body = &cancelBody{ReadCloser: retryResp.Body, cancel: retryCancel}

	if redirectStatus(retryResp.StatusCode) && retryResp.Header.Get("Location") != "" {
		var redirFailed bool
		retryResp, redirFailed, _ = h.followDockerRedirectTimed(ctx, deadline, retryResp, hdr, body)
		if redirFailed {
			return deny("retry redirect failed")
		}
	}
	if retryResp.StatusCode >= 200 && retryResp.StatusCode < 300 {
		challenge.Body.Close()
		return retryResp
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(retryResp.Body, 64<<10))
	retryResp.Body.Close()
	return deny(fmt.Sprintf("retry returned %d", retryResp.StatusCode))
}

// readRegistryToken extracts token/access_token from a registry token
// response (port of readRegistryTokenResponse).
func readRegistryToken(r io.Reader) string {
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ""
	}
	// Official precedence: a present string "token" wins even when empty
	// (the caller treats an empty token as unusable); only when it is absent
	// or not a string does the parser fall back to "access_token".
	if v, ok := parsed["token"]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	if v, ok := parsed["access_token"]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// readErrorBody reads the complete upstream error body and decodes gzip/deflate
// content encodings before the text is embedded in the JSON error contract.
// This mirrors the official finalizeErrorResponse, which reads the full body
// through response.text(); truncating it would make the JSON "error" field
// differ from the official output for large error pages. Go's Transport does
// not auto-decompress when the caller sets Accept-Encoding, so without the
// decode step a compressed error page becomes binary garbage. The second return
// value reports whether decoding was applied.
func readErrorBody(resp *http.Response) (string, bool) {
	if resp == nil || resp.Body == nil {
		return "", false
	}
	raw, _ := io.ReadAll(resp.Body)
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	switch enc {
	case "", "identity":
		return string(raw), false
	case "gzip", "x-gzip":
		if zr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
			defer zr.Close()
			if dec, err := io.ReadAll(zr); err == nil {
				return string(dec), true
			}
		}
	case "deflate":
		if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
			defer zr.Close()
			if dec, err := io.ReadAll(zr); err == nil {
				return string(dec), true
			}
		}
		fr := flate.NewReader(bytes.NewReader(raw))
		defer fr.Close()
		if dec, err := io.ReadAll(fr); err == nil {
			return string(dec), true
		}
	}
	// Unsupported encoding (e.g. br) or a corrupt compressed body: embedding
	// the raw bytes would corrupt the JSON contract, so omit the body text.
	return "", false
}

// probeHEADContentLength backfills Content-Length on HEAD responses that
// lack it, using a single-byte Range probe (port of the HEAD fallback in
// executeFetch).
func (h *Handler) probeHEADContentLength(ctx context.Context, client *http.Client, targetURL string, headers http.Header, deadline time.Time) string {
	// The probe is optional: bound it by the remaining attempt budget so a
	// HEAD request cannot take 2x TIMEOUT_SECONDS (main fetch + probe).
	remaining := time.Until(deadline)
	if deadline.IsZero() {
		remaining = time.Duration(h.cfg.TimeoutSecond) * time.Second
	}
	if remaining <= 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	hdr := headers.Clone()
	hdr.Set("Range", "bytes=0-0")
	hdr.Set("Accept-Encoding", "identity")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return ""
	}
	req.Header = hdr
	if client == nil {
		client = h.client
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if m := reContentRangeTotal.FindStringSubmatch(cr); m != nil {
			return m[1]
		}
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			return cl
		}
	}
	return ""
}

var reContentRangeTotal = regexp.MustCompile(`bytes\s+\d+-\d+/(\d+)`)
