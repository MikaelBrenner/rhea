package cache

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

func makeEntry(routeID, upstream, host, path, query string, body []byte, ttl, staleTTL time.Duration, now time.Time) *Entry {
	key := routeID + "\x00GET\x00" + host + "\x00" + path + "\x00" + query
	e := &Entry{
		Key:        key,
		RouteID:    routeID,
		Upstream:   upstream,
		Host:       host,
		Path:       path,
		Query:      query,
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"application/json"}},
		Body:       body,
		StoredAt:   now,
		FreshUntil: now.Add(ttl),
		StaleUntil: now.Add(ttl + staleTTL),
	}
	e.SizeBytes = e.ComputeSize()
	return e
}

func TestStoreFreshStaleExpiredAndReaper(t *testing.T) {
	s := NewStore(StoreOptions{MaxMemory: 1024 * 1024, Shards: 8})
	t0 := time.Now()
	e := makeEntry("api:/items/*", "api", "example.com", "/items/1", "", []byte("hello"), 10*time.Second, 20*time.Second, t0)

	if !s.Set(e) {
		t.Fatal("Set failed")
	}

	got, st := s.Get(e.Key, t0.Add(5*time.Second))
	if st != StateFresh || got == nil || string(got.Body) != "hello" {
		t.Fatalf("expected StateFresh, got state=%v entry=%v", st, got)
	}

	got, st = s.Get(e.Key, t0.Add(15*time.Second))
	if st != StateStale || got == nil {
		t.Fatalf("expected StateStale, got state=%v", st)
	}

	_, st = s.Get(e.Key, t0.Add(35*time.Second))
	if st != StateExpired {
		t.Fatalf("expected StateExpired, got state=%v", st)
	}

	reaped := s.ReapExpired(t0.Add(35 * time.Second))
	if reaped != 1 {
		t.Fatalf("ReapExpired = %d, want 1", reaped)
	}
	if snap := s.Stats(); snap.Entries != 0 || snap.MemoryBytes != 0 {
		t.Fatalf("expected empty store after reap, got entries=%d mem=%d", snap.Entries, snap.MemoryBytes)
	}
}

func TestStorePerRouteMaxEntriesEviction(t *testing.T) {
	s := NewStore(StoreOptions{
		MaxMemory:       10 * 1024 * 1024,
		Shards:          16,
		RouteMaxEntries: map[string]int{"api:/limited/*": 5},
	})
	now := time.Now()

	for i := 0; i < 20; i++ {
		e := makeEntry("api:/limited/*", "api", "example.com", fmt.Sprintf("/limited/%d", i), "", []byte("payload"), time.Minute, 0, now)
		if !s.Set(e) {
			t.Fatalf("Set %d failed", i)
		}
	}

	snap := s.Stats()
	if snap.Entries != 5 {
		t.Errorf("entries = %d, want 5", snap.Entries)
	}
	if snap.Evictions != 15 {
		t.Errorf("evictions = %d, want 15", snap.Evictions)
	}
}

func TestStoreGlobalMaxMemoryEviction(t *testing.T) {
	now := time.Now()
	sample := makeEntry("api:/big/*", "api", "example.com", "/big/0", "", make([]byte, 2048), time.Minute, 0, now)
	// Budget holds ~3 entries.
	budget := sample.SizeBytes * 3
	s := NewStore(StoreOptions{
		MaxMemory: budget,
		Shards:    8,
	})

	for i := 0; i < 12; i++ {
		e := makeEntry("api:/big/*", "api", "example.com", fmt.Sprintf("/big/%d", i), "", make([]byte, 2048), time.Minute, 0, now)
		if !s.Set(e) {
			t.Fatalf("Set %d failed", i)
		}
	}

	snap := s.Stats()
	if snap.MemoryBytes > budget {
		t.Errorf("MemoryBytes %d exceeded budget %d", snap.MemoryBytes, budget)
	}
	if snap.Entries == 0 || snap.Entries > 3 {
		t.Errorf("entries = %d, want 1..3", snap.Entries)
	}

	// Single entry larger than max_memory must be rejected gracefully.
	huge := makeEntry("api:/big/*", "api", "example.com", "/big/huge", "", make([]byte, budget+1024), time.Minute, 0, now)
	if s.Set(huge) {
		t.Error("expected Set to return false for entry larger than max_memory")
	}
}

