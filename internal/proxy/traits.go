// Request trait detection, ported from src/utils/validation.js and
// src/protocols/git.js / docker.js of the original project.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// view is a lightweight snapshot of the request fields used by protocol
// detection, so each detector does not repeat header lookups.
type view struct {
	Path        string     // escaped (still percent-encoded) path
	RawPath     string     // raw path as received
	Query       url.Values // query parameters
	UserAgent   string     // User-Agent header
	Accept      string     // Accept header
	ContentType string     // Content-Type header
}

func newView(r *http.Request) *view {
	return &view{
		Path:        dropDotSegments(r.URL.EscapedPath()),
		RawPath:     r.URL.RawPath,
		Query:       r.URL.Query(),
		UserAgent:   r.Header.Get("User-Agent"),
		Accept:      r.Header.Get("Accept"),
		ContentType: r.Header.Get("Content-Type"),
	}
}

// dropDotSegments removes "." path segments, mirroring the WHATWG URL
// normalization the Workers runtime performs before the official handler runs
// ("/gh/a/./b" reaches it as "/gh/a/b"). ".." is deliberately left untouched:
// hasPathTraversal rejects it with a 400 instead of resolving it outside the
// requested prefix, which is the documented safer deviation.
func dropDotSegments(path string) string {
	if !strings.Contains(path, "/.") {
		return path
	}
	parts := strings.Split(path, "/")
	out := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "." {
			continue
		}
		out = append(out, seg)
	}
	if joined := strings.Join(out, "/"); joined != "" {
		return joined
	}
	return "/"
}

// Traits describes protocol-specific request shapes.
type Traits struct {
	Git    bool
	GitLFS bool
	Docker bool
	AI     bool // /ip/<provider>/... inference API
	HF     bool // /hf/api/... or /hf/token Hugging Face API
}

// IsProtocol reports whether the request follows a special protocol that
// gets raw passthrough handling (headers preserved, no rewriting, no error
// wrapping, no performance header).
func (t Traits) IsProtocol() bool { return t.Git || t.GitLFS || t.Docker || t.AI || t.HF }

var reSHA256Object = regexp.MustCompile(`/objects/[a-fA-F0-9]{64}$`)
var reCRv2 = regexp.MustCompile(`^/cr/[^/]+/v2(?:/|$)`)

// dockerManifestAccepts are matched against Accept (all three) and
// Content-Type (the first two only, mirroring isDockerRequest upstream —
// the rootfs layer media type is not a manifest Content-Type there).
var dockerManifestAccepts = []string{
	"application/vnd.docker.distribution.manifest",
	"application/vnd.oci.image.manifest",
	"application/vnd.docker.image.rootfs.diff.tar.gzip",
}

func containsAny(haystack string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

func isDockerRequest(v *view) bool {
	path := v.Path
	if path == "/v2" || path == "/v2/" || strings.HasPrefix(path, "/v2/") {
		return true
	}
	if strings.HasPrefix(path, "/cr/") {
		if reCRv2.MatchString(path) {
			return true
		}
		ua := strings.ToLower(v.UserAgent)
		if strings.Contains(ua, "docker/") {
			return true
		}
		if containsAny(v.Accept, dockerManifestAccepts) {
			return true
		}
		if containsAny(v.ContentType, dockerManifestAccepts[:2]) {
			return true
		}
	}
	return false
}

func isGitRequest(v *view) bool {
	path := v.Path
	if strings.HasSuffix(path, "/info/refs") {
		return true
	}
	if strings.HasSuffix(path, "/git-upload-pack") || strings.HasSuffix(path, "/git-receive-pack") {
		return true
	}
	ua := v.UserAgent
	if strings.Contains(ua, "git/") || strings.HasPrefix(ua, "git/") {
		return true
	}
	// A present service parameter short-circuits the remaining checks: any
	// value other than the two pack services means "not a Git request"
	// (mirrors the early return in isGitRequest).
	if _, hasService := v.Query["service"]; hasService {
		svc := v.Query.Get("service")
		return svc == "git-upload-pack" || svc == "git-receive-pack"
	}
	ct := v.ContentType
	if strings.Contains(ct, "git-upload-pack") || strings.Contains(ct, "git-receive-pack") {
		return true
	}
	return false
}

func isGitLFSRequest(v *view) bool {
	path := v.Path
	if strings.Contains(path, "/info/lfs") {
		return true
	}
	if strings.Contains(path, "/objects/batch") {
		return true
	}
	if reSHA256Object.MatchString(path) {
		return true
	}
	if strings.Contains(v.Accept, "application/vnd.git-lfs") ||
		strings.Contains(v.ContentType, "application/vnd.git-lfs") {
		return true
	}
	return strings.Contains(v.UserAgent, "git-lfs")
}

// isAIInferenceRequest ports isAIInferenceRequest: any path under /ip/ is
// an AI inference provider call (chat, embeddings, images, ...).
func isAIInferenceRequest(v *view) bool {
	return strings.HasPrefix(v.Path, "/ip/")
}

// isHuggingFaceAPIRequest ports isHuggingFaceAPIRequest: HF API/token
// endpoints need raw passthrough with Authorization preserved.
func isHuggingFaceAPIRequest(v *view) bool {
	return strings.HasPrefix(v.Path, "/hf/api/") || strings.HasPrefix(v.Path, "/hf/token")
}

// Detect computes protocol traits for a request.
func Detect(v *view) Traits {
	return Traits{
		Git:    isGitRequest(v),
		GitLFS: isGitLFSRequest(v),
		Docker: isDockerRequest(v),
		AI:     isAIInferenceRequest(v),
		HF:     isHuggingFaceAPIRequest(v),
	}
}
