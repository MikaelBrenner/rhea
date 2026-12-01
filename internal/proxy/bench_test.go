package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MikaelBrenner/rhea/internal/cache"
	"github.com/MikaelBrenner/rhea/internal/config"
	"github.com/MikaelBrenner/rhea/internal/router"
)

func setupBenchHandler(b *testing.B, bodySize int) (*Handler, *http.Request) {
	b.Helper()
	payload := []byte(strings.Repeat("a", bodySize))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	b.Cleanup(upstream.Close)

	cfgTOML := fmt.Sprintf(`
[cache]
max_memory = "128MB"
shards = 64

[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/api/catalog/*"
  ttl = "5m"
  stale_ttl = "10m"
  exclude = ["/api/catalog/live/*", "/api/catalog/*/inventory"]
`, upstream.URL)

	cfg, err := config.Parse([]byte(cfgTOML))
	if err != nil {
		b.Fatal(err)
	}
	rt := router.New(cfg)
	b.Cleanup(rt.CloseIdleConnections)

	store := cache.NewStore(cache.StoreOptions{
		MaxMemory:       int64(cfg.Cache.MaxMemory),
		Shards:          cfg.Cache.Shards,
		RouteMaxEntries: map[string]int{"api:/api/catalog/*": 10000},
	})
	h := NewHandler(Options{
		BaseContext:     context.Background(),
		Router:          rt,
		Store:           store,
		MaxBodySize:     int64(cfg.Cache.MaxBodySize),
		UpstreamTimeout: 10 * time.Second,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/api/catalog/shoes/42", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Cache") != "MISS" {
		b.Fatalf("expected initial MISS, got %q", rec.Header().Get("X-Cache"))
	}
	return h, req
}

func BenchmarkCacheHit_1KB(b *testing.B) {
	h, req := setupBenchHandler(b, 1024)
	rw := &discardResponseWriter{hdr: make(http.Header, 8)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(rw.hdr)
		h.ServeHTTP(rw, req)
	}
}

func BenchmarkCacheHit_1KB_Parallel(b *testing.B) {
	h, req := setupBenchHandler(b, 1024)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &discardResponseWriter{hdr: make(http.Header, 8)}
		for pb.Next() {
			clear(rw.hdr)
			h.ServeHTTP(rw, req)
		}
	})
}

func BenchmarkCacheHit_16KB_Parallel(b *testing.B) {
	h, req := setupBenchHandler(b, 16*1024)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &discardResponseWriter{hdr: make(http.Header, 8)}
		for pb.Next() {
			clear(rw.hdr)
			h.ServeHTTP(rw, req)
		}
	})
}

func BenchmarkCacheHit_WithQueryNormalization(b *testing.B) {
	h, _ := setupBenchHandler(b, 1024)
	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/api/catalog/shoes/42?sort=price&page=2&color=black", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	rw := &discardResponseWriter{hdr: make(http.Header, 8)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clear(rw.hdr)
		h.ServeHTTP(rw, req)
	}
}
