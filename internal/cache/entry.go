package cache

import (
	"net/http"
	"sync/atomic"
	"time"
)

// EntryState describes the freshness state of a cached response at a point in time.
type EntryState uint8

const (
	StateMiss EntryState = iota
	StateFresh
	StateStale
	StateExpired
)

// Entry is an immutable cached HTTP response stored in memory.
// Fields must not be mutated after insertion into Store (except the atomic accessed flag).
type Entry struct {
	Key        string
	RouteID    string
	Upstream   string
	Host       string
	Path       string
	Query      string
	StatusCode int
	Headers    http.Header
	Body       []byte
	StoredAt   time.Time
	FreshUntil time.Time
	StaleUntil time.Time
	SizeBytes  int64

	accessed atomic.Bool
	rc       *routeCounters
}

// ComputeSize estimates the in-memory byte footprint of an entry for max_memory accounting.
func (e *Entry) ComputeSize() int64 {
	const structOverhead = 256
	size := int64(structOverhead) +
		int64(len(e.Key)) +
		int64(len(e.RouteID)) +
		int64(len(e.Upstream)) +
		int64(len(e.Host)) +
		int64(len(e.Path)) +
		int64(len(e.Query)) +
		int64(len(e.Body))

	for k, vv := range e.Headers {
		size += int64(len(k)) + 32
		for _, v := range vv {
			size += int64(len(v)) + 16
		}
	}
	return size
}

// State evaluates whether the entry is fresh, stale (eligible for SWR), or hard-expired.
func (e *Entry) State(now time.Time) EntryState {
	if now.Before(e.FreshUntil) {
		return StateFresh
	}
	if now.Before(e.StaleUntil) {
		return StateStale
	}
	return StateExpired
}

// AgeSeconds returns the non-negative RFC 9111 Age header value in whole seconds.
func (e *Entry) AgeSeconds(now time.Time) int64 {
	age := now.Sub(e.StoredAt)
	if age <= 0 {
		return 0
	}
	return int64(age / time.Second)
}
