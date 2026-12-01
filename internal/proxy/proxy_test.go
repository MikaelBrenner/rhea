package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MikaelBrenner/rhea/internal/cache"
	"github.com/MikaelBrenner/rhea/internal/config"
	"github.com/MikaelBrenner/rhea/internal/router"
)

type fakeClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestProxy(t *testing.T, tomlCfg string, clk *fakeClock) (*Handler, *cache.Store) {
	t.Helper()
	cfg, err := config.Parse([]byte(tomlCfg))
	if err != nil {
		t.Fatalf("config.Parse failed: %v", err)
	}
	rt := router.New(cfg)
	t.Cleanup(rt.CloseIdleConnections)

	routeLimits := make(map[string]int)
	for _, u := range cfg.Upstreams {
		for _, r := range u.Routes {
			routeLimits[r.ID] = r.MaxEntries
		}
	}
	store := cache.NewStore(cache.StoreOptions{
		MaxMemory:       int64(cfg.Cache.MaxMemory),
		Shards:          cfg.Cache.Shards,
		RouteMaxEntries: routeLimits,
	})
	h := NewHandler(Options{
		BaseContext:     context.Background(),
		Router:          rt,
		Store:           store,
		MaxBodySize:     int64(cfg.Cache.MaxBodySize),
		UpstreamTimeout: cfg.Server.UpstreamTimeout.Duration,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock:           clk.Now,
	})
	return h, store
}

func TestProxyCacheHitMissExcludeAndTransparentMethods(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		// Preserve multi-value headers!
		w.Header().Add("X-Multi", "v1")
		w.Header().Add("X-Multi", "v2")
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"method":"POST","body":%q,"n":%d}`, string(body), n)
			return
		}
		_, _ = fmt.Fprintf(w, `{"path":%q,"query":%q,"n":%d}`, r.URL.Path, r.URL.RawQuery, n)
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[[upstreams]]
name = "api"
target = %q
path_prefix = "/"

  [[upstreams.routes]]
  path = "/catalog/*"
  ttl = "60s"
  stale_ttl = "120s"
  exclude = ["/catalog/live/*"]
  ignore_query_params = ["utm_*"]
`, upstream.URL)

	h, _ := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. Cold GET -> MISS
	resp1, err := http.Get(srv.URL + "/catalog/shoes?sort=price&utm_source=ads")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("first request X-Cache = %q, want MISS", resp1.Header.Get("X-Cache"))
	}
	if vals := resp1.Header.Values("X-Multi"); len(vals) != 2 || vals[0] != "v1" || vals[1] != "v2" {
		t.Fatalf("multi-value headers not preserved: %v", vals)
	}

	// 2. Equivalent GET with different ignored query param -> HIT after 12s
	clk.Advance(12 * time.Second)
	resp2, err := http.Get(srv.URL + "/catalog/shoes?utm_medium=email&sort=price")
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("second request X-Cache = %q, want HIT", resp2.Header.Get("X-Cache"))
	}
	if resp2.Header.Get("Age") != "12" {
		t.Fatalf("Age = %q, want 12", resp2.Header.Get("Age"))
	}
	if string(b2) != string(b1) {
		t.Fatalf("body mismatch on hit: %q != %q", b2, b1)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}

	// 3. Excluded subroute -> BYPASS every time
	for i := 0; i < 2; i++ {
		resp, err := http.Get(srv.URL + "/catalog/live/prices")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("X-Cache") != "BYPASS" {
			t.Fatalf("excluded subroute X-Cache = %q, want BYPASS", resp.Header.Get("X-Cache"))
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("upstream hits after 2 excluded requests = %d, want 3", hits.Load())
	}

	// 4. Unconfigured route (strictly opt-in) -> BYPASS
	respU, err := http.Get(srv.URL + "/orders/99")
	if err != nil {
		t.Fatal(err)
	}
	respU.Body.Close()
	if respU.Header.Get("X-Cache") != "BYPASS" {
		t.Fatalf("unconfigured route X-Cache = %q, want BYPASS", respU.Header.Get("X-Cache"))
	}

	// 5. POST on cached route path -> transparent BYPASS preserving status 201 and request body
	respP, err := http.Post(srv.URL+"/catalog/shoes", "application/json", strings.NewReader(`{"name":"boot"}`))
	if err != nil {
		t.Fatal(err)
	}
	bp, _ := io.ReadAll(respP.Body)
	respP.Body.Close()
	if respP.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201", respP.StatusCode)
	}
	if respP.Header.Get("X-Cache") != "BYPASS" {
		t.Fatalf("POST X-Cache = %q, want BYPASS", respP.Header.Get("X-Cache"))
	}
	if !strings.Contains(string(bp), `boot`) {
		t.Fatalf("POST body not forwarded: %s", bp)
	}
}

