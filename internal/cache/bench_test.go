package cache

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func BenchmarkStoreGetBytes_HotKey_Parallel(b *testing.B) {
	s := NewStore(StoreOptions{MaxMemory: 64 * 1024 * 1024, Shards: 64})
	now := time.Now()
	e := makeEntry("api:/catalog/*", "api", "api.example.com", "/catalog/featured", "", make([]byte, 1024), time.Hour, 0, now)
	s.Set(e)
	keyBytes := []byte(e.Key)

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			got, st := s.GetBytes(keyBytes, now)
			if st != StateFresh || got == nil {
				b.Fatal("unexpected miss")
			}
		}
	})
}

func BenchmarkStoreSet_WithEviction(b *testing.B) {
	s := NewStore(StoreOptions{
		MaxMemory:       10 * 1024 * 1024,
		Shards:          64,
		RouteMaxEntries: map[string]int{"api:/items/*": 1000},
	})
	now := time.Now()
	payload := make([]byte, 512)
	entries := make([]*Entry, 2000)
	for i := range entries {
		entries[i] = makeEntry("api:/items/*", "api", "api.example.com", fmt.Sprintf("/items/%d", i), "", payload, time.Hour, 0, now)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := entries[i%len(entries)]
		s.Set(&Entry{
			Key:        e.Key,
			RouteID:    e.RouteID,
			Upstream:   e.Upstream,
			Host:       e.Host,
			Path:       e.Path,
			StatusCode: http.StatusOK,
			Headers:    e.Headers,
			Body:       e.Body,
			StoredAt:   now,
			FreshUntil: e.FreshUntil,
			StaleUntil: e.StaleUntil,
			SizeBytes:  e.SizeBytes,
		})
	}
}
