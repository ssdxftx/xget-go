// Platform-specific upstream response rewriting, ported from
// src/utils/rewrite.js of the original project: keeps follow-up requests
// flowing through this instance by replacing upstream file hosts inside
// index/metadata responses.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package proxy

import (
	"regexp"
	"strings"
)

var (
	rePyPIFileHost  = regexp.MustCompile(`https://files\.pythonhosted\.org`)
	reNpmRegistry   = regexp.MustCompile(`https://registry\.npmjs\.org/([^/"]+)`)
	reFlathubRepo   = regexp.MustCompile(`https://(?:dl\.)?flathub\.org/repo/`)
	reFlatpakRefExt = regexp.MustCompile(`(?i)\.(flatpakrepo|flatpakref)$`)
)

// isFlatpakReferenceFilePath reports whether the request targets a Flatpak
// descriptor file (.flatpakrepo / .flatpakref).
func isFlatpakReferenceFilePath(requestPath string) bool {
	return reFlatpakRefExt.MatchString(requestPath)
}

// shouldRewriteTextResponse mirrors shouldRewriteTextResponse: which
// successful responses get their body rewritten.
//
// The official gate matches the literal media types "text/html" and
// "application/json", which was sufficient only while the client's Accept
// header was dropped: npm always answered with a full packument and PyPI with
// its HTML index. Both now forward Accept (official #359), so the negotiated
// representations have to be rewritten as well, otherwise every download URL
// would point straight at the upstream registry and bypass this instance:
//   - npm: application/vnd.npm.install-v1+json (abbreviated/corgi packument,
//     what `npm install` asks for by default)
//   - PyPI: application/vnd.pypi.simple.v1+json (PEP 691 index) and
//     application/vnd.pypi.simple.v1+html
//
// The JSON widening is scoped to the PyPI *simple index*: the legacy JSON API
// (/pypi/pypi/<pkg>/json) answers with a plain application/json document that
// the official leaves untouched and cacheable for CACHE_DURATION, so rewriting
// it would both change the body and downgrade it to no-store
// (hasOriginBoundRewrite). npm needs no such scoping — its only rewritable
// surface is the packument, and the rewrite is a no-op for JSON without
// registry URLs.
func shouldRewriteTextResponse(plat, requestPath, contentType string) bool {
	switch plat {
	case "pypi":
		if isHTMLMediaType(contentType) {
			return true
		}
		return isJSONMediaType(contentType) && isPyPISimpleIndexPath(requestPath)
	case "npm":
		return isJSONMediaType(contentType)
	case "flathub":
		return isFlatpakReferenceFilePath(requestPath)
	}
	return false
}

// isPyPISimpleIndexPath reports whether the request targets the PEP 503/691
// simple index — the only PyPI surface whose body carries file URLs.
func isPyPISimpleIndexPath(path string) bool {
	return path == "/pypi/simple" || strings.HasPrefix(path, "/pypi/simple/")
}

// mediaTypeOf lowercases a Content-Type value and drops its parameters.
func mediaTypeOf(contentType string) string {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct
}

// isJSONMediaType reports whether the media type is JSON, including the
// structured-syntax-suffix "+json" types registries use for content
// negotiation.
func isJSONMediaType(contentType string) bool {
	ct := mediaTypeOf(contentType)
	return ct == "application/json" || ct == "text/json" || strings.HasSuffix(ct, "+json")
}

// isHTMLMediaType reports whether the media type is HTML, including the
// vendor "+html" types (application/vnd.pypi.simple.v1+html).
func isHTMLMediaType(contentType string) bool {
	ct := mediaTypeOf(contentType)
	return ct == "text/html" || strings.HasSuffix(ct, "+html")
}

// rewriteTextResponse mirrors rewriteTextResponse: rewrites upstream hosts
// so the client's next hop returns to this instance.
func rewriteTextResponse(plat, requestPath, original, origin string) string {
	switch plat {
	case "pypi":
		return rePyPIFileHost.ReplaceAllLiteralString(original, origin+"/pypi/files")
	case "npm":
		return reNpmRegistry.ReplaceAllString(original, origin+"/npm/$1")
	case "flathub":
		if isFlatpakReferenceFilePath(requestPath) {
			return reFlathubRepo.ReplaceAllLiteralString(original, origin+"/flathub/repo/")
		}
	}
	return original
}

// mayRewritePlatform reports whether a platform can ever rewrite bodies.
// Used to request identity encoding upstream so the rewriter always sees
// plain text (Go's stdlib cannot decode brotli).
func mayRewritePlatform(plat string) bool {
	return plat == "pypi" || plat == "npm" || plat == "flathub"
}