func TestProxySWRAndSingleflight(t *testing.T) {
	var upstreamCalls atomic.Int64
	gate := make(chan struct{})
	var releaseOnce sync.Once

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		if n == 1 {
			<-gate // hold first cold miss so concurrent callers coalesce
		}
		_, _ = fmt.Fprintf(w, "v%d", n)
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/items/*"
  ttl = "10s"
  stale_ttl = "30s"
`, upstream.URL)

	h, _ := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Fire 10 concurrent cold requests: singleflight must coalesce them into 1 upstream call.
	const concurrency = 10
	results := make([]string, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := http.Get(srv.URL + "/items/1")
			if err != nil {
				t.Errorf("req %d failed: %v", idx, err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			results[idx] = string(b)
		}(i)
	}

	// Give goroutines a moment to pile onto singleflight, then release upstream.
	time.Sleep(40 * time.Millisecond)
	releaseOnce.Do(func() { close(gate) })
	wg.Wait()

	if upstreamCalls.Load() != 1 {
		t.Fatalf("singleflight failed: upstreamCalls = %d, want 1", upstreamCalls.Load())
	}
	for i, body := range results {
		if body != "v1" {
			t.Errorf("result[%d] = %q, want v1", i, body)
		}
	}

	// Advance into STALE window (15s > 10s TTL, < 40s StaleUntil).
	clk.Advance(15 * time.Second)
	respStale, err := http.Get(srv.URL + "/items/1")
	if err != nil {
		t.Fatal(err)
	}
	bStale, _ := io.ReadAll(respStale.Body)
	respStale.Body.Close()
	if respStale.Header.Get("X-Cache") != "STALE" || string(bStale) != "v1" {
		t.Fatalf("expected STALE v1, got X-Cache=%q body=%q", respStale.Header.Get("X-Cache"), bStale)
	}

	// Wait for background SWR refresh to complete.
	h.WaitBackground()

	// Next request should immediately receive fresh v2 HIT!
	respFresh, err := http.Get(srv.URL + "/items/1")
	if err != nil {
		t.Fatal(err)
	}
	bFresh, _ := io.ReadAll(respFresh.Body)
	respFresh.Body.Close()
	if respFresh.Header.Get("X-Cache") != "HIT" || string(bFresh) != "v2" {
		t.Fatalf("expected HIT v2 after SWR, got X-Cache=%q body=%q", respFresh.Header.Get("X-Cache"), bFresh)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
	}
}

func TestProxySafeDefaultsAndOversizedStreaming(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		switch r.URL.Path {
		case "/p/private":
			w.Header().Set("Cache-Control", "private, max-age=60")
			_, _ = fmt.Fprintf(w, "priv-%d", n)
		case "/p/nostore":
			w.Header().Set("Cache-Control", "no-store")
			_, _ = fmt.Fprintf(w, "ns-%d", n)
		case "/p/setcookie":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secret"})
			_, _ = fmt.Fprintf(w, "sc-%d", n)
		case "/p/error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprintf(w, "err-%d", n)
		case "/p/huge":
			// Larger than configured max_body_size (1024 bytes).
			_, _ = w.Write([]byte(strings.Repeat("X", 4096)))
		default:
			_, _ = fmt.Fprintf(w, "ok-%d", n)
		}
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[cache]
max_memory = "1MB"
max_body_size = "1024B"

[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/p/*"
  ttl = "60s"
`, upstream.URL)

	h, store := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Auth header -> BYPASS
	reqAuth, _ := http.NewRequest(http.MethodGet, srv.URL+"/p/normal", nil)
	reqAuth.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(reqAuth)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Cache") != "BYPASS" {
		t.Errorf("Authorization request X-Cache = %q, want BYPASS", resp.Header.Get("X-Cache"))
	}

	// Cookie header -> BYPASS
	reqCookie, _ := http.NewRequest(http.MethodGet, srv.URL+"/p/normal", nil)
	reqCookie.Header.Set("Cookie", "session=123")
	resp, err = http.DefaultClient.Do(reqCookie)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("X-Cache") != "BYPASS" {
		t.Errorf("Cookie request X-Cache = %q, want BYPASS", resp.Header.Get("X-Cache"))
	}

	// Upstream private, no-store, Set-Cookie, 500 -> never cached (X-Cache: BYPASS)
	for _, path := range []string{"/p/private", "/p/nostore", "/p/setcookie", "/p/error"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.Header.Get("X-Cache") != "BYPASS" {
			t.Errorf("%s X-Cache = %q, want BYPASS", path, resp.Header.Get("X-Cache"))
		}
	}

	// Huge response (> max_body_size) streams cleanly with full body intact and is NOT cached.
	respHuge, err := http.Get(srv.URL + "/p/huge")
	if err != nil {
		t.Fatal(err)
	}
	bHuge, _ := io.ReadAll(respHuge.Body)
	respHuge.Body.Close()
	if len(bHuge) != 4096 {
		t.Fatalf("oversized body len = %d, want 4096", len(bHuge))
	}
	if respHuge.Header.Get("X-Cache") != "BYPASS" {
		t.Errorf("oversized response X-Cache = %q, want BYPASS", respHuge.Header.Get("X-Cache"))
	}

	if snap := store.Stats(); snap.Entries != 0 {
		t.Fatalf("expected 0 cached entries after all safe-default bypasses, got %d", snap.Entries)
	}
}

func TestProxyCacheHitZeroAllocs(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"blazing"}`))
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/fast/*"
  ttl = "60s"
`, upstream.URL)

	h, _ := newTestProxy(t, cfgTOML, clk)

	// Warm the cache.
	req := httptest.NewRequest(http.MethodGet, "http://api.example.com/fast/item", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("warm-up X-Cache = %q, want MISS", rec.Header().Get("X-Cache"))
	}

	// Reusable zero-alloc stub ResponseWriter isolates allocations in rhea itself.
	rw := &discardResponseWriter{hdr: make(http.Header, 8)}
	allocs := testing.AllocsPerRun(1000, func() {
		clear(rw.hdr)
		rw.status = 0
		h.ServeHTTP(rw, req)
		if rw.status != http.StatusOK {
			t.Fatalf("unexpected status %d", rw.status)
		}
	})
	if allocs != 0 {
		t.Errorf("Cache HIT fast path allocated %.2f allocs/op, want 0", allocs)
	}
}

type discardResponseWriter struct {
	hdr    http.Header
	status int
}

func (d *discardResponseWriter) Header() http.Header         { return d.hdr }
func (d *discardResponseWriter) WriteHeader(statusCode int)  { d.status = statusCode }
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func TestProxyUpstreamErrors502And504(t *testing.T) {
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
			_, _ = w.Write([]byte("too-late"))
		}
	}))
	defer slowUpstream.Close()

	// Closed upstream produces connection refused -> 502 Bad Gateway.
	deadUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := deadUpstream.URL
	deadUpstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[server]
upstream_timeout = "80ms"

[[upstreams]]
name = "slow"
target = %q
path_prefix = "/slow"
  [[upstreams.routes]]
  path = "/slow/*"
  ttl = "60s"

[[upstreams]]
name = "dead"
target = %q
path_prefix = "/dead"
  [[upstreams.routes]]
  path = "/dead/*"
  ttl = "60s"
`, slowUpstream.URL, deadURL)

	h, store := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp504, err := http.Get(srv.URL + "/slow/1")
	if err != nil {
		t.Fatal(err)
	}
	resp504.Body.Close()
	if resp504.StatusCode != http.StatusGatewayTimeout {
		t.Errorf("slow upstream status = %d, want 504", resp504.StatusCode)
	}

	resp502, err := http.Get(srv.URL + "/dead/1")
	if err != nil {
		t.Fatal(err)
	}
	resp502.Body.Close()
	if resp502.StatusCode != http.StatusBadGateway {
		t.Errorf("dead upstream status = %d, want 502", resp502.StatusCode)
	}

	if snap := store.Stats(); snap.Entries != 0 {
		t.Errorf("upstream errors must never be cached, got %d entries", snap.Entries)
	}
}

func TestProxyRouteOverridesHeadAndVaryIsolation(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Origin-Host", r.Host)
		if r.URL.Path == "/override/missing" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, "404-%d", n)
			return
		}
		lang := r.Header.Get("Accept-Language")
		enc := r.Header.Get("Accept-Encoding")
		if r.Method == http.MethodHead {
			w.Header().Set("X-Head-Hit", fmt.Sprintf("%d", n))
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = fmt.Fprintf(w, "lang=%s|enc=%s|n=%d", lang, enc, n)
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
preserve_host = true

  [[upstreams.routes]]
  path = "/override/*"
  ttl = "60s"
  vary_headers = ["Accept-Language"]
  ignore_upstream_cache_control = true
  allow_with_auth = true
  allow_with_cookies = true
  cacheable_statuses = [200, 404]
  cache_headers = false
`, upstream.URL)

	h, _ := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Disable stdlib auto-Accept-Encoding injection so we control exact wire headers.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	defer client.CloseIdleConnections()

	doReq := func(method, path, lang, enc string) (int, http.Header, string) {
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer ok")
		req.Header.Set("Cookie", "a=1")
		if lang != "" {
			req.Header.Set("Accept-Language", lang)
		}
		if enc != "" {
			req.Header.Set("Accept-Encoding", enc)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header, string(b)
	}

	// 1. HEAD must NOT poison GET cache!
	headStatus, headHdr, bHead := doReq(http.MethodHead, "/override/item", "en", "gzip")
	if headStatus != 200 || bHead != "" {
		t.Fatalf("HEAD mismatch: status=%d body=%q", headStatus, bHead)
	}
	if headHdr.Get("X-Cache") != "" {
		t.Errorf("cache_headers=false should omit X-Cache, got %q", headHdr.Get("X-Cache"))
	}

	// 2. GET en/gzip -> fresh origin call (n=2), then cached on repeat
	_, _, bEN1 := doReq(http.MethodGet, "/override/item", "en", "gzip")
	_, _, bEN2 := doReq(http.MethodGet, "/override/item", "en", "gzip")
	if bEN1 != bEN2 || !strings.Contains(bEN1, "lang=en|enc=gzip|n=2") {
		t.Fatalf("expected cached en/gzip body, got b1=%q b2=%q", bEN1, bEN2)
	}

	// 3. Different Accept-Language -> separate entry (n=3)
	_, _, bPT := doReq(http.MethodGet, "/override/item", "pt", "gzip")
	if !strings.Contains(bPT, "lang=pt|enc=gzip|n=3") {
		t.Fatalf("Vary Accept-Language isolation failed: %q", bPT)
	}

	// 4. Different Accept-Encoding -> separate entry (n=4)
	_, _, bBR := doReq(http.MethodGet, "/override/item", "en", "br, gzip")
	if !strings.Contains(bBR, "lang=en|enc=br, gzip|n=4") {
		t.Fatalf("Accept-Encoding isolation failed: %q", bBR)
	}

	// 5. Configured cacheable_statuses includes 404 -> cached!
	st404a, _, b404a := doReq(http.MethodGet, "/override/missing", "en", "gzip")
	st404b, _, b404b := doReq(http.MethodGet, "/override/missing", "en", "gzip")
	if st404a != 404 || st404b != 404 || b404a != b404b {
		t.Fatalf("404 caching failed: (%d,%q) vs (%d,%q)", st404a, b404a, st404b, b404b)
	}
}

func TestProxySingleflightSurvivesLeaderCancelAndSWRErrorResilience(t *testing.T) {
	var failOrigin atomic.Bool
	release := make(chan struct{})
	var upstreamCalls atomic.Int64

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		if n == 1 {
			<-release
		}
		if failOrigin.Load() {
			// Drop connection / error status
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("down"))
			return
		}
		_, _ = fmt.Fprintf(w, "ok-%d", n)
	}))
	defer upstream.Close()

	clk := newFakeClock()
	cfgTOML := fmt.Sprintf(`
[[upstreams]]
name = "api"
target = %q
path_prefix = "/"
  [[upstreams.routes]]
  path = "/sf/*"
  ttl = "10s"
  stale_ttl = "30s"
`, upstream.URL)

	h, store := newTestProxy(t, cfgTOML, clk)
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Leader cancels early while follower waits on the same singleflight call.
	leaderCtx, leaderCancel := context.WithCancel(context.Background())
	reqA, _ := http.NewRequestWithContext(leaderCtx, http.MethodGet, srv.URL+"/sf/shared", nil)
	reqB, _ := http.NewRequest(http.MethodGet, srv.URL+"/sf/shared", nil)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if resp, err := http.DefaultClient.Do(reqA); err == nil {
			_ = resp.Body.Close()
		}
	}()

	time.Sleep(20 * time.Millisecond)

	var respBBody string
	var respBErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := http.DefaultClient.Do(reqB)
		if err != nil {
			respBErr = err
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		respBBody = string(b)
	}()

	time.Sleep(20 * time.Millisecond)
	leaderCancel()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if respBErr != nil || respBBody != "ok-1" {
		t.Fatalf("follower failed after leader canceled: err=%v body=%q", respBErr, respBBody)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 coalesced upstream call, got %d", upstreamCalls.Load())
	}

	// Now make origin fail (503) and trigger SWR -> stale entry still served and NOT overwritten by 503!
	failOrigin.Store(true)
	clk.Advance(15 * time.Second)
	respS, err := http.Get(srv.URL + "/sf/shared")
	if err != nil {
		t.Fatal(err)
	}
	bS, _ := io.ReadAll(respS.Body)
	respS.Body.Close()
	if respS.Header.Get("X-Cache") != "STALE" || string(bS) != "ok-1" {
		t.Fatalf("expected STALE ok-1, got (%q, %q)", respS.Header.Get("X-Cache"), bS)
	}
	h.WaitBackground()

	// Cache should still serve ok-1 (not replaced by 503!).
	respS2, err := http.Get(srv.URL + "/sf/shared")
	if err != nil {
		t.Fatal(err)
	}
	bS2, _ := io.ReadAll(respS2.Body)
	respS2.Body.Close()
	if string(bS2) != "ok-1" {
		t.Fatalf("503 during SWR corrupted cached entry: got %q", bS2)
	}
	if snap := store.Stats(); snap.Revalidations < 1 {
		t.Errorf("expected revalidations >= 1, got %d", snap.Revalidations)
	}
}