func TestStorePurgeVariantsAndReconfigure(t *testing.T) {
	s := NewStore(StoreOptions{
		MaxMemory: 1024 * 1024,
		Shards:    8,
		RouteMaxEntries: map[string]int{
			"api:/catalog/*": 100,
			"api:/posts/*":   100,
		},
	})
	now := time.Now()

	entries := []*Entry{
		makeEntry("api:/catalog/*", "api", "a.com", "/catalog/shoes/1", "color=red", []byte("1"), time.Minute, 0, now),
		makeEntry("api:/catalog/*", "api", "a.com", "/catalog/shoes/1", "color=blue", []byte("2"), time.Minute, 0, now),
		makeEntry("api:/catalog/*", "api", "a.com", "/catalog/shoes/2", "", []byte("3"), time.Minute, 0, now),
		makeEntry("api:/catalog/*", "api", "b.com", "/catalog/hats/1", "", []byte("4"), time.Minute, 0, now),
		makeEntry("api:/posts/*", "blog", "a.com", "/posts/1", "", []byte("5"), time.Minute, 0, now),
	}
	for _, e := range entries {
		s.Set(e)
	}

	// Exact purge with query removes only that query variant.
	if n := s.PurgeExact("/catalog/shoes/1", "color=red", "a.com", ""); n != 1 {
		t.Fatalf("PurgeExact(query) = %d, want 1", n)
	}
	// Exact purge without query removes remaining variants of exact path.
	if n := s.PurgeExact("/catalog/shoes/1", "", "", ""); n != 1 {
		t.Fatalf("PurgeExact(path) = %d, want 1", n)
	}
	// Prefix purge filtered by host.
	if n := s.PurgePrefix("/catalog/", "a.com", ""); n != 1 {
		t.Fatalf("PurgePrefix(a.com) = %d, want 1", n)
	}
	// Route purge removes remaining /catalog/* (b.com).
	if n := s.PurgeRoute("api:/catalog/*"); n != 1 {
		t.Fatalf("PurgeRoute = %d, want 1", n)
	}
	// Only /posts/1 remains.
	if snap := s.Stats(); snap.Entries != 1 {
		t.Fatalf("entries = %d, want 1", snap.Entries)
	}

	// Add 5 more posts then shrink route limit via Reconfigure.
	for i := 2; i <= 6; i++ {
		s.Set(makeEntry("api:/posts/*", "api", "a.com", fmt.Sprintf("/posts/%d", i), "", []byte("p"), time.Minute, 0, now))
	}
	s.Reconfigure(1024*1024, map[string]int{"api:/posts/*": 2})
	if snap := s.Stats(); snap.Entries != 2 {
		t.Fatalf("entries after Reconfigure = %d, want 2", snap.Entries)
	}

	if n := s.PurgeAll(); n != 2 {
		t.Fatalf("PurgeAll = %d, want 2", n)
	}
	if snap := s.Stats(); snap.Entries != 0 || snap.MemoryBytes != 0 {
		t.Fatalf("expected 0 entries and 0 bytes after PurgeAll, got %+v", snap)
	}
}

func TestStoreConcurrentStress(t *testing.T) {
	s := NewStore(StoreOptions{
		MaxMemory:       256 * 1024,
		Shards:          16,
		RouteMaxEntries: map[string]int{"api:/stress/*": 64},
	})
	now := time.Now()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				path := fmt.Sprintf("/stress/%d", (id*31+i)%100)
				e := makeEntry("api:/stress/*", "api", "example.com", path, "", make([]byte, 512), time.Minute, time.Minute, now)
				s.Set(e)
				_, _ = s.Get(e.Key, now)
				if i%50 == 0 {
					s.PurgePrefix("/stress/1", "", "")
				}
				if i%75 == 0 {
					_ = s.Stats()
				}
			}
		}(g)
	}
	wg.Wait()

	snap := s.Stats()
	if snap.MemoryBytes < 0 || snap.Entries < 0 {
		t.Fatalf("corrupted negative accounting: entries=%d mem=%d", snap.Entries, snap.MemoryBytes)
	}
	if snap.MemoryBytes > 256*1024 {
		t.Fatalf("memory %d exceeded cap", snap.MemoryBytes)
	}
}
