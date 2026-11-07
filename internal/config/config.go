// Package config loads runtime configuration from environment variables.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package config

import (
	"math"
	"os"
	"strconv"
	"strings"
)

// Config holds all runtime settings, mirroring the environment overrides of
// the original Cloudflare Workers implementation (src/config/index.js).
type Config struct {
	Port          string // PORT
	HomepageURL   string // HOMEPAGE_URL (redirect target for / and unknown prefixes)
	TimeoutSecond int    // TIMEOUT_SECONDS (per attempt, until response headers)
	MaxRetries    int    // MAX_RETRIES
	RetryDelayMs  int    // RETRY_DELAY_MS (linear backoff: delay * attempt)
	MaxPathLength int    // MAX_PATH_LENGTH
	CacheTTL      int    // CACHE_TTL (mutable fallback cache TTL, seconds)

	CacheDir       string // CACHE_DIR ("off" disables the disk cache)
	CacheMaxMB     int    // CACHE_MAX_MB (total budget, LRU eviction)
	CacheMaxFileMB int    // CACHE_MAX_FILE_MB (per-entry cap)

	AllowedMethods []string // ALLOWED_METHODS (non-protocol requests)
	AllowedOrigins []string // ALLOWED_ORIGINS (CORS, "*" allows all)
}

// cacheTTLFromEnv resolves the mutable-cache fallback TTL. CACHE_DURATION is
// the official upstream variable name and follows the official
// parsePositiveInteger semantics (minimum 1, invalid values fall back to 300);
// CACHE_TTL is the legacy Go-port name kept for backward compatibility.
// CACHE_DURATION wins when both are set.
func cacheTTLFromEnv() int {
	if _, ok := os.LookupEnv("CACHE_DURATION"); ok && strings.TrimSpace(os.Getenv("CACHE_DURATION")) != "" {
		return envInt("CACHE_DURATION", 300, 1)
	}
	return envInt("CACHE_TTL", 300, 0)
}

func envDefault(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// envInt mirrors the official parseIntegerAtLeast: Number(value) semantics,
// then "must be an integer >= min". JavaScript's Number() accepts integral
// floats ("5.0"), exponents ("1e3"), hex/octal/binary prefixes ("0x10",
// "0o17", "0b101") and leading zeros ("08"), so the port accepts the same
// spellings instead of silently falling back to the default on strconv.Atoi's
// stricter grammar. Anything else (NaN, fractions, out-of-range) falls back.
func envInt(key string, def, min int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	if n, err := strconv.ParseInt(v, 0, 64); err == nil {
		// Base 0 accepts 0x/0o/0b prefixes but treats a leading 0 as octal,
		// so "08" fails here and is retried as a decimal float below.
		if n >= int64(min) && n <= math.MaxInt32 {
			return int(n)
		}
		return def
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil &&
		f == math.Trunc(f) && !math.IsInf(f, 0) &&
		f >= float64(min) && f <= math.MaxInt32 {
		return int(f)
	}
	return def
}

func envList(key, def string) []string {
	v := envDefault(key, def)
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = strings.Split(def, ",")
	}
	return out
}

// FromEnv builds a Config from environment variables with safe defaults
// identical to the upstream project defaults.
func FromEnv() *Config {
	cacheDir := envDefault("CACHE_DIR", "cache")
	return &Config{
		Port:          envDefault("PORT", "8080"),
		HomepageURL:   envDefault("HOMEPAGE_URL", "https://github.com/xixu-me/Xget"),
		TimeoutSecond: envInt("TIMEOUT_SECONDS", 30, 1),
		MaxRetries:    envInt("MAX_RETRIES", 3, 1),
		RetryDelayMs:  envInt("RETRY_DELAY_MS", 1000, 0),
		MaxPathLength: envInt("MAX_PATH_LENGTH", 2048, 1),
		CacheTTL:      cacheTTLFromEnv(),

		CacheDir:       cacheDir,
		CacheMaxMB:     envInt("CACHE_MAX_MB", 1024, 1),
		CacheMaxFileMB: envInt("CACHE_MAX_FILE_MB", 512, 1),

		AllowedMethods: envList("ALLOWED_METHODS", "GET,HEAD"),
		AllowedOrigins: envList("ALLOWED_ORIGINS", "*"),
	}
}
