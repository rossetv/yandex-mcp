package wolt

import (
	"strings"
	"testing"
)

const tok = "abcDEF0123456789_-.xyz"

func TestParseSignInLink(t *testing.T) {
	ok := map[string]string{
		"https://wolt.com/en/me/magic_login?token=" + tok:             tok,
		"  https://www.wolt.com/fi/me/magic_login?token=" + tok + " ": tok,
		"https://wolt.com/en-GB/me/magic_login/?token=" + tok:         tok,
		"https://wolt.com/me/magic_login?email=sam%40example.com&email_hash=AbC-123_x&token=" + tok +
			"&attribution=GA1.1.1%3Aa-b%3Ac-d&ref=%2Fen%2Fdiscovery": tok,
		"https://wolt.com/en/me/magic_login?token=" + tok + "&redirect=https://evil.example": tok,
	}
	for in, want := range ok {
		if got, err := ParseSignInLink(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	bad := []string{
		"", "not a url", tok,
		"http://wolt.com/en/me/magic_login?token=" + tok,
		"https://evil.example/en/me/magic_login?token=" + tok,
		"https://wolt.com.evil.example/en/me/magic_login?token=" + tok,
		"https://wolt.com@evil.example/en/me/magic_login?token=" + tok,
		"https://wolt.com:8443/en/me/magic_login?token=" + tok,
		"https://click.tracker.example/r?u=https%3A%2F%2Fwolt.com%2Fen%2Fme%2Fmagic_login%3Ftoken%3D" + tok,
		"https://wolt.com/en/me/other?token=" + tok,
		"https://wolt.com/en/me/magic_login",
		"https://wolt.com/en/me/magic_login?token=short",
		"https://wolt.com/en/me/magic_login?token=" + tok + "&token=" + tok,
		"https://wolt.com/me/other?token=" + tok,
		"https://wolt.com/xx/yy/me/magic_login?token=" + tok,
		"https://wolt.com/en/me/magic_login?email=sam%40example.com",
		"https://wolt.com/en/me/magic_login?token=" + tok + "%0d%0a",
		"https://wolt.com/en/me/magic_login?token=" + strings.Repeat("a", 4097),
		"https://wolt.com/en/me/magic_login?token=" + tok + "#frag",
	}
	for _, in := range bad {
		got, err := ParseSignInLink(in)
		if err == nil || got != "" {
			t.Errorf("%q accepted: %q", in, got)
		} else if strings.Contains(err.Error(), tok) {
			t.Errorf("error echoes the value")
		}
	}
}

func TestParseRefreshCookie(t *testing.T) {
	ok := map[string]string{
		tok:                           tok,
		"__wrtoken=" + tok:            tok,
		` "__wrtoken=` + tok + `" `:   tok,
		"'" + tok + "'":               tok,
		"ab%3Dcd0123456789ABCDEF":     "ab=cd0123456789ABCDEF",
		"%22" + tok + "%22":           tok,
		"__wrtoken=%22" + tok + "%22": tok,
	}
	for in, want := range ok {
		if got, err := ParseRefreshCookie(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"", "__wrtoken=", "short", tok + "; Path=/", "a b c d e f g h i j k l m n", tok + "%0a", "%zz" + tok, strings.Repeat("a", 8193), "<script>" + tok} {
		if got, err := ParseRefreshCookie(in); err == nil {
			t.Errorf("%q accepted: %q", in, got)
		}
	}
}
