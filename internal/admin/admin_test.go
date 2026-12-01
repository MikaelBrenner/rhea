package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MikaelBrenner/rhea/internal/cache"
)

func seedStore() *cache.Store {
	s := cache.NewStore(cache.StoreOptions{MaxMemory: 1024 * 1024, Shards: 8})
	now := time.Now()
	entries := []*cache.Entry{
		{
			Key: "api:/catalog/*\x00GET\x00a.com\x00/catalog/shoes/1\x00color=red", RouteID: "api:/catalog/*",
			Upstream: "api", Host: "a.com", Path: "/catalog/shoes/1", Query: "color=red",
			StatusCode: 200, Body: []byte("red"), StoredAt: now, FreshUntil: now.Add(time.Minute), StaleUntil: now.Add(time.Minute),
		},
		{
			Key: "api:/catalog/*\x00GET\x00a.com\x00/catalog/shoes/2\x00", RouteID: "api:/catalog/*",
			Upstream: "api", Host: "a.com", Path: "/catalog/shoes/2",
			StatusCode: 200, Body: []byte("s2"), StoredAt: now, FreshUntil: now.Add(time.Minute), StaleUntil: now.Add(time.Minute),
		},
		{
			Key: "api:/posts/*\x00GET\x00a.com\x00/posts/1\x00", RouteID: "api:/posts/*",
			Upstream: "api", Host: "a.com", Path: "/posts/1",
			StatusCode: 200, Body: []byte("p1"), StoredAt: now, FreshUntil: now.Add(time.Minute), StaleUntil: now.Add(time.Minute),
		},
	}
	for _, e := range entries {
		s.Set(e)
	}
	return s
}

func TestAdminAuthStatsPurgeAndReload(t *testing.T) {
	store := seedStore()
	reloaded := false
	h := NewHandler(Options{
		Store:       store,
		BearerToken: "secret-token",
		ReloadFn: func() (ReloadResult, error) {
			reloaded = true
			return ReloadResult{FlushedRoutes: []string{"api:/posts/*"}, KeptRoutes: []string{"api:/catalog/*"}, PurgedEntries: 1}, nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	// Missing token -> 401
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec.Code)
	}

	// Wrong token -> 401
	reqBad := httptest.NewRequest(http.MethodGet, "/stats", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, reqBad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", rec.Code)
	}

	doAuth := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer secret-token")
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		return r
	}

	// GET /stats -> 200 with 3 entries
	rec = doAuth(http.MethodGet, "/stats", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stats status = %d", rec.Code)
	}
	var st statsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Cache.Entries != 3 {
		t.Fatalf("stats entries = %d, want 3", st.Cache.Entries)
	}

	// Ambiguous /purge -> 400
	rec = doAuth(http.MethodPost, "/purge", `{"all":true,"prefix":"/catalog"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous purge status = %d, want 400", rec.Code)
	}

	// Exact purge
	rec = doAuth(http.MethodPost, "/purge", `{"path":"/catalog/shoes/1","query":"color=red"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("exact purge status = %d", rec.Code)
	}
	var pr purgeResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &pr)
	if pr.Purged != 1 || pr.Mode != "exact" {
		t.Fatalf("exact purge resp = %+v", pr)
	}

	// Prefix purge
	rec = doAuth(http.MethodPost, "/purge", `{"prefix":"/catalog/shoes"}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &pr)
	if pr.Purged != 1 || pr.Mode != "prefix" {
		t.Fatalf("prefix purge resp = %+v", pr)
	}

	// All purge
	rec = doAuth(http.MethodPost, "/purge", `{"all":true}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &pr)
	if pr.Purged != 1 || pr.Mode != "all" {
		t.Fatalf("all purge resp = %+v", pr)
	}

	// POST /reload
	rec = doAuth(http.MethodPost, "/reload", "")
	if rec.Code != http.StatusOK || !reloaded {
		t.Fatalf("reload failed: status=%d reloaded=%v", rec.Code, reloaded)
	}

	// Method not allowed checks
	if rec = doAuth(http.MethodPost, "/stats", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /stats status = %d, want 405", rec.Code)
	}
	if rec = doAuth(http.MethodGet, "/purge", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /purge status = %d, want 405", rec.Code)
	}
}
