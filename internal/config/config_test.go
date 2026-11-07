// Tests for the environment-value parsing that mirrors the official
// parseIntegerAtLeast (Number() semantics), plus the CACHE_DURATION alias
// resolution.
//
// Xget-Go - a single-binary port of xixu-me/Xget (AGPL-3.0-or-later).
package config

import "testing"

func TestEnvIntMatchesNumberSemantics(t *testing.T) {
	cases := []struct {
		raw     string
		def     int
		min     int
		want    int
		comment string
	}{
		{"", 3, 1, 3, "unset"},
		{"5", 3, 1, 5, "plain integer"},
		{"5.0", 3, 1, 5, "integral float (Number semantics)"},
		{"1e3", 3, 1, 1000, "exponent"},
		{"0x10", 3, 1, 16, "hex prefix"},
		{"0b101", 3, 1, 5, "binary prefix"},
		{"08", 3, 1, 8, "leading zero is decimal, not octal"},
		{"+7", 3, 1, 7, "explicit sign"},
		{" 9 ", 3, 1, 9, "surrounding spaces"},
		{"5.5", 3, 1, 3, "fraction is not an integer"},
		{"abc", 3, 1, 3, "NaN"},
		{"Infinity", 3, 1, 3, "infinite"},
		{"0", 3, 1, 3, "below minimum"},
		{"0", 1000, 0, 0, "zero allowed when min is 0"},
		{"-1", 1000, 0, 1000, "negative"},
	}
	for _, tc := range cases {
		t.Setenv("XGET_TEST_INT", tc.raw)
		if got := envInt("XGET_TEST_INT", tc.def, tc.min); got != tc.want {
			t.Errorf("envInt(%q, def=%d, min=%d) = %d, want %d (%s)",
				tc.raw, tc.def, tc.min, got, tc.want, tc.comment)
		}
	}
}

// CACHE_DURATION is the official name and follows parsePositiveInteger
// (minimum 1, invalid → 300); CACHE_TTL stays as the legacy alias.
func TestCacheDurationResolution(t *testing.T) {
	t.Run("official name accepts Number semantics", func(t *testing.T) {
		t.Setenv("CACHE_DURATION", "1.2e2")
		if got := cacheTTLFromEnv(); got != 120 {
			t.Fatalf("cacheTTLFromEnv() = %d, want 120", got)
		}
	})
	t.Run("zero falls back to the default", func(t *testing.T) {
		t.Setenv("CACHE_DURATION", "0")
		if got := cacheTTLFromEnv(); got != 300 {
			t.Fatalf("cacheTTLFromEnv() = %d, want 300", got)
		}
	})
	t.Run("official name wins over the legacy alias", func(t *testing.T) {
		t.Setenv("CACHE_DURATION", "60")
		t.Setenv("CACHE_TTL", "900")
		if got := cacheTTLFromEnv(); got != 60 {
			t.Fatalf("cacheTTLFromEnv() = %d, want 60", got)
		}
	})
	t.Run("legacy alias still honoured", func(t *testing.T) {
		t.Setenv("CACHE_TTL", "900")
		if got := cacheTTLFromEnv(); got != 900 {
			t.Fatalf("cacheTTLFromEnv() = %d, want 900", got)
		}
	})
}
