package cache

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildKeyNormalizationAndIsolation(t *testing.T) {
	ignoreUTM := func(k string) bool {
		return strings.HasPrefix(k, "utm_") || k == "fbclid"
	}
	spec := KeySpec{
		RouteID:          "api:/api/catalog/*",
		VaryHeaders:      []string{"Accept-Language"},
		IgnoreQueryParam: ignoreUTM,
	}

	r1 := httptest.NewRequest(http.MethodGet, "http://API.Example.com/api/catalog/shoes?b=2&a=1&utm_source=ad&fbclid=xyz", nil)
	r1.Header.Set("Accept-Encoding", "gzip, deflate, br")
	r1.Header.Set("Accept-Language", "en-US")

	r2 := httptest.NewRequest(http.MethodGet, "http://api.example.com/api/catalog/shoes?a=1&utm_medium=email&b=2", nil)
	r2.Header.Set("Accept-Encoding", "br, gzip, deflate")
	r2.Header.Set("Accept-Language", "en-US")

	k1 := BuildKey(spec, r1)
	k2 := BuildKey(spec, r2)
	if k1.Key != k2.Key {
		t.Fatalf("expected identical keys for equivalent normalized requests:\nk1=%q\nk2=%q", k1.Key, k2.Key)
	}
	if k1.Query != "a=1&b=2" {
		t.Errorf("normalized query = %q, want a=1&b=2", k1.Query)
	}
	if k1.Host != "api.example.com" {
		t.Errorf("normalized host = %q, want api.example.com", k1.Host)
	}

	// Different Accept-Encoding support must NOT collide.
	r3 := httptest.NewRequest(http.MethodGet, "http://api.example.com/api/catalog/shoes?a=1&b=2", nil)
	r3.Header.Set("Accept-Encoding", "gzip")
	r3.Header.Set("Accept-Language", "en-US")
	if BuildKey(spec, r3).Key == k1.Key {
		t.Error("expected different key for different Accept-Encoding support")
	}

	// Different Vary header must NOT collide.
	r4 := httptest.NewRequest(http.MethodGet, "http://api.example.com/api/catalog/shoes?a=1&b=2", nil)
	r4.Header.Set("Accept-Encoding", "gzip, deflate, br")
	r4.Header.Set("Accept-Language", "pt-BR")
	if BuildKey(spec, r4).Key == k1.Key {
		t.Error("expected different key for different Accept-Language")
	}

	// HEAD and GET must NOT collide.
	r5 := httptest.NewRequest(http.MethodHead, "http://api.example.com/api/catalog/shoes?a=1&b=2", nil)
	r5.Header.Set("Accept-Encoding", "gzip, deflate, br")
	r5.Header.Set("Accept-Language", "en-US")
	if BuildKey(spec, r5).Key == k1.Key {
		t.Error("expected different key for HEAD vs GET")
	}
}

func TestNormalizeAcceptEncoding(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"identity", ""},
		{"gzip", "gzip"},
		{"gzip, deflate, br", "br,deflate,gzip"},
		{"br, gzip, deflate", "br,deflate,gzip"},
		{"gzip;q=1.0, br;q=0", "gzip"},
		{"zstd;q=0.9, br;q=0.8, gzip;q=0.5", "br,gzip,zstd"},
		{"x-gzip, deflate;q=0.0", "gzip"},
		{"unknown-enc", ""},
	}
	for _, tc := range tests {
		if got := NormalizeAcceptEncoding(tc.in); got != tc.want {
			t.Errorf("NormalizeAcceptEncoding(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeAcceptEncodingZeroAllocs(t *testing.T) {
	allocs := testing.AllocsPerRun(1000, func() {
		_ = NormalizeAcceptEncoding("gzip, deflate, br")
		_ = NormalizeAcceptEncoding("br;q=0.9, gzip;q=0.5, deflate;q=0")
	})
	if allocs != 0 {
		t.Errorf("NormalizeAcceptEncoding allocated %.2f allocs/op, want 0", allocs)
	}
}
